package chat

import (
	"context"
	"nite-chat/internal/chat/message"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestHistory(t *testing.T) {
	server, rdb := newTestRedis(t)
	store := &roomStore{rdb: rdb}
	ctx := context.Background()
	info := roomInfo{ID: "id-1"}
	if ok, err := store.create(ctx, "lounge", info); !ok || err != nil {
		t.Fatalf("create = %v, %v", ok, err)
	}

	var want []string
	for i := range historySize + 5 {
		body := strconv.Itoa(i)
		if err := store.sendMessage(ctx, info.ID, "room:"+info.ID, []byte(body)); err != nil {
			t.Fatalf("sendMessage: %v", err)
		}
		if i >= 5 {
			want = append(want, body)
		}
	}
	check := func(when, roomID string, want []string) {
		t.Helper()
		if got, err := store.history(ctx, roomID); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: history = %v, %v; want %v", when, got, err, want)
		}
	}
	check("after adding", info.ID, want)
	check("another room", "id-2", nil)

	server.FastForward(roomTTL - time.Second)
	if err := store.keepAlive(ctx, "lounge", info); err != nil {
		t.Fatalf("keepAlive: %v", err)
	}
	server.FastForward(roomTTL - time.Second)
	check("after renewal", info.ID, want)

	server.FastForward(roomTTL)
	check("after the room expired", info.ID, nil)
}

func TestHubSavesAndPublishes(t *testing.T) {
	_, rdb := newTestRedis(t)
	ctx := context.Background()
	hub := NewHub("lounge", roomInfo{ID: "id-1"}, rdb)
	sub := rdb.Subscribe(ctx, hub.redisChannel())
	defer sub.Close()
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if err := hub.SendMessage(message.NewMessage(newTestUser("alice"), "hi")); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	saved, err := hub.store.history(ctx, "id-1")
	if err != nil || len(saved) != 1 {
		t.Fatalf("history = %v, %v; want one message", saved, err)
	}
	select {
	case published := <-sub.Channel():
		if published.Payload != saved[0] {
			t.Errorf("published %q, saved %q", published.Payload, saved[0])
		}
	case <-time.After(2 * time.Second):
		t.Error("message was not published")
	}
}

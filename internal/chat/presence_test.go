package chat

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestOneLoginPerKey(t *testing.T) {
	server, rdb := newTestRedis(t)
	store := &roomStore{rdb: rdb}
	ctx := context.Background()
	hold := func(session string, want bool) {
		t.Helper()
		if got, err := store.holdUser(ctx, "fp", "bob@fp", session); got != want || err != nil {
			t.Fatalf("holdUser(%s) = %v, %v; want %v", session, got, err, want)
		}
	}

	hold("a", true)
	hold("b", false)
	server.FastForward(roomTTL - time.Second)
	hold("a", true) // renewal
	server.FastForward(roomTTL - time.Second)
	hold("b", false)

	server.FastForward(roomTTL) // server A crashed
	hold("b", true)
	if err := store.releaseUser(ctx, "fp", "bob@fp", "a"); err != nil {
		t.Fatal(err)
	}
	if fp, err := store.findUser(ctx, "bob@fp"); fp != "fp" || err != nil {
		t.Errorf("an old session released the new login: %q, %v", fp, err)
	}
	if err := store.releaseUser(ctx, "fp", "bob@fp", "b"); err != nil {
		t.Fatal(err)
	}
	hold("c", true)
}

func TestRoomLimitIsGlobal(t *testing.T) {
	server, rdb := newTestRedis(t)
	store := &roomStore{rdb: rdb}
	ctx := context.Background()
	now := time.Now()
	server.SetTime(now)
	enter := func(fingerprint string, want bool) {
		t.Helper()
		if got, err := store.enterRoom(ctx, "room", fingerprint); got != want || err != nil {
			t.Fatalf("enterRoom(%s) = %v, %v; want %v", fingerprint, got, err, want)
		}
	}
	count := func(want int) {
		t.Helper()
		if got, err := store.countRoom(ctx, "room"); got != want || err != nil {
			t.Fatalf("countRoom = %d, %v; want %d", got, err, want)
		}
	}

	for i := range MaxUsersPerRoom {
		enter(fmt.Sprint("user", i), true)
	}
	enter("late", false)
	enter("user0", true) // renewing works in a full room
	count(MaxUsersPerRoom)
	if err := store.leaveRoom(ctx, "room", "user0"); err != nil {
		t.Fatal(err)
	}
	enter("late", true)

	server.SetTime(now.Add(roomTTL / 2))
	enter("late", true)
	server.SetTime(now.Add(roomTTL + time.Second)) // everyone else's server crashed
	count(1)
}

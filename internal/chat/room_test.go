package chat

import (
	"context"
	"errors"
	"nite-chat/internal/chat/message"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestRedis starts an in-memory Redis for one test.
func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	return server, rdb
}

func newTestUser(name string) *message.User {
	return message.NewUser(nil, "SHA256:fingerprint-"+name, name, nil)
}

func TestCreateRoomHasOneWinner(t *testing.T) {
	_, rdb := newTestRedis(t)
	var winners atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			// a manager each, as if every attempt came from another server
			_, err := NewHubManager(rdb).Create("secret", message.HubOptions{})
			if err == nil {
				winners.Add(1)
			} else if !errors.Is(err, message.ErrRoomExists) {
				t.Errorf("Create: %v", err)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Errorf("%d creates succeeded, want 1", winners.Load())
	}
}

func TestGetSeparatesMissingFromUnreachable(t *testing.T) {
	server, rdb := newTestRedis(t)
	store := &roomStore{rdb: rdb}

	if _, found, err := store.get(context.Background(), "nope"); found || err != nil {
		t.Errorf("missing room: found=%v err=%v, want false, nil", found, err)
	}
	server.Close()
	if _, _, err := store.get(context.Background(), "nope"); err == nil {
		t.Error("unreachable Redis: err = nil, want error")
	}
}

func TestKeepAlive(t *testing.T) {
	server, rdb := newTestRedis(t)
	store := &roomStore{rdb: rdb}
	ctx := context.Background()
	info := roomInfo{ID: "id-1", Private: true, Owner: "alice"}
	if ok, err := store.create(ctx, "secret", info); !ok || err != nil {
		t.Fatalf("create = %v, %v", ok, err)
	}

	server.FastForward(roomTTL - time.Second)
	if err := store.keepAlive(ctx, "secret", info); err != nil {
		t.Fatalf("keepAlive: %v", err)
	}
	server.FastForward(roomTTL - time.Second)
	if got, found, _ := store.get(ctx, "secret"); !found || got != info {
		t.Errorf("after renewal: %+v, found=%v; want %+v", got, found, info)
	}

	server.FastForward(roomTTL)
	if _, found, _ := store.get(ctx, "secret"); found {
		t.Error("room did not expire")
	}
	if err := store.keepAlive(ctx, "secret", info); err != nil {
		t.Errorf("keepAlive did not restore the room: %v", err)
	}
	if got, _, _ := store.get(ctx, "secret"); got != info {
		t.Errorf("restored %+v, want %+v", got, info)
	}

	other := roomInfo{ID: "id-2"}
	if err := store.keepAlive(ctx, "secret", other); !errors.Is(err, errRoomReplaced) {
		t.Errorf("keepAlive with another ID = %v, want errRoomReplaced", err)
	}
}

func TestPrivateRoomRulesApplyOnEveryServer(t *testing.T) {
	_, rdb := newTestRedis(t)
	serverA, serverB := NewHubManager(rdb), NewHubManager(rdb)
	alice, bob := newTestUser("alice"), newTestUser("bob")

	hubA, err := serverA.Create("secret", message.HubOptions{Private: true, OwnerFingerprint: alice.Fingerprint()})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := hubA.RegisterUser(alice); err != nil {
		t.Fatalf("owner could not join: %v", err)
	}
	defer hubA.UnregisterUser(alice)

	joinB := func() (message.Hub, error) {
		hub, err := serverB.Open("secret")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return hub, hub.RegisterUser(bob)
	}

	if _, err := joinB(); !errors.Is(err, message.ErrJoinRejected) {
		t.Fatalf("uninvited join = %v, want ErrJoinRejected", err)
	}
	if serverB.Find("secret") != nil {
		t.Error("the rejected join left an empty hub open")
	}
	if err := hubA.InviteUser(bob, alice.Fingerprint()); !errors.Is(err, message.ErrNotAllowed) {
		t.Errorf("invite by a non-owner = %v, want ErrNotAllowed", err)
	}

	if err := hubA.InviteUser(alice, bob.Fingerprint()); err != nil {
		t.Fatalf("InviteUser: %v", err)
	}
	hubB, err := joinB()
	if err != nil {
		t.Fatalf("invited join: %v", err)
	}
	hubB.UnregisterUser(bob)
}

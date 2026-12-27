package chat

import (
	"errors"
	"nite-chat/internal/chat/message"
	"testing"
)

func TestConnectionLimits(t *testing.T) {
	s := &Server{connsByIP: make(map[string]int)}
	for range MaxConnectionsPerIP {
		if !s.acquireConn("a") {
			t.Fatal("refused below the per-IP limit")
		}
	}
	if s.acquireConn("a") {
		t.Error("accepted above the per-IP limit")
	}
	if !s.acquireConn("b") {
		t.Error("one IP's limit blocked another IP")
	}
	s.releaseConn("a")
	if !s.acquireConn("a") {
		t.Error("refused after a release")
	}

	s.conns = MaxConnections
	if s.acquireConn("c") {
		t.Error("accepted above the total limit")
	}
	s.releaseConn("b")
	if _, ok := s.connsByIP["b"]; ok {
		t.Error("an IP without connections stayed in the map")
	}
}

func TestBan(t *testing.T) {
	_, rdb := newTestRedis(t)
	s := &Server{store: &roomStore{rdb: rdb}, hubMan: NewHubManager(rdb)}
	bob := newTestUser("bob")
	if _, err := s.Ban(bob.Username()); !errors.Is(err, message.ErrUserNotFound) {
		t.Errorf("ban of an offline user = %v, want ErrUserNotFound", err)
	}
	if held, err := s.holdUser(bob, "session"); !held || err != nil {
		t.Fatalf("holdUser = %v, %v", held, err)
	}

	fingerprint, err := s.Ban(bob.Username())
	if fingerprint != bob.Fingerprint() || err != nil {
		t.Fatalf("Ban = %q, %v", fingerprint, err)
	}
	if banned, err := s.isBanned(fingerprint); !banned || err != nil {
		t.Errorf("isBanned = %v, %v; want true", banned, err)
	}
	for _, want := range []bool{true, false} { // the second time there is nothing to undo
		if unbanned, err := s.Unban(fingerprint); unbanned != want || err != nil {
			t.Errorf("Unban = %v, %v; want %v", unbanned, err, want)
		}
	}
	if banned, _ := s.isBanned(fingerprint); banned {
		t.Error("still banned after Unban")
	}
}

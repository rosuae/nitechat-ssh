package chat

import "testing"

func TestConnectionLimits(t *testing.T) {
	s := &Server{connsByIP: make(map[string]int)}
	for range maxConnectionsPerIP {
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

	s.conns = maxConnections
	if s.acquireConn("c") {
		t.Error("accepted above the total limit")
	}
	s.releaseConn("b")
	if _, ok := s.connsByIP["b"]; ok {
		t.Error("an IP without connections stayed in the map")
	}
}

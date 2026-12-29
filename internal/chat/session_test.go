package chat

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/ssh"
)

func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func startTestServer(t *testing.T, rdb *redis.Client) string {
	t.Helper()
	s := NewServer("127.0.0.1:0", newTestSigner(t), rdb)
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServe() }()
	t.Cleanup(func() {
		_ = s.Shutdown()
		<-done
	})
	for range 200 {
		s.mu.Lock()
		listener := s.listener
		s.mu.Unlock()
		if listener != nil {
			return listener.Addr().String()
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server did not start")
	return ""
}

type testClient struct {
	t     *testing.T
	stdin io.Writer
	mu    sync.Mutex
	out   bytes.Buffer
}

func (c *testClient) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(p)
}

func (c *testClient) screen() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *testClient) typeLine(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.stdin, line+"\r"); err != nil {
		c.t.Fatalf("type %q: %v", line, err)
	}
}

func (c *testClient) waitFor(text string) {
	c.t.Helper()
	for range 500 {
		if strings.Contains(c.screen(), text) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatalf("%q did not appear in %q", text, c.screen())
}

func connect(t *testing.T, addr, name string) *testClient {
	t.Helper()
	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            name,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(newTestSigner(t))},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("connect %s: %v", name, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	session, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	c := &testClient{t: t}
	session.Stdout = c
	if c.stdin, err = session.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := session.RequestPty("xterm", 40, 200, nil); err != nil {
		t.Fatal(err)
	}
	if err := session.Shell(); err != nil {
		t.Fatal(err)
	}
	c.waitFor("Welcome")
	return c
}

func TestJoiningShowsHistoryFromAnotherServer(t *testing.T) {
	_, rdb := newTestRedis(t)
	alice := connect(t, startTestServer(t, rdb), "alice")
	alice.typeLine("/join lounge")
	alice.waitFor("Create it?")
	alice.typeLine("y")
	alice.waitFor("Make it private?")
	alice.typeLine("n")
	alice.waitFor("Joined room lounge")
	alice.typeLine("first message")
	alice.typeLine("second message")
	alice.waitFor(": second message\r\n")

	bob := connect(t, startTestServer(t, rdb), "bob")
	bob.typeLine("/join lounge")
	bob.waitFor("Joined room lounge")
	bob.waitFor("*** bob")
	alice.waitFor("*** bob")
	alice.typeLine("live message")
	bob.waitFor("live message")

	screen := bob.screen()
	last := -1
	for _, text := range []string{"*** alice", "first message", "second message", "*** bob", "live message"} {
		if n := strings.Count(screen, text); n != 1 {
			t.Errorf("%q shown %d times, want 1", text, n)
		}
		if at := strings.Index(screen, text); at < last {
			t.Errorf("%q is out of order", text)
		} else {
			last = at
		}
	}
	if t.Failed() {
		t.Logf("bob's screen: %q", screen)
	}
}

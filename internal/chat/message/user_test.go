package message

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

type fakeChannel struct {
	ssh.Channel
	out bytes.Buffer
}

func (c *fakeChannel) Write(p []byte) (int, error) { return c.out.Write(p) }

func TestListenSkipsMessagesAlreadyShown(t *testing.T) {
	channel := &fakeChannel{}
	bob := NewUser(nil, "SHA256:abcdefgh", "bob", channel)

	var history []*Message
	for i := range 30 {
		history = append(history, NewSystemMessage("old-"+strconv.Itoa(i)+"."))
	}
	early, late := history[28], history[29]

	for _, group := range [][]*Message{{early}, history, {late}, {NewSystemMessage("new.")}} {
		if !bob.Send(group...) {
			t.Fatal("Send refused")
		}
	}
	close(bob.receive)
	bob.listen()

	out := channel.out.String()
	for _, msg := range history {
		if n := strings.Count(out, msg.body); n != 1 {
			t.Errorf("%q shown %d times, want 1", msg.body, n)
		}
	}
	if strings.Index(out, "old-0.") > strings.Index(out, "old-27.") || !strings.Contains(out, "new.") {
		t.Errorf("wrong order or missing live message: %q", out)
	}
}

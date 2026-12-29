package message

import "testing"

func TestMessageRoundTrip(t *testing.T) {
	alice := &User{username: "alice", fingerprint: "SHA256:abcdefgh"}
	cases := map[string]*Message{
		"normal": NewMessage(alice, `héllo <b>"world"</b> 👋`),
		"system": NewSystemMessage("bob has joined your hub. Say Hi!"),
	}

	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			data, err := want.Encode()
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			got, err := DecodeMessage(data)
			if err != nil {
				t.Fatalf("DecodeMessage(%s): %v", data, err)
			}

			if got.id == "" || got.id != want.id {
				t.Errorf("id = %q, want %q", got.id, want.id)
			}
			if got.Render() != want.Render() {
				t.Errorf("Render() = %q, want %q", got.Render(), want.Render())
			}
			if !got.timestamp.Equal(want.timestamp) {
				t.Errorf("timestamp = %v, want %v", got.timestamp, want.timestamp)
			}
		})
	}
}

func TestDecodeMessageRejectsInvalidJSON(t *testing.T) {
	if msg, err := DecodeMessage([]byte("not json")); err == nil {
		t.Errorf("DecodeMessage returned %+v, nil; want error", msg)
	}
}

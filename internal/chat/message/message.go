package message

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"
)

var MaxLength = 500

type Message struct {
	id        string
	sender    string
	body      string
	system    bool
	timestamp time.Time
}

func NewMessage(sender *User, body string) *Message {
	return &Message{
		id:        rand.Text(),
		sender:    sender.Username(),
		body:      body,
		timestamp: time.Now(),
	}
}

func NewSystemMessage(body string) *Message {
	return &Message{
		id:        rand.Text(),
		sender:    "system",
		body:      body,
		system:    true,
		timestamp: time.Now(),
	}
}

func (m *Message) Render() string {
	if m.system {
		return fmt.Sprintf("*** %s\r\n", m.body)
	}
	return fmt.Sprintf("%s: %s\r\n", m.sender, m.body)
}

// wireMessage is the JSON form of a Message, used to send it between servers.
// Its fields are exported because encoding/json ignores unexported ones.
type wireMessage struct {
	ID        string    `json:"id"`
	Sender    string    `json:"sender"`
	Body      string    `json:"body"`
	System    bool      `json:"system"`
	Timestamp time.Time `json:"timestamp"`
}

func (m *Message) Encode() ([]byte, error) {
	return json.Marshal(wireMessage{
		ID:        m.id,
		Sender:    m.sender,
		Body:      m.body,
		System:    m.system,
		Timestamp: m.timestamp,
	})
}

func DecodeMessage(data []byte) (*Message, error) {
	var w wireMessage
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("decode message: %w", err)
	}
	return &Message{
		id:        w.ID,
		sender:    w.Sender,
		body:      w.Body,
		system:    w.System,
		timestamp: w.Timestamp,
	}, nil
}

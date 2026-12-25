package message

import (
	"encoding/json"
	"fmt"
	"time"
)

const messageMaxLength = 500

type Message struct {
	sender    string
	body      string
	system    bool
	timestamp time.Time
}

func NewMessage(sender *User, body string) *Message {
	return &Message{
		sender:    sender.Username(),
		body:      body,
		timestamp: time.Now(),
	}
}

func NewSystemMessage(body string) *Message {
	return &Message{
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
	Sender    string    `json:"sender"`
	Body      string    `json:"body"`
	System    bool      `json:"system"`
	Timestamp time.Time `json:"timestamp"`
}

func (m *Message) Encode() ([]byte, error) {
	return json.Marshal(wireMessage{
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
		sender:    w.Sender,
		body:      w.Body,
		system:    w.System,
		timestamp: w.Timestamp,
	}, nil
}

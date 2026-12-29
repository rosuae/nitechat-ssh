package message

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const seenLimit = 200

// to do: notifications channel
type User struct {
	hubMan     HubManager
	currentHub Hub

	tty                *Terminal
	fingerprint        string
	username           string
	receive            chan []*Message
	closed             bool
	messageRateLimiter messageRateLimiter
	commandRateLimiter cmdRateLimiter
	joinRateLimiter    cmdRateLimiter

	closeOnce sync.Once
	connOnce  sync.Once
	mu        sync.Mutex
	receiveMu sync.RWMutex
}

type HubManager interface {
	Create(string, HubOptions) (Hub, error)
	Open(string) (Hub, error)
	ListRooms() ([]HubInfo, error)
	RoomExists(string) (bool, error)
	FindUser(string) (string, error)
}

type HubOptions struct {
	Private          bool
	OwnerFingerprint string
}

var (
	ErrJoinRejected   = errors.New("join rejected")
	ErrHubUnavailable = errors.New("hub unavailable")
	ErrRoomExists     = errors.New("room already exists")
	ErrRoomNotFound   = errors.New("room not found")
	ErrNotAllowed     = errors.New("not allowed")
	ErrUserNotFound   = errors.New("user not found")
)

type Hub interface {
	RegisterUser(*User) error
	UnregisterUser(*User)
	SendMessage(*Message) error
	InviteUser(inviter *User, targetFingerprint string) error
	KickUser(owner *User, targetFingerprint string) error
	Name() string
}

type HubInfo struct {
	Name  string
	Count int
}

func NewUser(hMan HubManager, fp string, username string, channel ssh.Channel) *User {
	u := &User{
		hubMan:     hMan,
		currentHub: nil,

		fingerprint: fp,
		username:    username,
		receive:     make(chan []*Message, 32),
	}
	u.tty = NewTerminal(channel, u.Username())
	return u
}

func (u *User) Fingerprint() string {
	return u.fingerprint
}

func (u *User) listen() {
	var seen []string
	for msgs := range u.receive {
		var text strings.Builder
		for _, msg := range msgs {
			if slices.Contains(seen, msg.id) {
				continue
			}
			seen = append(seen, msg.id)
			text.WriteString(msg.Render())
		}
		if len(seen) > seenLimit {
			seen = slices.Clone(seen[len(seen)-seenLimit:])
		}
		if text.Len() == 0 {
			continue
		}
		if _, err := u.tty.Write([]byte(text.String())); err != nil {
			fmt.Println("Failed to write to user:", err)
			return
		}
	}
}

func (u *User) Send(msgs ...*Message) bool {
	u.receiveMu.RLock()
	defer u.receiveMu.RUnlock()

	if u.closed {
		return false
	}

	select {
	case u.receive <- msgs:
		return true
	default:
		return false
	}
}

func (u *User) Disconnect(reason string) {
	_ = u.tty.WriteLine("*** " + reason)
	u.CloseConn()
}

func (u *User) CloseConn() {
	u.connOnce.Do(func() {
		if err := u.tty.Close(); err != nil {
			fmt.Println("Failed to close client channel:", err)
		}
	})
}

func (u *User) Username() string {
	return u.username + "@" + u.fingerprint[len(u.fingerprint)-8:]
}

func (u *User) inputLoop() {
	for {
		raw, err := u.tty.ReadLine()
		if err != nil {
			fmt.Println("User disconnected or error:", err)
			return
		}

		line := strings.TrimSpace(SanitizeBody(raw))
		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "/") {
			if quit := u.handleCommand(line); quit { // handleCommand returns true when the user quits the server
				return
			}
			continue
		}
		if len([]rune(line)) > MaxLength {
			_ = u.tty.WriteLine("couldn't send, length limit reached: " + fmt.Sprint(MaxLength))
			continue
		}
		hub := u.currentHubSafe()
		if hub == nil {
			err := u.tty.WriteLine("You are not connected to any room. Use /join <room>.")
			if err != nil {
				return
			}
			continue
		}
		if allowed, retryAfter := u.messageRateLimiter.Allow(time.Now()); !allowed {
			_ = u.tty.WriteLine("Message rate limit exceeded. Try again in " + formatRetryAfter(retryAfter) + ".")
			continue
		}
		u.tty.EraseEcho(raw)
		if err := hub.SendMessage(NewMessage(u, line)); err != nil {
			fmt.Println("Failed to send message:", err)
			_ = u.tty.WriteLine("Could not send your message, please try again: " + line)
		}
	}
}

func formatRetryAfter(duration time.Duration) string {
	seconds := int(duration / time.Second)
	if duration%time.Second != 0 {
		seconds++
	}
	return fmt.Sprintf("%d second(s)", seconds)
}

func (u *User) currentHubSafe() Hub {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.currentHub
}

func (u *User) HandleSession(requests <-chan *ssh.Request) {
	defer u.Close()

	go u.tty.HandleRequests(requests)
	go u.listen()

	_ = u.tty.WriteLine(
		"Welcome to nite-chat!\r\n" +
			"Commands: /listrooms, /join <room>, /invite <username>, " +
			"/kick <username>, /disconnect, /quit",
	)
	u.inputLoop()
}

func (u *User) Close() {
	u.closeOnce.Do(func() {
		u.leaveHub(false)
		u.receiveMu.Lock()
		u.closed = true
		close(u.receive)
		u.receiveMu.Unlock()
		_ = u.tty.Close()
	})
}

func (u *User) JoinHub(room string, create *HubOptions) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.currentHub != nil {
		if u.currentHub.Name() == room {
			return nil
		}
	}

	var newHub Hub
	var err error
	if create != nil {
		newHub, err = u.hubMan.Create(room, *create)
	} else {
		newHub, err = u.hubMan.Open(room)
	}
	if err == nil {
		err = newHub.RegisterUser(u)
	}
	if err != nil {
		return u.tty.WriteLine(joinErrorText(err))
	}

	if u.currentHub != nil {
		oldHub := u.currentHub
		oldName := oldHub.Name()
		oldHub.UnregisterUser(u)
		if err := u.tty.WriteLine("Disconnecting from " + oldName + "..."); err != nil {
			return err
		}
	}

	u.currentHub = newHub
	if err := u.tty.WriteLine("Joined room " + room + "."); err != nil {
		return err
	}
	return nil
}

func joinErrorText(err error) string {
	switch {
	case errors.Is(err, ErrRoomExists):
		return "Someone else just created that room. Use /join again to enter it."
	case errors.Is(err, ErrRoomNotFound):
		return "That room no longer exists. Use /join again to create it."
	case errors.Is(err, ErrJoinRejected):
		return "Cannot join: the room is full, private, or you're already connected."
	default:
		return "Cannot join right now. Please try again in a moment."
	}
}

func (u *User) LeaveHub() {
	u.leaveHub(true)
}

func (u *User) leaveHub(notify bool) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.currentHub == nil {
		if notify {
			_ = u.tty.WriteLine("You are not connected to any room. Use /join <room>.")
		}
		return
	}

	oldName := u.currentHub.Name()
	u.currentHub.UnregisterUser(u)
	u.currentHub = nil
	if notify {
		_ = u.tty.WriteLine("Disconnecting from " + oldName + "...")
	}
}

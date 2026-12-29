package chat

import (
	"context"
	"fmt"
	"nite-chat/internal/chat/message"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

var MaxUsersPerRoom = 21

const (
	subscribeTimeout = 2 * time.Second
	subscribeRetry   = time.Second
	readyTimeout     = 3 * time.Second
)

type registerRequest struct {
	user   *message.User
	result chan<- bool
}

type unregisterRequest struct {
	user   *message.User
	result chan<- bool
}

type Hub struct {
	hubName    string
	info       roomInfo
	rdb        *redis.Client
	store      *roomStore
	users      map[*message.User]bool
	broadcast  chan *message.Message
	register   chan registerRequest
	unregister chan unregisterRequest
	checkEmpty chan chan<- struct{} // run closes the received channel when done
	list       chan chan<- []string // run sends the fingerprints of the hub's users
	done       chan struct{}
	ctx        context.Context // used by listen, cancelled in Shutdown
	cancel     context.CancelFunc
	ready      chan struct{} // closed once Redis confirms the subscription
	onEmpty    func(*Hub)

	shutdownOnce sync.Once
}

func NewHub(name string, info roomInfo, rdb *redis.Client, onEmpty ...func(*Hub)) *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	hub := &Hub{
		hubName:    name,
		info:       info,
		rdb:        rdb,
		store:      &roomStore{rdb: rdb},
		users:      make(map[*message.User]bool),
		broadcast:  make(chan *message.Message),
		register:   make(chan registerRequest),
		unregister: make(chan unregisterRequest),
		checkEmpty: make(chan chan<- struct{}),
		list:       make(chan chan<- []string),
		done:       make(chan struct{}),
		ctx:        ctx,
		cancel:     cancel,
		ready:      make(chan struct{}),
	}
	if len(onEmpty) > 0 {
		hub.onEmpty = onEmpty[0]
	}
	return hub
}

func (h *Hub) Run() {
	for {
		select {
		case <-h.done:
			return
		default:
		}

		select {
		case <-h.done:
			return
		case checked := <-h.checkEmpty:
			h.cleanupIfEmpty()
			close(checked)
		case reply := <-h.list:
			var fingerprints []string
			for user := range h.users {
				fingerprints = append(fingerprints, user.Fingerprint())
			}
			reply <- fingerprints
		case request := <-h.register:
			alreadyConnected := false
			for existingUser := range h.users {
				if existingUser.Fingerprint() == request.user.Fingerprint() {
					alreadyConnected = true
					break
				}
			}

			if !alreadyConnected {
				h.users[request.user] = true
			}
			request.result <- !alreadyConnected
		case request := <-h.unregister:
			if _, ok := h.users[request.user]; ok {
				delete(h.users, request.user)
				h.cleanupIfEmpty()
				request.result <- true
			} else {
				request.result <- false
			}
		case msg := <-h.broadcast:
			for user := range h.users {
				if !user.Send(msg) {
					fmt.Println("Failed to write to user:", user.Username())
					user.CloseConn() // ends the session, which unregisters the user
				}
			}
		}
	}
}

func (h *Hub) Shutdown() {
	h.shutdownOnce.Do(func() {
		close(h.done)
		h.cancel()
	})
}

func (h *Hub) cleanupIfEmpty() {
	if len(h.users) == 0 && h.onEmpty != nil {
		h.onEmpty(h)
	}
}

func (h *Hub) RegisterUser(user *message.User) error {
	if err := h.tryRegister(user); err != nil {
		checked := make(chan struct{})
		select {
		case h.checkEmpty <- checked:
			<-checked
		case <-h.done:
		}
		return err
	}

	fmt.Println("Register user:", user.Username())
	h.keepAlive()
	h.sendHistory(user)
	h.announce(user.Username() + " has joined your hub. Say Hi!")
	return nil
}

func (h *Hub) sendHistory(user *message.User) {
	ctx, cancel := redisContext()
	defer cancel()
	saved, err := h.store.history(ctx, h.info.ID)
	if err != nil {
		fmt.Println("Failed to read history:", err)
		return
	}
	var msgs []*message.Message
	for _, data := range saved {
		msg, err := message.DecodeMessage([]byte(data))
		if err != nil {
			fmt.Println("Ignoring invalid message:", err)
			continue
		}
		msgs = append(msgs, msg)
	}
	if len(msgs) > 0 && !user.Send(msgs...) {
		fmt.Println("Failed to send history to user:", user.Username())
	}
}

func (h *Hub) tryRegister(user *message.User) error {
	if allowed, err := h.mayJoin(user); err != nil {
		fmt.Println("Failed to check room access:", err)
		return message.ErrHubUnavailable
	} else if !allowed {
		return message.ErrJoinRejected
	}

	select {
	case <-h.ready:
	case <-h.done:
		return message.ErrHubUnavailable
	case <-time.After(readyTimeout):
		fmt.Println("Redis subscription not ready for hub:", h.hubName)
		return message.ErrHubUnavailable
	}

	ctx, cancel := redisContext()
	defer cancel()
	if entered, err := h.store.enterRoom(ctx, h.info.ID, user.Fingerprint()); err != nil {
		fmt.Println("Failed to enter room:", err)
		return message.ErrHubUnavailable
	} else if !entered {
		return message.ErrJoinRejected
	}

	result := make(chan bool, 1)

	select {
	case h.register <- registerRequest{
		user:   user,
		result: result,
	}:
	case <-h.done:
		h.leaveRoom(user)
		return message.ErrHubUnavailable
	}

	accepted := <-result
	if !accepted {
		h.leaveRoom(user)
		return message.ErrJoinRejected
	}
	return nil
}

func (h *Hub) leaveRoom(user *message.User) {
	ctx, cancel := redisContext()
	defer cancel()
	if err := h.store.leaveRoom(ctx, h.info.ID, user.Fingerprint()); err != nil {
		fmt.Println("Failed to leave room:", err)
	}
}

// mayJoin checks the invite list in Redis, so the answer is the same on every server.
func (h *Hub) mayJoin(user *message.User) (bool, error) {
	if !h.info.Private || user.Fingerprint() == h.info.Owner {
		return true, nil
	}
	ctx, cancel := redisContext()
	defer cancel()
	return h.store.isInvited(ctx, h.info.ID, user.Fingerprint())
}

func (h *Hub) isOwner(user *message.User) bool {
	return h.info.Private && user.Fingerprint() == h.info.Owner
}

func (h *Hub) InviteUser(inviter *message.User, targetFingerprint string) error {
	if !h.isOwner(inviter) {
		return message.ErrNotAllowed
	}

	ctx, cancel := redisContext()
	defer cancel()
	count, err := h.store.invitedCount(ctx, h.info.ID)
	if err != nil {
		fmt.Println("Failed to count invites:", err)
		return message.ErrHubUnavailable
	}
	if count+1 >= int64(MaxUsersPerRoom) {
		return message.ErrNotAllowed
	}

	if err := h.store.invite(ctx, h.info.ID, targetFingerprint); err != nil {
		fmt.Println("Failed to save invite:", err)
		return message.ErrHubUnavailable
	}
	if err := h.store.publishUserEvent(ctx, userEvent{
		Type: eventInvite,
		To:   targetFingerprint,
		Body: inviter.Username() + " invited you to join " + h.hubName + ".",
	}); err != nil {
		fmt.Println("Failed to send invite:", err)
		return message.ErrHubUnavailable
	}
	return nil
}

// KickUser revokes the invite first, so the target can't rejoin after being removed.
func (h *Hub) KickUser(owner *message.User, targetFingerprint string) error {
	if !h.isOwner(owner) {
		return message.ErrNotAllowed
	}

	ctx, cancel := redisContext()
	defer cancel()
	inRoom, err := h.store.isInRoom(ctx, h.info.ID, targetFingerprint)
	if err != nil {
		fmt.Println("Failed to check room members:", err)
		return message.ErrHubUnavailable
	}
	if !inRoom {
		return message.ErrNotAllowed
	}
	if err := h.store.uninvite(ctx, h.info.ID, targetFingerprint); err != nil {
		fmt.Println("Failed to revoke invite:", err)
		return message.ErrHubUnavailable
	}
	if err := h.store.publishUserEvent(ctx, userEvent{
		Type:   eventKick,
		To:     targetFingerprint,
		RoomID: h.info.ID,
	}); err != nil {
		fmt.Println("Failed to send kick:", err)
		return message.ErrHubUnavailable
	}
	return nil
}

// removeKicked runs on the server where the kicked user is connected.
func (h *Hub) removeKicked(user *message.User) {
	if h.remove(user) {
		h.announce(user.Username() + " was kicked from the hub.")
		user.CloseConn()
	}
}

// heartbeat keeps the room and its members in Redis for as long as someone is in the hub.
func (h *Hub) heartbeat() {
	ticker := time.NewTicker(roomRefreshPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-ticker.C:
			reply := make(chan []string, 1)
			select {
			case h.list <- reply:
			case <-h.done:
				return
			}
			if fingerprints := <-reply; len(fingerprints) > 0 {
				h.keepAlive()
				h.renewMembers(fingerprints)
			}
		}
	}
}

func (h *Hub) renewMembers(fingerprints []string) {
	ctx, cancel := redisContext()
	defer cancel()
	for _, fingerprint := range fingerprints {
		if _, err := h.store.enterRoom(ctx, h.info.ID, fingerprint); err != nil {
			fmt.Println("Failed to renew room members:", err)
			return
		}
	}
}

func (h *Hub) keepAlive() {
	ctx, cancel := redisContext()
	defer cancel()
	if err := h.store.keepAlive(ctx, h.hubName, h.info); err != nil {
		fmt.Printf("Failed to keep room %s alive: %v\n", h.hubName, err)
	}
}

func (h *Hub) UnregisterUser(user *message.User) {
	if h.remove(user) {
		fmt.Println("Unregister user:", user.Username())
		h.announce(user.Username() + " has left your hub.")
	}
}

// remove takes the user out of the hub. It returns false if they were not in it.
func (h *Hub) remove(user *message.User) bool {
	result := make(chan bool, 1)

	select {
	case h.unregister <- unregisterRequest{
		user:   user,
		result: result,
	}:
	case <-h.done:
		return false
	}

	if !<-result {
		return false
	}
	h.leaveRoom(user)
	return true
}

func (h *Hub) announce(body string) {
	if err := h.SendMessage(message.NewSystemMessage(body)); err != nil {
		fmt.Println("Failed to announce:", err)
	}
}

func (h *Hub) redisChannel() string {
	return "room:" + h.info.ID
}

func (h *Hub) SendMessage(msg *message.Message) error {
	data, err := msg.Encode()
	if err != nil {
		return fmt.Errorf("encode message: %w", err)
	}

	ctx, cancel := redisContext()
	defer cancel()
	if err := h.store.sendMessage(ctx, h.info.ID, h.redisChannel(), data); err != nil {
		return fmt.Errorf("send message: %w", err)
	}
	return nil
}

func (h *Hub) listen() {
	pubsub := h.rdb.Subscribe(h.ctx, h.redisChannel())
	defer pubsub.Close()

	for {
		_, err := pubsub.ReceiveTimeout(h.ctx, subscribeTimeout)
		if err == nil {
			break
		}
		select {
		case <-h.done:
			return
		case <-time.After(subscribeRetry):
			fmt.Println("Retrying Redis subscription:", err)
		}
	}
	close(h.ready)

	messages := pubsub.Channel()
	for {
		select {
		case <-h.done:
			return
		case incoming, ok := <-messages:
			if !ok {
				return
			}
			msg, err := message.DecodeMessage([]byte(incoming.Payload))
			if err != nil {
				fmt.Println("Ignoring invalid message:", err)
				continue
			}
			select {
			case h.broadcast <- msg:
			case <-h.done:
				return
			}
		}
	}
}

// func (h *Hub) unicastSystemMessage(user *message.User, body string) {
// 	if !user.Send(message.NewMessage(nil, body)) {
// 		fmt.Println("Failed to write to user:", user.Username())
// 	}
// }

func (h *Hub) Name() string {
	return h.hubName
}

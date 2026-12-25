package chat

import (
	"context"
	"fmt"
	"nite-chat/internal/chat/message"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	maxUsers = 21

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

type inviteRequest struct {
	inviter *message.User
	target  *message.User
	result  chan<- bool
}

type kickRequest struct {
	owner  *message.User
	target *message.User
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
	invite     chan inviteRequest
	kick       chan kickRequest
	unregister chan unregisterRequest
	checkEmpty chan chan<- struct{} // run closes the received channel when done
	done       chan struct{}
	ctx        context.Context // used by listen, cancelled in Shutdown
	cancel     context.CancelFunc
	ready      chan struct{} // closed once Redis confirms the subscription
	onEmpty    func(*Hub)
	userCount  atomic.Int64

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
		invite:     make(chan inviteRequest),
		kick:       make(chan kickRequest),
		unregister: make(chan unregisterRequest),
		checkEmpty: make(chan chan<- struct{}),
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
		case request := <-h.register:
			alreadyConnected := false
			for existingUser := range h.users {
				if existingUser.Fingerprint() == request.user.Fingerprint() {
					alreadyConnected = true
					break
				}
			}

			if !alreadyConnected && len(h.users) < maxUsers {
				h.users[request.user] = true
				h.userCount.Add(1)
				request.result <- true
			} else {
				request.result <- false
			}
		case request := <-h.invite:
			request.result <- h.info.Private &&
				request.inviter.Fingerprint() == h.info.Owner &&
				h.users[request.inviter] &&
				request.target.Fingerprint() != h.info.Owner
		case request := <-h.kick:
			accepted := h.info.Private &&
				request.owner.Fingerprint() == h.info.Owner &&
				h.users[request.owner] &&
				h.users[request.target]

			if accepted {
				delete(h.users, request.target)
				h.userCount.Add(-1)

				kickMessage := message.NewSystemMessage(request.target.Username() + " was kicked from the hub.")
				for user := range h.users {
					user.Send(kickMessage)
				}

				request.target.CloseConn()
				h.cleanupIfEmpty()
			}
			request.result <- accepted
		case request := <-h.unregister:
			if _, ok := h.users[request.user]; ok {
				delete(h.users, request.user)
				h.userCount.Add(-1)
				h.cleanupIfEmpty()
				request.result <- true
			} else {
				request.result <- false
			}
		case msg := <-h.broadcast:
			var failed []*message.User
			for user := range h.users {
				if !user.Send(msg) {
					fmt.Println("Failed to write to user:", user.Username())
					failed = append(failed, user)
				}
			}
			for _, user := range failed {
				delete(h.users, user)
				h.userCount.Add(-1)
				user.CloseConn()
			}
			if len(failed) > 0 {
				h.cleanupIfEmpty()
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
	h.announce(user.Username() + " has joined your hub. Say Hi!")
	return nil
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

	result := make(chan bool, 1)

	select {
	case h.register <- registerRequest{
		user:   user,
		result: result,
	}:
	case <-h.done:
		return message.ErrHubUnavailable
	}

	accepted := <-result
	if !accepted {
		return message.ErrJoinRejected
	}
	return nil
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

func (h *Hub) InviteUser(inviter *message.User, target *message.User) error {
	result := make(chan bool, 1)
	select {
	case h.invite <- inviteRequest{inviter: inviter, target: target, result: result}:
	case <-h.done:
		return message.ErrHubUnavailable
	}
	if !<-result {
		return message.ErrNotAllowed
	}

	ctx, cancel := redisContext()
	defer cancel()
	count, err := h.store.invitedCount(ctx, h.info.ID)
	if err != nil {
		fmt.Println("Failed to count invites:", err)
		return message.ErrHubUnavailable
	}
	if count+1 >= maxUsers {
		return message.ErrNotAllowed
	}

	if err := h.store.invite(ctx, h.info.ID, target.Fingerprint()); err != nil {
		fmt.Println("Failed to save invite:", err)
		return message.ErrHubUnavailable
	}
	if !target.Send(message.NewSystemMessage(
		inviter.Username() + " invited you to join " + h.hubName + ".",
	)) {
		if err := h.store.uninvite(ctx, h.info.ID, target.Fingerprint()); err != nil {
			fmt.Println("Failed to undo invite:", err)
		}
		return message.ErrHubUnavailable
	}
	return nil
}

func (h *Hub) KickUser(owner *message.User, target *message.User) error {
	result := make(chan bool, 1)

	select {
	case h.kick <- kickRequest{
		owner:  owner,
		target: target,
		result: result,
	}:
	case <-h.done:
		return message.ErrHubUnavailable
	}
	if !<-result {
		return message.ErrNotAllowed
	}

	ctx, cancel := redisContext()
	defer cancel()
	if err := h.store.uninvite(ctx, h.info.ID, target.Fingerprint()); err != nil {
		fmt.Println("Failed to revoke invite:", err)
		return message.ErrInviteNotRevoked
	}
	return nil
}

// heartbeat keeps the room's info in Redis for as long as someone is in the hub.
func (h *Hub) heartbeat() {
	ticker := time.NewTicker(roomRefreshPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-ticker.C:
			if h.userCount.Load() > 0 {
				h.keepAlive()
			}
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
	result := make(chan bool, 1)

	select {
	case h.unregister <- unregisterRequest{
		user:   user,
		result: result,
	}:
	case <-h.done:
		return
	}

	removed := <-result
	if !removed {
		return
	}

	fmt.Println("Unregister user:", user.Username())
	h.announce(user.Username() + " has left your hub.")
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
	if err := h.rdb.Publish(ctx, h.redisChannel(), data).Err(); err != nil {
		return fmt.Errorf("publish message: %w", err)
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

func (h *Hub) HubDetails() (string, int) {
	return h.hubName, int(h.userCount.Load())
}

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

	publishTimeout   = 2 * time.Second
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
	rdb        *redis.Client
	users      map[*message.User]bool
	broadcast  chan *message.Message
	register   chan registerRequest
	invite     chan inviteRequest
	kick       chan kickRequest
	unregister chan unregisterRequest
	done       chan struct{}
	ctx        context.Context // used by listen, cancelled in Shutdown
	cancel     context.CancelFunc
	ready      chan struct{} // closed once Redis confirms the subscription
	onEmpty    func(*Hub)
	userCount  atomic.Int64

	isPrivate        bool
	allowedUsers     map[string]struct{}
	ownerFingerprint string

	shutdownOnce sync.Once
}

func NewHub(name string, options message.HubOptions, rdb *redis.Client, onEmpty ...func(*Hub)) *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	hub := &Hub{
		hubName:    name,
		rdb:        rdb,
		users:      make(map[*message.User]bool),
		broadcast:  make(chan *message.Message),
		register:   make(chan registerRequest),
		invite:     make(chan inviteRequest),
		kick:       make(chan kickRequest),
		unregister: make(chan unregisterRequest),
		done:       make(chan struct{}),
		ctx:        ctx,
		cancel:     cancel,
		ready:      make(chan struct{}),
	}
	if len(onEmpty) > 0 {
		hub.onEmpty = onEmpty[0]
	}
	if options.Private {
		hub.isPrivate = true
		hub.allowedUsers = make(map[string]struct{})
		hub.ownerFingerprint = options.OwnerFingerprint
		hub.allowedUsers[options.OwnerFingerprint] = struct{}{}
	}
	return hub
}

func (h *Hub) Run() {
	for {
		select {
		case <-h.done:
			return
		case request := <-h.register:
			alreadyConnected := false
			for existingUser := range h.users {
				if existingUser.Fingerprint() == request.user.Fingerprint() {
					alreadyConnected = true
					break
				}
			}

			allowed := !h.isPrivate
			if h.isPrivate {
				_, allowed = h.allowedUsers[request.user.Fingerprint()]
			}
			if !alreadyConnected && allowed && len(h.users) < maxUsers {
				h.users[request.user] = true
				h.userCount.Add(1)
				request.result <- true
			} else {
				request.result <- false
			}
		case request := <-h.invite:
			accepted := h.isPrivate &&
				request.inviter.Fingerprint() == h.ownerFingerprint &&
				h.users[request.inviter] &&
				request.target.Fingerprint() != h.ownerFingerprint &&
				len(h.allowedUsers) < maxUsers
			if accepted {
				accepted = request.target.Send(message.NewSystemMessage(
					request.inviter.Username() + " invited you to join " + h.hubName + ".",
				))
				if accepted {
					h.allowedUsers[request.target.Fingerprint()] = struct{}{}
				}
			}
			request.result <- accepted
		case request := <-h.kick:
			accepted := h.isPrivate &&
				request.owner.Fingerprint() == h.ownerFingerprint &&
				h.users[request.owner] &&
				h.users[request.target]

			if accepted {
				delete(h.users, request.target)
				delete(h.allowedUsers, request.target.Fingerprint())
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

	fmt.Println("Register user:", user.Username())
	h.announce(user.Username() + " has joined your hub. Say Hi!")
	return nil
}

func (h *Hub) InviteUser(inviter *message.User, target *message.User) bool {
	result := make(chan bool, 1)
	select {
	case h.invite <- inviteRequest{inviter: inviter, target: target, result: result}:
		return <-result
	case <-h.done:
		return false
	}
}

func (h *Hub) KickUser(owner *message.User, target *message.User) bool {
	result := make(chan bool, 1)

	select {
	case h.kick <- kickRequest{
		owner:  owner,
		target: target,
		result: result,
	}:
		return <-result
	case <-h.done:
		return false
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
	return "room:" + h.hubName
}

func (h *Hub) SendMessage(msg *message.Message) error {
	data, err := msg.Encode()
	if err != nil {
		return fmt.Errorf("encode message: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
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

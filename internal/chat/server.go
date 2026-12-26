package chat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"nite-chat/internal/chat/message"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/ssh"
)

const shutdownTimeout = 5 * time.Second

var (
	MaxConnections      = 500
	MaxConnectionsPerIP = 5
)

type Server struct {
	address string
	config  *ssh.ServerConfig
	rdb     *redis.Client
	store   *roomStore
	hubMan  *HubManager

	connsMu     sync.Mutex
	conns       int
	connsByIP   map[string]int
	usersMu     sync.RWMutex
	onlineUsers map[string]*message.User
	sessions    sync.WaitGroup
	mu          sync.Mutex
	listener    net.Listener
	closed      bool
}

func NewServer(address string, signer ssh.Signer, rdb *redis.Client) *Server {
	s := &Server{
		address:     address,
		rdb:         rdb,
		store:       &roomStore{rdb: rdb},
		connsByIP:   make(map[string]int),
		onlineUsers: make(map[string]*message.User),
	}
	s.hubMan = NewHubManager(rdb)
	s.config = &ssh.ServerConfig{
		MaxAuthTries: 3,
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{
				Extensions: map[string]string{"fingerprint": ssh.FingerprintSHA256(key)},
			}, nil
		},
	}
	s.config.AddHostKey(signer)
	return s
}

func (s *Server) Ban(username string) (string, error) {
	fingerprint, err := s.hubMan.FindUser(username)
	if err != nil {
		return "", err
	}
	ctx, cancel := redisContext()
	defer cancel()
	if err := s.store.ban(ctx, fingerprint); err != nil {
		return "", err
	}
	if err := s.store.publishUserEvent(ctx, userEvent{Type: eventBan, To: fingerprint}); err != nil {
		return "", fmt.Errorf("banned %s, but could not disconnect them: %w", fingerprint, err)
	}
	return fingerprint, nil
}

func (s *Server) Unban(fingerprint string) (bool, error) {
	ctx, cancel := redisContext()
	defer cancel()
	return s.store.unban(ctx, fingerprint)
}

func (s *Server) isBanned(fingerprint string) (bool, error) {
	ctx, cancel := redisContext()
	defer cancel()
	return s.store.isBanned(ctx, fingerprint)
}

func (s *Server) acquireConn(ip string) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.conns >= MaxConnections || s.connsByIP[ip] >= MaxConnectionsPerIP {
		return false
	}
	s.conns++
	s.connsByIP[ip]++
	return true
}

func (s *Server) releaseConn(ip string) {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	s.conns--
	s.connsByIP[ip]--
	if s.connsByIP[ip] == 0 {
		delete(s.connsByIP, ip)
	}
}

func (s *Server) Shutdown() error {
	err := s.closeListener()

	s.usersMu.RLock()
	for _, user := range s.onlineUsers {
		go user.Disconnect("The server is shutting down.")
	}
	s.usersMu.RUnlock()

	done := make(chan struct{})
	go func() {
		s.sessions.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownTimeout):
		fmt.Println("Some sessions did not end in time")
	}
	return err
}

func (s *Server) closeListener() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	listener := s.listener

	if listener == nil {
		return nil
	}
	return listener.Close()
}

func (s *Server) ListenAndServe() error {
	listener, err := net.Listen("tcp", s.address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.address, err)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = listener.Close()
		return nil
	}
	s.listener = listener
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.listener = nil
		s.mu.Unlock()

		_ = listener.Close()
	}()

	events := s.rdb.Subscribe(context.Background(), userEventsChannel)
	defer events.Close()
	go s.handleUserEvents(events.Channel())

	fmt.Println("Listening on " + listener.Addr().String())

	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept connection: %w", err)
		}
		// shortcut: behind a load balancer all users share its IP, PROXY protocol then
		ip, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		if !s.acquireConn(ip) {
			fmt.Println("Connection limit reached, refused", ip)
			_ = conn.Close()
			continue
		}
		go func() {
			defer s.releaseConn(ip)
			s.handleConnection(conn)
		}()
	}
}

func (s *Server) handleUserEvents(events <-chan *redis.Message) {
	for incoming := range events {
		var event userEvent
		if err := json.Unmarshal([]byte(incoming.Payload), &event); err != nil {
			fmt.Println("Ignoring invalid user event:", err)
			continue
		}
		s.usersMu.RLock()
		user := s.onlineUsers[event.To]
		s.usersMu.RUnlock()
		if user == nil { // connected to another server
			continue
		}

		switch event.Type {
		case eventInvite:
			user.Send(message.NewSystemMessage(event.Body))
		case eventKick:
			if hub := s.hubMan.findByID(event.RoomID); hub != nil {
				hub.removeKicked(user)
			}
		case eventBan:
			user.CloseConn()
		}
	}
}

func (s *Server) holdUser(user *message.User, sessionID string) (bool, error) {
	ctx, cancel := redisContext()
	defer cancel()
	return s.store.holdUser(ctx, user.Fingerprint(), user.Username(), sessionID)
}

func (s *Server) registerOnlineUser(user *message.User, sessionID string) (bool, error) {
	if held, err := s.holdUser(user, sessionID); !held || err != nil {
		return false, err
	}

	s.usersMu.Lock()
	defer s.usersMu.Unlock()
	s.onlineUsers[user.Fingerprint()] = user
	return true, nil
}

func (s *Server) keepOnline(user *message.User, sessionID string, ended <-chan struct{}) {
	ticker := time.NewTicker(roomRefreshPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ended:
			return
		case <-ticker.C:
			held, err := s.holdUser(user, sessionID)
			if err != nil {
				fmt.Println("Failed to renew login:", err)
			} else if !held { // expired during an outage and the key logged in elsewhere
				user.CloseConn()
			}
		}
	}
}

func (s *Server) unregisterOnlineUser(user *message.User, sessionID string) {
	s.usersMu.Lock()
	if s.onlineUsers[user.Fingerprint()] == user {
		delete(s.onlineUsers, user.Fingerprint())
	}
	s.usersMu.Unlock()

	ctx, cancel := redisContext()
	defer cancel()
	if err := s.store.releaseUser(ctx, user.Fingerprint(), user.Username(), sessionID); err != nil {
		fmt.Println("Failed to release login:", err)
	}
}

func (s *Server) handleConnection(conn net.Conn) {
	err := conn.SetDeadline(time.Now().Add(30 * time.Second))
	if err != nil {
		fmt.Println("Error setting deadline:", err)
		return
	}

	sshConn, channels, requests, err := ssh.NewServerConn(conn, s.config)
	if err != nil {
		fmt.Println("SSH Handshake failed:", err)
		conn.Close()
		return
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		fmt.Println("Failed to clear connection deadline", err)
		_ = sshConn.Close()
		return
	}

	fp := sshConn.Permissions.Extensions["fingerprint"]

	fmt.Printf("New SSH connection from %s (%s)\n", sshConn.RemoteAddr(), sshConn.ClientVersion())

	go ssh.DiscardRequests(requests)
	defer func() {
		if err := sshConn.Close(); err != nil {
			fmt.Println(err)
		}
	}()

	for newChannel := range channels {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}

		channel, requests, err := newChannel.Accept()
		if err != nil {
			fmt.Println("Failed to accept the channel:", err)
			return
		}

		username, err := message.ValidateUsername(sshConn.User())
		if err != nil {
			fmt.Println("Rejected session:", err)
			rejectSession(channel, requests, fmt.Sprintf(
				"Invalid username %q.\r\n%s\r\nConnect with: ssh <name>@<host> -p <port>\r\n",
				sshConn.User(), message.UsernameRules,
			))
			continue
		}

		user := message.NewUser(s.hubMan, fp, username, channel)
		sessionID := rand.Text()
		ok, err := s.registerOnlineUser(user, sessionID)
		if err != nil {
			fmt.Println("User register request failed:", err)
			rejectSession(channel, requests, "Cannot log in right now. Please try again in a moment.\r\n")
			continue
		}
		if !ok {
			fmt.Println("User register request failed: already connected")
			rejectSession(channel, requests, fmt.Sprintf(
				"Already connected, %q.\r\nCheck for other terminal open, or try again in 30 seconds.\r\n",
				sshConn.User(),
			))
			continue
		}
		if banned, err := s.isBanned(fp); banned || err != nil {
			s.unregisterOnlineUser(user, sessionID)
			reason := "You are banned from this server.\r\n"
			if err != nil {
				fmt.Println("Failed to check bans:", err)
				reason = "Cannot log in right now. Please try again in a moment.\r\n"
			}
			rejectSession(channel, requests, reason)
			continue
		}
		s.sessions.Go(func() {
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				user.HandleSession(requests)
			}()
			s.keepOnline(user, sessionID, ended)
			s.unregisterOnlineUser(user, sessionID)
		})
	}
}

func rejectSession(channel ssh.Channel, requests <-chan *ssh.Request, reason string) {
	go func() {
		for req := range requests {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	}()
	_, _ = channel.Stderr().Write([]byte(reason))
	_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
	_ = channel.Close()
}

package chat

import (
	"errors"
	"fmt"
	"net"
	"nite-chat/internal/chat/message"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/ssh"
)

type Server struct {
	address string
	config  *ssh.ServerConfig
	rdb     *redis.Client
	hubMan  *HubManager

	allowlistOnly  bool
	keysMu         sync.RWMutex
	authorizedKeys map[string]struct{}
	usersMu        sync.RWMutex
	onlineUsers    map[string]*message.User
	usersByName    map[string]*message.User
	mu             sync.Mutex
	listener       net.Listener
	closed         bool
}

func NewServer(address string, signer ssh.Signer, rdb *redis.Client, allowlistOnly bool) *Server {
	s := &Server{
		address:        address,
		rdb:            rdb,
		allowlistOnly:  allowlistOnly,
		authorizedKeys: make(map[string]struct{}),
		onlineUsers:    make(map[string]*message.User),
		usersByName:    make(map[string]*message.User),
	}
	s.hubMan = NewHubManager(s, rdb)
	s.config = &ssh.ServerConfig{
		MaxAuthTries: 3,
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			fp := ssh.FingerprintSHA256(key)
			if s.allowlistOnly && !s.isAuthorizedKey(fp) {
				return nil, fmt.Errorf("%s is not authorized", fp)
			}
			s.addAuthorizedKey(fp)
			return &ssh.Permissions{
				Extensions: map[string]string{"fingerprint": fp},
			}, nil
		},
	}
	s.config.AddHostKey(signer)
	return s
}

func (s *Server) isAuthorizedKey(key string) bool {
	s.keysMu.RLock()
	defer s.keysMu.RUnlock()
	_, ok := s.authorizedKeys[key]
	return ok
}

func (s *Server) addAuthorizedKey(key string) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	s.authorizedKeys[key] = struct{}{}
}

func (s *Server) Shutdown() error {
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

	fmt.Println("Listening on " + listener.Addr().String())

	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept connection: %w", err)
		}
		go s.handleConnection(conn)
	}
}

func (s *Server) findOnlineUser(username string) *message.User {
	s.usersMu.RLock()
	defer s.usersMu.RUnlock()
	return s.usersByName[username]
}

func (s *Server) registerOnlineUser(user *message.User) bool {
	s.usersMu.Lock()
	defer s.usersMu.Unlock()

	if _, ok := s.onlineUsers[user.Fingerprint()]; ok {
		return false
	}

	if _, ok := s.usersByName[user.Username()]; ok {
		return false
	}

	s.onlineUsers[user.Fingerprint()] = user
	s.usersByName[user.Username()] = user
	return true
}

func (s *Server) unregisterOnlineUser(user *message.User) {
	s.usersMu.Lock()
	defer s.usersMu.Unlock()
	if s.onlineUsers[user.Fingerprint()] == user {
		delete(s.onlineUsers, user.Fingerprint())
		delete(s.usersByName, user.Username())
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
		ok := s.registerOnlineUser(user)
		if !ok {
			fmt.Println("User register request failed: already connected")
			rejectSession(channel, requests, fmt.Sprintf(
				"Already connected, %q.\r\nCheck for other terminal open.\r\n",
				sshConn.User(),
			))
			continue
		}
		go func() {
			defer s.unregisterOnlineUser(user)
			user.HandleSession(requests)
		}()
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

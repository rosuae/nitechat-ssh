package chat

import (
	"crypto/rand"
	"errors"
	"fmt"
	"nite-chat/internal/chat/message"
	"slices"
	"sync"

	"github.com/redis/go-redis/v9"
)

type HubManager struct {
	rdb   *redis.Client
	store *roomStore
	hubs  map[string]*Hub
	mu    sync.RWMutex
}

type HubInfo = message.HubInfo

func NewHubManager(rdb *redis.Client) *HubManager {
	return &HubManager{
		rdb:   rdb,
		store: &roomStore{rdb: rdb},
		hubs:  make(map[string]*Hub),
	}
}

// Create makes a new room. It returns ErrRoomExists if any server already has one
// with this name, so the caller's options are never silently ignored.
func (m *HubManager) Create(name string, options message.HubOptions) (message.Hub, error) {
	if m.Find(name) != nil {
		return nil, message.ErrRoomExists
	}

	info := roomInfo{ID: rand.Text(), Private: options.Private, Owner: options.OwnerFingerprint}
	ctx, cancel := redisContext()
	defer cancel()
	created, err := m.store.create(ctx, name, info)
	if err != nil {
		fmt.Println("Failed to create room:", err)
		return nil, message.ErrHubUnavailable
	}
	if !created {
		return nil, message.ErrRoomExists
	}

	hub := m.openHub(name, info)
	if hub.info.ID != info.ID {
		return nil, message.ErrRoomExists
	}
	return hub, nil
}

func (m *HubManager) Open(name string) (message.Hub, error) {
	if hub := m.Find(name); hub != nil {
		return hub, nil
	}

	ctx, cancel := redisContext()
	defer cancel()
	info, found, err := m.store.get(ctx, name)
	if err != nil {
		fmt.Println("Failed to open room:", err)
		return nil, message.ErrHubUnavailable
	}
	if !found {
		return nil, message.ErrRoomNotFound
	}
	return m.openHub(name, info), nil
}

func (m *HubManager) openHub(name string, info roomInfo) *Hub {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hub, ok := m.hubs[name]; ok { // another goroutine may have opened it
		return hub
	}
	h := NewHub(name, info, m.rdb, func(hub *Hub) {
		m.deleteIfEmpty(name, hub)
	})
	m.hubs[name] = h
	go h.Run()
	go h.listen()
	go h.heartbeat()
	fmt.Printf("Opened hub: %s\n", name)
	return h
}

// ListRooms returns the rooms and user counts of all servers.
func (m *HubManager) ListRooms() ([]HubInfo, error) {
	ctx, cancel := redisContext()
	defer cancel()
	names, err := m.store.names(ctx)
	if err != nil {
		fmt.Println("Failed to list rooms:", err)
		return nil, message.ErrHubUnavailable
	}

	slices.Sort(names)
	var hubs []HubInfo
	for _, name := range slices.Compact(names) {
		info, found, err := m.store.get(ctx, name)
		if err != nil {
			fmt.Println("Failed to list rooms:", err)
			return nil, message.ErrHubUnavailable
		}
		if !found { // expired since names was read
			continue
		}
		count, err := m.store.countRoom(ctx, info.ID)
		if err != nil {
			fmt.Println("Failed to count room users:", err)
			return nil, message.ErrHubUnavailable
		}
		hubs = append(hubs, HubInfo{Name: name, Count: count})
	}
	return hubs, nil
}

func (m *HubManager) RoomExists(name string) (bool, error) {
	if m.Find(name) != nil {
		return true, nil
	}
	ctx, cancel := redisContext()
	defer cancel()
	_, found, err := m.store.get(ctx, name)
	if err != nil {
		fmt.Println("Failed to look up room:", err)
		return false, message.ErrHubUnavailable
	}
	return found, nil
}

func (m *HubManager) Find(name string) *Hub {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hubs[name]
}

func (m *HubManager) findByID(roomID string) *Hub {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, hub := range m.hubs {
		if hub.info.ID == roomID {
			return hub
		}
	}
	return nil
}

// FindUser returns the fingerprint of a user connected to any server.
func (m *HubManager) FindUser(username string) (string, error) {
	ctx, cancel := redisContext()
	defer cancel()
	fingerprint, err := m.store.findUser(ctx, username)
	if errors.Is(err, redis.Nil) {
		return "", message.ErrUserNotFound
	}
	if err != nil {
		fmt.Println("Failed to find user:", err)
		return "", message.ErrHubUnavailable
	}
	return fingerprint, nil
}

// delete (to do: handle users still in a room)
func (m *HubManager) Delete(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hub := m.hubs[name]
	if hub != nil {
		hub.Shutdown()
	}

	delete(m.hubs, name)
}

func (m *HubManager) deleteIfEmpty(name string, hub *Hub) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hubs[name] != hub {
		return
	}

	hub.Shutdown()
	delete(m.hubs, name)
}

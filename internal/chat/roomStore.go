package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	redisTimeout = 2 * time.Second

	roomTTL           = 30 * time.Second
	roomRefreshPeriod = 10 * time.Second
	inviteTTL         = 24 * time.Hour

	roomInfoPrefix    = "room-info:"
	userEventsChannel = "user-events"
	bannedKey         = "banned" // never expires

	historySize = 30
)

var errRoomReplaced = errors.New("another room took this name")

type roomInfo struct {
	ID      string `json:"id"`
	Private bool   `json:"private"`
	Owner   string `json:"owner"`
}

const (
	eventInvite = "invite"
	eventKick   = "kick"
	eventBan    = "ban"
)

type userEvent struct {
	Type   string `json:"type"`
	To     string `json:"to"` // fingerprint
	RoomID string `json:"room_id,omitempty"`
	Body   string `json:"body,omitempty"`
}

var (
	// saves the login, or renews it if this session already holds it
	holdUserScript = redis.NewScript(`
local session = redis.call('GET', KEYS[1])
if session and session ~= ARGV[1] then return 0 end
local owner = redis.call('GET', KEYS[2])
if owner and owner ~= ARGV[2] then return 0 end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[3])
redis.call('SET', KEYS[2], ARGV[2], 'EX', ARGV[3])
return 1`)

	// deletes the login only if this session still holds it
	releaseUserScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1], KEYS[2])`)

	// adds or renews a room member, unless the room is full; the score is the expiry time
	enterRoomScript = redis.NewScript(`
local now = tonumber(redis.call('TIME')[1])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if not redis.call('ZSCORE', KEYS[1], ARGV[1]) and redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[2]) then return 0 end
redis.call('ZADD', KEYS[1], now + ARGV[3], ARGV[1])
redis.call('EXPIRE', KEYS[1], ARGV[3])
return 1`)

	countRoomScript = redis.NewScript(`
return redis.call('ZCOUNT', KEYS[1], '(' .. redis.call('TIME')[1], '+inf')`)
)

type roomStore struct {
	rdb *redis.Client
}

func redisContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisTimeout)
}

func roomInfoKey(name string) string {
	return roomInfoPrefix + name
}

func onlineKeys(fingerprint, username string) []string {
	return []string{"online:" + fingerprint, onlineNameKey(username)}
}

func onlineNameKey(username string) string {
	return "online-name:" + username
}

func roomUsersKey(roomID string) string {
	return "room-users:" + roomID
}

func invitedKey(roomID string) string {
	return "room-invited:" + roomID
}

func historyKey(roomID string) string {
	return "room-history:" + roomID
}

func (s *roomStore) create(ctx context.Context, name string, info roomInfo) (bool, error) {
	data, err := json.Marshal(info)
	if err != nil {
		return false, fmt.Errorf("encode room info: %w", err)
	}
	return s.rdb.SetNX(ctx, roomInfoKey(name), data, roomTTL).Result()
}

func (s *roomStore) get(ctx context.Context, name string) (info roomInfo, found bool, err error) {
	data, err := s.rdb.Get(ctx, roomInfoKey(name)).Bytes()
	if errors.Is(err, redis.Nil) {
		return roomInfo{}, false, nil
	}
	if err != nil {
		return roomInfo{}, false, fmt.Errorf("read room info: %w", err)
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return roomInfo{}, false, fmt.Errorf("decode room info: %w", err)
	}
	return info, true, nil
}

func (s *roomStore) keepAlive(ctx context.Context, name string, info roomInfo) error {
	current, found, err := s.get(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		created, err := s.create(ctx, name, info)
		if err == nil && !created {
			return errRoomReplaced
		}
		return err
	}
	if current.ID != info.ID {
		return errRoomReplaced
	}
	if err := s.rdb.Expire(ctx, roomInfoKey(name), roomTTL).Err(); err != nil {
		return err
	}
	if err := s.rdb.Expire(ctx, historyKey(info.ID), roomTTL).Err(); err != nil {
		return err
	}
	return s.rdb.Expire(ctx, invitedKey(info.ID), inviteTTL).Err()
}

func (s *roomStore) names(ctx context.Context) ([]string, error) {
	var names []string
	iter := s.rdb.Scan(ctx, 0, roomInfoPrefix+"*", 100).Iterator()
	for iter.Next(ctx) {
		names = append(names, strings.TrimPrefix(iter.Val(), roomInfoPrefix))
	}
	return names, iter.Err()
}

func (s *roomStore) invite(ctx context.Context, roomID, fingerprint string) error {
	_, err := s.rdb.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.SAdd(ctx, invitedKey(roomID), fingerprint)
		pipe.Expire(ctx, invitedKey(roomID), inviteTTL)
		return nil
	})
	return err
}

func (s *roomStore) uninvite(ctx context.Context, roomID, fingerprint string) error {
	return s.rdb.SRem(ctx, invitedKey(roomID), fingerprint).Err()
}

func (s *roomStore) isInvited(ctx context.Context, roomID, fingerprint string) (bool, error) {
	return s.rdb.SIsMember(ctx, invitedKey(roomID), fingerprint).Result()
}

func (s *roomStore) invitedCount(ctx context.Context, roomID string) (int64, error) {
	return s.rdb.SCard(ctx, invitedKey(roomID)).Result()
}

func (s *roomStore) sendMessage(ctx context.Context, roomID, channel string, data []byte) error {
	_, err := s.rdb.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.RPush(ctx, historyKey(roomID), data)
		pipe.LTrim(ctx, historyKey(roomID), -historySize, -1)
		pipe.Expire(ctx, historyKey(roomID), roomTTL)
		pipe.Publish(ctx, channel, data)
		return nil
	})
	return err
}

func (s *roomStore) history(ctx context.Context, roomID string) ([]string, error) {
	return s.rdb.LRange(ctx, historyKey(roomID), 0, -1).Result()
}

// holdUser returns false if the key is already logged in with another session.
func (s *roomStore) holdUser(ctx context.Context, fingerprint, username, sessionID string) (bool, error) {
	return holdUserScript.Run(ctx, s.rdb, onlineKeys(fingerprint, username),
		sessionID, fingerprint, int(roomTTL.Seconds())).Bool()
}

func (s *roomStore) releaseUser(ctx context.Context, fingerprint, username, sessionID string) error {
	return releaseUserScript.Run(ctx, s.rdb, onlineKeys(fingerprint, username), sessionID).Err()
}

func (s *roomStore) findUser(ctx context.Context, username string) (string, error) {
	return s.rdb.Get(ctx, onlineNameKey(username)).Result()
}

// enterRoom adds the user, or renews them if already inside. It returns false if the room is full.
func (s *roomStore) enterRoom(ctx context.Context, roomID, fingerprint string) (bool, error) {
	return enterRoomScript.Run(ctx, s.rdb, []string{roomUsersKey(roomID)},
		fingerprint, MaxUsersPerRoom, int(roomTTL.Seconds())).Bool()
}

func (s *roomStore) leaveRoom(ctx context.Context, roomID, fingerprint string) error {
	return s.rdb.ZRem(ctx, roomUsersKey(roomID), fingerprint).Err()
}

func (s *roomStore) isInRoom(ctx context.Context, roomID, fingerprint string) (bool, error) {
	err := s.rdb.ZScore(ctx, roomUsersKey(roomID), fingerprint).Err()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	return err == nil, err
}

func (s *roomStore) countRoom(ctx context.Context, roomID string) (int, error) {
	return countRoomScript.Run(ctx, s.rdb, []string{roomUsersKey(roomID)}).Int()
}

func (s *roomStore) publishUserEvent(ctx context.Context, event userEvent) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return s.rdb.Publish(ctx, userEventsChannel, data).Err()
}

func (s *roomStore) ban(ctx context.Context, fingerprint string) error {
	return s.rdb.SAdd(ctx, bannedKey, fingerprint).Err()
}

func (s *roomStore) unban(ctx context.Context, fingerprint string) (bool, error) {
	removed, err := s.rdb.SRem(ctx, bannedKey, fingerprint).Result()
	return removed > 0, err
}

func (s *roomStore) isBanned(ctx context.Context, fingerprint string) (bool, error) {
	return s.rdb.SIsMember(ctx, bannedKey, fingerprint).Result()
}

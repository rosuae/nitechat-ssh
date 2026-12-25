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
	inviteTTL = 24 * time.Hour

	roomInfoPrefix = "room-info:"
)

var errRoomReplaced = errors.New("another room took this name")

type roomInfo struct {
	ID      string `json:"id"`
	Private bool   `json:"private"`
	Owner   string `json:"owner"`
}

type roomStore struct {
	rdb *redis.Client
}

func redisContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisTimeout)
}

func roomInfoKey(name string) string {
	return roomInfoPrefix + name
}

func invitedKey(roomID string) string {
	return "room-invited:" + roomID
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

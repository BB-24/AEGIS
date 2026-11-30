package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

var shardBucket = []byte("shards")

type BoltStore struct {
	db *bolt.DB
}

func NewBoltStore(path string) (*BoltStore, error) {
	if path == "" {
		return nil, errors.New("BoltDB storage path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create BoltDB directory: %w", err)
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("open BoltDB storage: %w", err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(shardBucket)
		return err
	}); err != nil {
		initErr := fmt.Errorf("initialize BoltDB storage: %w", err)
		if closeErr := db.Close(); closeErr != nil {
			return nil, errors.Join(initErr, fmt.Errorf("close BoltDB after initialization failure: %w", closeErr))
		}
		return nil, initErr
	}
	return &BoltStore{db: db}, nil
}

func (s *BoltStore) Put(ctx context.Context, shardID string, data []byte) error {
	if err := validateShardID(shardID); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(shardBucket).Put([]byte(shardID), encodeRecord(data))
	}); err != nil {
		return fmt.Errorf("store shard in BoltDB: %w", err)
	}
	return nil
}

func (s *BoltStore) Get(ctx context.Context, shardID string) ([]byte, error) {
	if err := validateShardID(shardID); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	var record []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		value := tx.Bucket(shardBucket).Get([]byte(shardID))
		if value == nil {
			return ErrNotFound
		}
		record = bytes.Clone(value)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read shard from BoltDB: %w", err)
	}
	data, _, err := decodeRecord(record)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (s *BoltStore) Delete(ctx context.Context, shardID string) error {
	if err := validateShardID(shardID); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(shardBucket)
		if bucket.Get([]byte(shardID)) == nil {
			return ErrNotFound
		}
		return bucket.Delete([]byte(shardID))
	}); err != nil {
		return fmt.Errorf("delete shard from BoltDB: %w", err)
	}
	return nil
}

func (s *BoltStore) List(ctx context.Context, prefix string) ([]ShardInfo, error) {
	shards := make([]ShardInfo, 0)
	err := s.db.View(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(shardBucket).Cursor()
		for shardID, record := cursor.First(); shardID != nil; shardID, record = cursor.Next() {
			if err := checkContext(ctx); err != nil {
				return err
			}
			if !strings.HasPrefix(string(shardID), prefix) {
				continue
			}
			createdAt, err := decodeRecordHeader(record)
			if err != nil {
				return fmt.Errorf("read shard metadata: %w", err)
			}
			shards = append(shards, ShardInfo{
				ID:        string(bytes.Clone(shardID)),
				Size:      int64(len(record) - recordHeaderSize),
				CreatedAt: createdAt,
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list shards in BoltDB: %w", err)
	}
	return shards, nil
}

func (s *BoltStore) Check(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(shardBucket).ForEach(func(_, _ []byte) error { return nil })
	}); err != nil {
		return fmt.Errorf("check BoltDB storage: %w", err)
	}
	return nil
}

func (s *BoltStore) Stats() StorageStats {
	shards, err := s.List(context.Background(), "")
	if err != nil {
		return StorageStats{}
	}
	stats := StorageStats{TotalShards: int64(len(shards))}
	for _, shard := range shards {
		stats.TotalBytes += shard.Size
	}
	if info, err := os.Stat(s.db.Path()); err == nil {
		stats.UsedBytes = info.Size()
	}
	if available, _, err := filesystemCapacity(filepath.Dir(s.db.Path())); err == nil {
		stats.AvailableBytes = available
	}
	return stats
}

func (s *BoltStore) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close BoltDB storage: %w", err)
	}
	return nil
}

var _ Store = (*BoltStore)(nil)

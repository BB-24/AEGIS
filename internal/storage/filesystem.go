package storage

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type FilesystemStore struct {
	root string
}

func NewFilesystemStore(root string) (*FilesystemStore, error) {
	if root == "" {
		return nil, errors.New("filesystem storage path is required")
	}
	absolutePath, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve filesystem storage path: %w", err)
	}
	if err := os.MkdirAll(absolutePath, 0o750); err != nil {
		return nil, fmt.Errorf("create filesystem storage directory: %w", err)
	}
	return &FilesystemStore{root: absolutePath}, nil
}

func (s *FilesystemStore) shardPath(shardID string) string {
	filename := base64.RawURLEncoding.EncodeToString([]byte(shardID)) + ".shard"
	return filepath.Join(s.root, filename)
}

func (s *FilesystemStore) Put(ctx context.Context, shardID string, data []byte) (resultErr error) {
	if err := validateShardID(shardID); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	file, err := os.CreateTemp(s.root, ".shard-*")
	if err != nil {
		return fmt.Errorf("create temporary shard file: %w", err)
	}
	tempPath := file.Name()
	defer func() {
		if err := os.Remove(tempPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, fmt.Errorf("remove temporary shard file: %w", err))
		}
	}()

	if _, err := file.Write(encodeRecord(data)); err != nil {
		writeErr := fmt.Errorf("write shard file: %w", err)
		if closeErr := file.Close(); closeErr != nil {
			return errors.Join(writeErr, fmt.Errorf("close shard file: %w", closeErr))
		}
		return writeErr
	}
	if err := file.Sync(); err != nil {
		syncErr := fmt.Errorf("sync shard file: %w", err)
		if closeErr := file.Close(); closeErr != nil {
			return errors.Join(syncErr, fmt.Errorf("close shard file: %w", closeErr))
		}
		return syncErr
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close shard file: %w", err)
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := os.Rename(tempPath, s.shardPath(shardID)); err != nil {
		return fmt.Errorf("commit shard file: %w", err)
	}
	return nil
}

func (s *FilesystemStore) Check(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	info, err := os.Stat(s.root)
	if err != nil {
		return fmt.Errorf("check filesystem storage directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("filesystem storage path is not a directory")
	}
	return nil
}

func (s *FilesystemStore) Get(ctx context.Context, shardID string) ([]byte, error) {
	if err := validateShardID(shardID); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	record, err := os.ReadFile(s.shardPath(shardID))
	if err != nil {
		return nil, fmt.Errorf("read shard file: %w", err)
	}
	data, _, err := decodeRecord(record)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (s *FilesystemStore) Delete(ctx context.Context, shardID string) error {
	if err := validateShardID(shardID); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := os.Remove(s.shardPath(shardID)); err != nil {
		return fmt.Errorf("delete shard file: %w", err)
	}
	return nil
}

func (s *FilesystemStore) List(ctx context.Context, prefix string) ([]ShardInfo, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, fmt.Errorf("list shard files: %w", err)
	}
	shards := make([]ShardInfo, 0, len(entries))
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".shard") {
			continue
		}
		encodedID := strings.TrimSuffix(entry.Name(), ".shard")
		decodedID, err := base64.RawURLEncoding.DecodeString(encodedID)
		if err != nil {
			continue
		}
		shardID := string(decodedID)
		if !strings.HasPrefix(shardID, prefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, fmt.Errorf("read shard file information: %w", err)
		}
		file, err := os.Open(filepath.Join(s.root, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read shard file information: %w", err)
		}
		header := make([]byte, recordHeaderSize)
		_, readErr := io.ReadFull(file, header)
		closeErr := file.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read shard metadata: %w", readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close shard file: %w", closeErr)
		}
		createdAt, err := decodeRecordHeader(header)
		if err != nil {
			return nil, fmt.Errorf("read shard metadata: %w", err)
		}
		shards = append(shards, ShardInfo{
			ID:        shardID,
			Size:      info.Size() - recordHeaderSize,
			CreatedAt: createdAt,
		})
	}
	return shards, nil
}

func (s *FilesystemStore) Stats() StorageStats {
	shards, err := s.List(context.Background(), "")
	if err != nil {
		return StorageStats{}
	}
	var stats StorageStats
	stats.TotalShards = int64(len(shards))
	for _, shard := range shards {
		stats.TotalBytes += shard.Size
	}
	stats.AvailableBytes, stats.UsedBytes, _ = filesystemCapacity(s.root)
	return stats
}

var _ Store = (*FilesystemStore)(nil)

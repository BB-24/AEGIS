package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"time"
)

var (
	ErrNotFound      = fs.ErrNotExist
	ErrInvalidID     = errors.New("shard ID is empty or invalid")
	errInvalidRecord = errors.New("stored shard record is invalid or corrupt")
)

const recordHeaderSize = 16

var recordMagic = [4]byte{'A', 'E', 'G', 'S'}
var checksumTable = crc32.MakeTable(crc32.Castagnoli)

type ShardInfo struct {
	ID        string
	Size      int64
	CreatedAt time.Time
}

type StorageStats struct {
	TotalShards    int64
	TotalBytes     int64
	AvailableBytes int64
	UsedBytes      int64
}

type Store interface {
	Put(ctx context.Context, shardID string, data []byte) error
	Get(ctx context.Context, shardID string) ([]byte, error)
	Delete(ctx context.Context, shardID string) error
	List(ctx context.Context, prefix string) ([]ShardInfo, error)
	Stats() StorageStats
}

type storeHealthChecker interface {
	Check(ctx context.Context) error
}

func validateShardID(shardID string) error {
	if shardID == "" || len(shardID) > 1024 {
		return ErrInvalidID
	}
	for _, character := range shardID {
		if character == 0 {
			return ErrInvalidID
		}
	}
	return nil
}

func encodeRecord(data []byte) []byte {
	record := make([]byte, recordHeaderSize+len(data))
	copy(record[:4], recordMagic[:])
	binary.BigEndian.PutUint32(record[4:8], crc32.Checksum(data, checksumTable))
	binary.BigEndian.PutUint64(record[8:16], uint64(time.Now().UnixNano()))
	copy(record[recordHeaderSize:], data)
	return record
}

func decodeRecord(record []byte) ([]byte, time.Time, error) {
	createdAt, err := decodeRecordHeader(record)
	if err != nil {
		return nil, time.Time{}, errInvalidRecord
	}
	data := record[recordHeaderSize:]
	if crc32.Checksum(data, checksumTable) != binary.BigEndian.Uint32(record[4:8]) {
		return nil, time.Time{}, errInvalidRecord
	}
	return data, createdAt, nil
}

func decodeRecordHeader(header []byte) (time.Time, error) {
	if len(header) < recordHeaderSize || string(header[:4]) != string(recordMagic[:]) {
		return time.Time{}, errInvalidRecord
	}
	return time.Unix(0, int64(binary.BigEndian.Uint64(header[8:16]))), nil
}

func checkContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("storage operation canceled: %w", err)
	}
	return nil
}

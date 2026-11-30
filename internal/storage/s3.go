package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

type S3Config struct {
	Endpoint string
	Bucket   string
	Region   string
}

type S3Store struct {
	client *s3.Client
	bucket string
}

func NewS3Store(ctx context.Context, cfg S3Config) (*S3Store, error) {
	if cfg.Bucket == "" || cfg.Region == "" {
		return nil, errors.New("S3 bucket and region are required")
	}
	awsConfig, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	client := s3.NewFromConfig(awsConfig, func(options *s3.Options) {
		if cfg.Endpoint != "" {
			options.BaseEndpoint = aws.String(cfg.Endpoint)
			options.UsePathStyle = true
		}
	})
	return &S3Store{client: client, bucket: cfg.Bucket}, nil
}

func (s *S3Store) objectKey(shardID string) string {
	return "shards/" + shardID
}

func (s *S3Store) Put(ctx context.Context, shardID string, data []byte) error {
	if err := validateShardID(shardID); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.objectKey(shardID)),
		Body:   bytes.NewReader(encodeRecord(data)),
	})
	if err != nil {
		return fmt.Errorf("put shard object: %w", err)
	}
	return nil
}

func (s *S3Store) Get(ctx context.Context, shardID string) ([]byte, error) {
	if err := validateShardID(shardID); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	object, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.objectKey(shardID)),
	})
	if err != nil {
		return nil, mapS3Error("get shard object", err)
	}
	record, readErr := io.ReadAll(object.Body)
	closeErr := object.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read shard object: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close shard object: %w", closeErr)
	}
	data, _, err := decodeRecord(record)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (s *S3Store) Delete(ctx context.Context, shardID string) error {
	if err := validateShardID(shardID); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if _, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.objectKey(shardID)),
	}); err != nil {
		return mapS3Error("find shard object before delete", err)
	}
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.objectKey(shardID)),
	})
	if err != nil {
		return mapS3Error("delete shard object", err)
	}
	return nil
}

func (s *S3Store) List(ctx context.Context, prefix string) ([]ShardInfo, error) {
	paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucket),
		Prefix: aws.String("shards/" + prefix),
	})
	shards := make([]ShardInfo, 0)
	for paginator.HasMorePages() {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list shard objects: %w", err)
		}
		for _, object := range page.Contents {
			if object.Key == nil {
				continue
			}
			shardID := strings.TrimPrefix(*object.Key, "shards/")
			if !strings.HasPrefix(shardID, prefix) {
				continue
			}
			createdAt := time.Time{}
			if object.LastModified != nil {
				createdAt = *object.LastModified
			}
			size := int64(0)
			if object.Size != nil {
				size = *object.Size - recordHeaderSize
			}
			shards = append(shards, ShardInfo{ID: shardID, Size: size, CreatedAt: createdAt})
		}
	}
	return shards, nil
}

func (s *S3Store) Check(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if _, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)}); err != nil {
		return fmt.Errorf("check S3 bucket: %w", err)
	}
	return nil
}

func mapS3Error(operation string, err error) error {
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		switch apiError.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return fmt.Errorf("%w: %s: %v", ErrNotFound, operation, err)
		}
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func (s *S3Store) Stats() StorageStats {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shards, err := s.List(ctx, "")
	if err != nil {
		return StorageStats{}
	}
	stats := StorageStats{TotalShards: int64(len(shards))}
	for _, shard := range shards {
		stats.TotalBytes += shard.Size
	}
	return stats
}

var _ Store = (*S3Store)(nil)

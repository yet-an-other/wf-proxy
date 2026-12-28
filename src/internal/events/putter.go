package events

import (
	"bytes"
	"context"
	"log/slog"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// ObjectPutter uploads a gzipped NDJSON batch under key.
type ObjectPutter interface {
	PutObject(ctx context.Context, key string, body []byte) error
}

// S3Config configures the AWS SDK v2 S3 adapter.
type S3Config struct {
	Bucket          string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	Endpoint        string
}

// S3Putter writes gzipped NDJSON objects to S3 via PutObject.
type S3Putter struct {
	client *s3.Client
	bucket string
}

// NewS3Putter constructs an S3Putter using static credentials and an optional endpoint override.
func NewS3Putter(cfg S3Config) *S3Putter {
	opts := []func(*s3.Options){
		func(o *s3.Options) {
			o.Region = cfg.Region
			o.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")
			if cfg.Endpoint != "" {
				o.BaseEndpoint = aws.String(cfg.Endpoint)
				o.UsePathStyle = true
			}
		},
	}
	return &S3Putter{
		client: s3.New(s3.Options{}, opts...),
		bucket: cfg.Bucket,
	}
}

// PutObject uploads body as gzipped NDJSON.
func (p *S3Putter) PutObject(ctx context.Context, key string, body []byte) error {
	_, err := p.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:          aws.String(p.bucket),
		Key:             aws.String(key),
		Body:            bytes.NewReader(body),
		ContentType:     aws.String("application/x-ndjson"),
		ContentEncoding: aws.String("gzip"),
	})
	return err
}

// NoopPutter logs batches at DEBUG when S3_BUCKET=none outside production.
type NoopPutter struct {
	logger *slog.Logger
}

// NewNoopPutter returns a no-op ObjectPutter that logs batch uploads at DEBUG.
func NewNoopPutter(logger *slog.Logger) *NoopPutter {
	if logger == nil {
		logger = slog.Default()
	}
	return &NoopPutter{logger: logger}
}

// PutObject discards the batch after logging at DEBUG.
func (p *NoopPutter) PutObject(_ context.Context, key string, body []byte) error {
	p.logger.Debug("noop s3 put", "key", key, "bytes", len(body))
	return nil
}

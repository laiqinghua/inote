package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// PutObjectInput is the input for S3API.PutObject.
type PutObjectInput struct {
	Key         string
	Body        []byte
	ContentType string
	Metadata    map[string]string
	SSE         string
}

// GetObjectOutput is the result of S3API.GetObject.
type GetObjectOutput struct {
	Body     []byte
	Metadata map[string]string
	Size     int64
}

// ListedObject is one object in a ListObjectsV2 page.
type ListedObject struct {
	Key  string
	Size int64
}

// ListPage is one page of S3API.ListObjectsV2 results.
type ListPage struct {
	Objects               []ListedObject
	NextContinuationToken string
}

// S3API isolates the object-storage operations used by backups and restores.
type S3API interface {
	PutObject(ctx context.Context, in PutObjectInput) error
	GetObject(ctx context.Context, key string) (GetObjectOutput, error)
	ListObjectsV2(ctx context.Context, prefix, continuationToken string) (ListPage, error)
	DeleteObject(ctx context.Context, key string) error
}

// S3ClientOptions configures the AWS SDK S3 client.
type S3ClientOptions struct {
	Bucket          string
	Region          string
	Endpoint        string
	PathStyle       bool
	AccessKeyID     string
	SecretAccessKey string
}

// NewS3Client builds an S3API backed by AWS SDK for Go v2.
func NewS3Client(ctx context.Context, opts S3ClientOptions) (S3API, error) {
	if opts.Bucket == "" {
		return nil, errors.New("s3 bucket is not configured")
	}
	region := opts.Region
	if region == "" {
		region = "us-east-1"
	}
	loadOpts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(region),
	}
	if opts.AccessKeyID != "" || opts.SecretAccessKey != "" {
		if opts.AccessKeyID == "" || opts.SecretAccessKey == "" {
			return nil, errors.New("both INOTE_S3_ACCESS_KEY_ID and INOTE_S3_SECRET_ACCESS_KEY must be set")
		}
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(opts.AccessKeyID, opts.SecretAccessKey, ""),
		))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if opts.Endpoint != "" {
			o.BaseEndpoint = aws.String(opts.Endpoint)
		}
		o.UsePathStyle = opts.PathStyle
	})
	return &s3Client{client: client, bucket: opts.Bucket}, nil
}

type s3Client struct {
	client *s3.Client
	bucket string
}

func (c *s3Client) PutObject(ctx context.Context, in PutObjectInput) error {
	input := &s3.PutObjectInput{
		Bucket:        aws.String(c.bucket),
		Key:           aws.String(in.Key),
		Body:          bytes.NewReader(in.Body),
		ContentLength: aws.Int64(int64(len(in.Body))),
		ContentType:   aws.String(in.ContentType),
		Metadata:      in.Metadata,
	}
	if in.SSE != "" {
		input.ServerSideEncryption = types.ServerSideEncryption(in.SSE)
	}
	_, err := c.client.PutObject(ctx, input)
	if err != nil {
		return fmt.Errorf("put object: %w", err)
	}
	return nil
}

func (c *s3Client) GetObject(ctx context.Context, key string) (GetObjectOutput, error) {
	out, err := c.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return GetObjectOutput{}, fmt.Errorf("get object: %w", err)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return GetObjectOutput{}, fmt.Errorf("read object body: %w", err)
	}
	size := int64(len(body))
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	metadata := make(map[string]string, len(out.Metadata))
	for k, v := range out.Metadata {
		metadata[k] = v
	}
	return GetObjectOutput{Body: body, Metadata: metadata, Size: size}, nil
}

func (c *s3Client) ListObjectsV2(ctx context.Context, prefix, continuationToken string) (ListPage, error) {
	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(c.bucket),
		Prefix: aws.String(prefix),
	}
	if continuationToken != "" {
		input.ContinuationToken = aws.String(continuationToken)
	}
	out, err := c.client.ListObjectsV2(ctx, input)
	if err != nil {
		return ListPage{}, fmt.Errorf("list objects: %w", err)
	}
	page := ListPage{Objects: make([]ListedObject, 0, len(out.Contents))}
	for _, obj := range out.Contents {
		page.Objects = append(page.Objects, ListedObject{
			Key:  aws.ToString(obj.Key),
			Size: aws.ToInt64(obj.Size),
		})
	}
	if out.IsTruncated != nil && *out.IsTruncated {
		page.NextContinuationToken = aws.ToString(out.NextContinuationToken)
	}
	return page, nil
}

func (c *s3Client) DeleteObject(ctx context.Context, key string) error {
	_, err := c.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("delete object: %w", err)
	}
	return nil
}

// failingS3 returns the same error for every operation. It lets the server
// start when the S3 client could not be initialized and record failures on
// backup runs instead.
type failingS3 struct {
	err error
}

// NewFailingS3 returns an S3API whose operations all fail with err.
func NewFailingS3(err error) S3API {
	if err == nil {
		err = errors.New("s3 client is not configured")
	}
	return &failingS3{err: err}
}

func (f *failingS3) PutObject(context.Context, PutObjectInput) error { return f.err }
func (f *failingS3) GetObject(context.Context, string) (GetObjectOutput, error) {
	return GetObjectOutput{}, f.err
}
func (f *failingS3) ListObjectsV2(context.Context, string, string) (ListPage, error) {
	return ListPage{}, f.err
}
func (f *failingS3) DeleteObject(context.Context, string) error { return f.err }

// Package objectstore is the Control Plane's S3-compatible object store client
// (docs/spec/defaults.md "对象存储布局", the CAS model). Nodes never touch it
// directly: they receive presigned URLs through the Presign RPC.
package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// PresignTTL is the presigned URL lifetime (defaults.md, 1 hour, constant).
const PresignTTL = time.Hour

// ErrNotFound means the object is not in the store.
var ErrNotFound = errors.New("object not found")

// Config is the deployment's object store configuration. Endpoint is what the
// Control Plane reaches; PublicEndpoint is what Nodes reach, because presigned
// URLs are signed for the Node-facing address.
type Config struct {
	Endpoint       string
	PublicEndpoint string
	Bucket         string
	Region         string
	AccessKey      string
	SecretKey      string
}

// Store holds two clients over the same credentials: one for Control Plane
// operations on the internal endpoint, one for signing Node-reachable URLs.
type Store struct {
	bucket  string
	ops     *s3.Client
	presign *s3.PresignClient
}

// New builds a Store. A zero Config is not a valid deployment configuration;
// callers that treat object storage as optional check for an empty endpoint
// before calling.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("object store endpoint and bucket are required")
	}
	if cfg.PublicEndpoint == "" {
		cfg.PublicEndpoint = cfg.Endpoint
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			cfg.AccessKey, cfg.SecretKey, "")),
	)
	if err != nil {
		return nil, fmt.Errorf("load object store configuration: %w", err)
	}
	client := func(endpoint string) *s3.Client {
		return s3.NewFromConfig(awsCfg, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		})
	}
	return &Store{
		bucket:  cfg.Bucket,
		ops:     client(cfg.Endpoint),
		presign: s3.NewPresignClient(client(cfg.PublicEndpoint)),
	}, nil
}

// CASKey is the owner-scoped content address.
func CASKey(ownerID, sha256hex string) string {
	return "cas/" + ownerID + "/sha256/" + sha256hex
}

// ManifestKey is where a ResourceVersion manifest is stored.
func ManifestKey(ownerID, address string) string {
	return "manifests/" + ownerID + "/" + address
}

// PresignPutURL signs an upload with the declared checksum, so the store
// rejects bytes that do not match it.
func (s *Store) PresignPutURL(ctx context.Context, ownerID, sha256hex string) (string, error) {
	raw, err := hex.DecodeString(sha256hex)
	if err != nil || len(raw) != 32 {
		return "", fmt.Errorf("sha256 must be 64 hex characters")
	}
	req, err := s.presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket:         aws.String(s.bucket),
		Key:            aws.String(CASKey(ownerID, sha256hex)),
		ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(raw)),
	}, s3.WithPresignExpires(PresignTTL))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// PresignGetURL signs a download of a CAS object.
func (s *Store) PresignGetURL(ctx context.Context, ownerID, sha256hex string) (string, error) {
	return s.presignGet(ctx, CASKey(ownerID, sha256hex))
}

// PresignGetURLAs signs a download of a CAS object that the store serves as
// an attachment named filename, so a browser does not save it under the digest.
func (s *Store) PresignGetURLAs(ctx context.Context, ownerID, sha256hex, filename string) (string, error) {
	req, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket:                     aws.String(s.bucket),
		Key:                        aws.String(CASKey(ownerID, sha256hex)),
		ResponseContentDisposition: aws.String(mime.FormatMediaType("attachment", map[string]string{"filename": filename})),
	}, s3.WithPresignExpires(PresignTTL))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// PresignManifestGetURL signs a download of a version manifest.
func (s *Store) PresignManifestGetURL(ctx context.Context, ownerID, address string) (string, error) {
	return s.presignGet(ctx, ManifestKey(ownerID, address))
}

// DeleteManifest removes a version's manifest. A missing object is success:
// the sweep is retryable and only needs the end state.
func (s *Store) DeleteManifest(ctx context.Context, ownerID, address string) error {
	return s.delete(ctx, ManifestKey(ownerID, address))
}

// DeleteCASObject removes one owner-scoped object. The GC deletes the object
// before its row, so a crash in between retries cleanly.
func (s *Store) DeleteCASObject(ctx context.Context, ownerID, sha256hex string) error {
	return s.delete(ctx, CASKey(ownerID, sha256hex))
}

func (s *Store) delete(ctx context.Context, key string) error {
	_, err := s.ops.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil && isNotFound(err) {
		return nil
	}
	return err
}

// PutManifest stores a version's canonical manifest bytes. The Control Plane
// writes these when a version is published; clients read them through the API.
func (s *Store) PutManifest(ctx context.Context, ownerID, address string, data []byte) error {
	_, err := s.ops.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(ManifestKey(ownerID, address)),
		Body:        bytes.NewReader(data),
		ContentType: aws.String("application/json"),
	})
	return err
}

// GetManifest reads a version's stored canonical manifest bytes.
func (s *Store) GetManifest(ctx context.Context, ownerID, address string) ([]byte, error) {
	return s.get(ctx, ManifestKey(ownerID, address))
}

// GenerationKey is where a Generation manifest is stored (schema.md).
func GenerationKey(ownerID, id string) string {
	return "generations/" + ownerID + "/" + id
}

// PresignGenerationGetURL signs a download of a Generation manifest.
func (s *Store) PresignGenerationGetURL(ctx context.Context, ownerID, id string) (string, error) {
	return s.presignGet(ctx, GenerationKey(ownerID, id))
}

// PresignGenerationPutURL signs the Agent's upload of a Generation manifest.
// It declares no checksum: the Control Plane parses and validates the bytes
// before it commits them.
func (s *Store) PresignGenerationPutURL(ctx context.Context, ownerID, id string) (string, error) {
	req, err := s.presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(GenerationKey(ownerID, id)),
	}, s3.WithPresignExpires(PresignTTL))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// GetGeneration reads a Generation manifest, or ErrNotFound.
func (s *Store) GetGeneration(ctx context.Context, ownerID, id string) ([]byte, error) {
	return s.get(ctx, GenerationKey(ownerID, id))
}

// PutGeneration stores a Generation manifest the Control Plane committed
// itself (a Volume upload). Agents upload theirs through a presigned URL.
func (s *Store) PutGeneration(ctx context.Context, ownerID, id string, data []byte) error {
	_, err := s.ops.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(GenerationKey(ownerID, id)),
		Body:        bytes.NewReader(data),
		ContentType: aws.String("application/json"),
	})
	return err
}

// GetObject reads a CAS object over the internal endpoint and rejects bytes
// whose SHA-256 is not sha256hex. It is for the Control Plane's own reads
// (Volume files): presigned URLs name the public endpoint, which the Control
// Plane need not reach. Objects are at most one 4 MiB block in Volumes.
func (s *Store) GetObject(ctx context.Context, ownerID, sha256hex string) ([]byte, error) {
	data, err := s.get(ctx, CASKey(ownerID, sha256hex))
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != sha256hex {
		return nil, fmt.Errorf("object %s has sha256 %x", sha256hex, sum)
	}
	return data, nil
}

// DeleteGeneration removes a Generation manifest; a missing one is success.
func (s *Store) DeleteGeneration(ctx context.Context, ownerID, id string) error {
	return s.delete(ctx, GenerationKey(ownerID, id))
}

func (s *Store) get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.ops.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

func (s *Store) presignGet(ctx context.Context, key string) (string, error) {
	req, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	}, s3.WithPresignExpires(PresignTTL))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// HeadSHA256 reads an object's checksum in checksum mode. It returns the
// lowercase hex digest, or ErrNotFound.
func (s *Store) HeadSHA256(ctx context.Context, ownerID, sha256hex string) (string, error) {
	out, err := s.ops.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket:       aws.String(s.bucket),
		Key:          aws.String(CASKey(ownerID, sha256hex)),
		ChecksumMode: types.ChecksumModeEnabled,
	})
	if err != nil {
		if isNotFound(err) {
			return "", ErrNotFound
		}
		return "", err
	}
	if out.ChecksumSHA256 == nil {
		return "", fmt.Errorf("object has no SHA-256 checksum")
	}
	raw, err := base64.StdEncoding.DecodeString(*out.ChecksumSHA256)
	if err != nil {
		return "", fmt.Errorf("decode object checksum: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func isNotFound(err error) bool {
	var notFound *types.NotFound
	var apiErr smithy.APIError
	return errors.As(err, &notFound) ||
		(errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey"))
}

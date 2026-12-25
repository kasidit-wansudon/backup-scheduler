package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Store holds finished backups. Put must be all or nothing: a key that List
// returns is a complete file.
type Store interface {
	Put(ctx context.Context, key, file, sum string) error
	Get(ctx context.Context, key string) (body io.ReadCloser, sum string, err error)
	List(ctx context.Context, each func(key string, size int64)) error
	Delete(ctx context.Context, key string) error
}

func OpenStore(ctx context.Context, c *Config) (Store, error) {
	if c.Local != nil {
		// Creating it here would fill the system disk whenever a NAS is not mounted.
		if info, err := os.Stat(c.Local.Dir); err != nil {
			return nil, fmt.Errorf("local: %w (create the directory or mount it)", err)
		} else if !info.IsDir() {
			return nil, fmt.Errorf("local: %s is not a directory", c.Local.Dir)
		}
		return dirStore(c.Local.Dir), nil
	}
	opts := []func(*awsconfig.LoadOptions) error{}
	if c.S3.Region != "" {
		opts = append(opts, awsconfig.WithRegion(c.S3.Region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = c.S3.PathStyle
		if c.S3.Endpoint != "" {
			o.BaseEndpoint = &c.S3.Endpoint
			// Not every S3-compatible service knows the newer checksum headers.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
	})
	return &s3Store{client: client, cfg: *c.S3}, nil
}

type s3Store struct {
	client *s3.Client
	cfg    S3Config
}

func (s *s3Store) full(key string) *string { return aws.String(s.cfg.Prefix + key) }

func (s *s3Store) Put(ctx context.Context, key, file, sum string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	in := &transfermanager.UploadObjectInput{
		Bucket: &s.cfg.Bucket, Key: s.full(key), Body: f,
		ContentType: aws.String("application/gzip"),
		Metadata:    map[string]string{"sha256": sum},
	}
	switch {
	case s.cfg.KMSKey != "":
		in.ServerSideEncryption, in.SSEKMSKeyID = tmtypes.ServerSideEncryptionAwsKms, &s.cfg.KMSKey
	case s.cfg.Encrypt:
		in.ServerSideEncryption = tmtypes.ServerSideEncryptionAes256
	}
	up := transfermanager.New(s.client, func(o *transfermanager.Options) {
		o.RequestChecksumCalculation = s.client.Options().RequestChecksumCalculation
		o.FailTimeout = 30 * time.Second // still remove the uploaded parts when we are being stopped
	})
	_, err = up.UploadObject(ctx, in)
	return err
}

func (s *s3Store) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.cfg.Bucket, Key: s.full(key)})
	if err != nil {
		return nil, "", err
	}
	return out.Body, out.Metadata["sha256"], nil
}

func (s *s3Store) List(ctx context.Context, each func(string, int64)) error {
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.cfg.Bucket, Prefix: &s.cfg.Prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			each(strings.TrimPrefix(aws.ToString(o.Key), s.cfg.Prefix), aws.ToInt64(o.Size))
		}
	}
	return nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.cfg.Bucket, Key: s.full(key)})
	return err
}

func (s *s3Store) URL(ctx context.Context, key string, valid time.Duration) (string, error) {
	req, err := s3.NewPresignClient(s.client).PresignGetObject(ctx,
		&s3.GetObjectInput{Bucket: &s.cfg.Bucket, Key: s.full(key)}, s3.WithPresignExpires(valid))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// dirStore keeps backups in a directory, for example a mounted NAS. Next to each
// file is a .sha256 that `sha256sum -c` understands.
type dirStore string

func (d dirStore) path(key string) string { return filepath.Join(string(d), filepath.FromSlash(key)) }

func (d dirStore) Put(ctx context.Context, key, file, sum string) error {
	dst := d.path(key)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(file)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, contextReader{ctx, in})
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	line := fmt.Sprintf("%s  %s\n", sum, filepath.Base(dst))
	if err := os.WriteFile(dst+".sha256", []byte(line), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

func (d dirStore) Get(_ context.Context, key string) (io.ReadCloser, string, error) {
	f, err := os.Open(d.path(key))
	if err != nil {
		return nil, "", err
	}
	line, err := os.ReadFile(d.path(key) + ".sha256")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.Close()
		return nil, "", err
	}
	sum, _, _ := strings.Cut(string(line), " ")
	return f, sum, nil
}

func (d dirStore) List(_ context.Context, each func(string, int64)) error {
	return filepath.WalkDir(string(d), func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(string(d), p)
		each(filepath.ToSlash(rel), info.Size())
		return err
	})
}

func (d dirStore) Delete(_ context.Context, key string) error {
	if err := os.Remove(d.path(key)); err != nil {
		return err
	}
	if err := os.Remove(d.path(key) + ".sha256"); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// fetch downloads a backup and compares it with the checksum taken before the
// upload. Nothing is restored from a file that did not pass here.
func fetch(ctx context.Context, s Store, key, file string) error {
	body, want, err := s.Get(ctx, key)
	if err != nil {
		return err
	}
	defer body.Close()
	if want == "" {
		return fmt.Errorf("%s has no checksum, it was not stored by this program", key)
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, hash), contextReader{ctx, body})
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("download %s: %w", key, err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		return fmt.Errorf("%s is damaged: its checksum is not the one from the day it was made", key)
	}
	return nil
}

// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"gopkg.in/yaml.v3"
)

// S3API is the subset of *s3.Client that S3Store depends on. Kept
// narrow so tests can supply a stub without pulling in the full SDK
// surface.
type S3API interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// S3Store implements Store against an S3 bucket + prefix. Layout
// mirrors LocalStore:
//
//	s3://<bucket>/<prefix>/<run-id>/run.yaml
//	s3://<bucket>/<prefix>/<run-id>/cells/<cell-id>/meta.yaml
//	s3://<bucket>/<prefix>/<run-id>/cells/<cell-id>/output.png
//
// Reads use GetObject; listings use ListObjectsV2 with the
// DelimiterForward("/") semantic to enumerate run-id or cell-id
// pseudo-directories.
//
// Context is taken from a stored ctx field set at construction. This
// matches Store's non-context-taking interface. If we later decide
// to thread context through Store, this field becomes the fallback.
type S3Store struct {
	s3     S3API
	bucket string
	prefix string // leading/trailing slashes stripped
	ctx    context.Context
}

// NewS3Store constructs an S3Store rooted at the given s3:// URI
// (e.g., s3://my-evals-bucket/runs). Context is used for all later
// operations until SetContext overrides it.
func NewS3Store(ctx context.Context, s3Client S3API, s3URI string) (*S3Store, error) {
	bucket, prefix, err := parseS3URI(s3URI)
	if err != nil {
		return nil, err
	}
	return &S3Store{
		s3:     s3Client,
		bucket: bucket,
		prefix: strings.Trim(prefix, "/"),
		ctx:    ctx,
	}, nil
}

// SetContext replaces the context used by subsequent operations.
// Callers who can't thread context through the Store interface use
// this to scope reads/writes to a particular invocation.
func (s *S3Store) SetContext(ctx context.Context) { s.ctx = ctx }

// Root returns the s3:// URI this store is rooted at.
func (s *S3Store) Root() string {
	return "s3://" + s.bucket + "/" + s.prefix
}

// RunDir returns the s3:// URI for a specific run.
func (s *S3Store) RunDir(runID string) string {
	return "s3://" + s.bucket + "/" + s.key(runID)
}

// S3URIForCellOutput returns the s3:// URI for a specific cell's
// output.png. Used by the Tracker to log output.s3_uri on cell runs.
// Implements the S3URIProvider capability the Tracker type-asserts.
func (s *S3Store) S3URIForCellOutput(runID, cellID string) string {
	return "s3://" + s.bucket + "/" + s.key(runID, "cells", cellID, "output.png")
}

// S3URIForRun returns the s3:// URI of a run's directory.
func (s *S3Store) S3URIForRun(runID string) string {
	return s.RunDir(runID)
}

func (s *S3Store) CreateRun(run *Run) error { return s.writeRunYAML(run) }
func (s *S3Store) UpdateRun(run *Run) error { return s.writeRunYAML(run) }

func (s *S3Store) writeRunYAML(run *Run) error {
	data, err := yaml.Marshal(run)
	if err != nil {
		return fmt.Errorf("marshal run.yaml: %w", err)
	}
	return s.put(s.key(run.ID, "run.yaml"), data, "application/x-yaml")
}

func (s *S3Store) ReadRun(runID string) (*Run, error) {
	data, err := s.get(s.key(runID, "run.yaml"))
	if err != nil {
		return nil, err
	}
	var run Run
	if err := yaml.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("unmarshal run.yaml: %w", err)
	}
	return &run, nil
}

func (s *S3Store) WriteCell(runID string, cell *Cell, output []byte) error {
	meta, err := yaml.Marshal(cell)
	if err != nil {
		return fmt.Errorf("marshal cell meta: %w", err)
	}
	if err := s.put(s.key(runID, "cells", cell.ID, "meta.yaml"), meta, "application/x-yaml"); err != nil {
		return err
	}
	if len(output) > 0 {
		if err := s.put(s.key(runID, "cells", cell.ID, "output.png"), output, "image/png"); err != nil {
			return fmt.Errorf("write cell output: %w", err)
		}
	}
	return nil
}

func (s *S3Store) ReadCell(runID, cellID string) (*Cell, error) {
	data, err := s.get(s.key(runID, "cells", cellID, "meta.yaml"))
	if err != nil {
		return nil, err
	}
	var cell Cell
	if err := yaml.Unmarshal(data, &cell); err != nil {
		return nil, fmt.Errorf("unmarshal cell meta: %w", err)
	}
	return &cell, nil
}

func (s *S3Store) ReadCellOutput(runID, cellID string) ([]byte, error) {
	return s.get(s.key(runID, "cells", cellID, "output.png"))
}

func (s *S3Store) ListCells(runID string) ([]*Cell, error) {
	ids, err := s.listDelimited(s.key(runID, "cells") + "/")
	if err != nil {
		return nil, err
	}
	cells := make([]*Cell, 0, len(ids))
	for _, id := range ids {
		c, err := s.ReadCell(runID, id)
		if err != nil {
			// Tolerate broken / partial cells, matching LocalStore.
			continue
		}
		cells = append(cells, c)
	}
	return cells, nil
}

func (s *S3Store) ListRuns() ([]string, error) {
	return s.listDelimited(s.prefix + "/")
}

// put is the common PutObject path: adds the Content-Length + Type
// and scopes the key to the store's bucket.
func (s *S3Store) put(key string, body []byte, contentType string) error {
	_, err := s.s3.PutObject(s.ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(body),
		ContentType:   aws.String(contentType),
		ContentLength: aws.Int64(int64(len(body))),
	})
	if err != nil {
		return fmt.Errorf("s3 put %s/%s: %w", s.bucket, key, err)
	}
	return nil
}

// get reads an object into memory. Fine for cell-sized artifacts (a
// few MB); not meant for large files.
func (s *S3Store) get(key string) ([]byte, error) {
	out, err := s.s3.GetObject(s.ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var nsk *s3types.NoSuchKey
		if errors.As(err, &nsk) {
			return nil, fmt.Errorf("s3 get %s/%s: %w", s.bucket, key, errNotExist)
		}
		return nil, fmt.Errorf("s3 get %s/%s: %w", s.bucket, key, err)
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

// listDelimited enumerates pseudo-directories (CommonPrefixes) one
// level below the given prefix. Used for ListCells / ListRuns.
func (s *S3Store) listDelimited(fullPrefix string) ([]string, error) {
	// Normalize: ensure a trailing slash; S3 CommonPrefixes only
	// splits when Delimiter is set.
	fullPrefix = strings.TrimSuffix(fullPrefix, "/") + "/"

	var ids []string
	var token *string
	for {
		out, err := s.s3.ListObjectsV2(s.ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(s.bucket),
			Prefix:            aws.String(fullPrefix),
			Delimiter:         aws.String("/"),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("s3 list %s/%s: %w", s.bucket, fullPrefix, err)
		}
		for _, cp := range out.CommonPrefixes {
			if cp.Prefix == nil {
				continue
			}
			// "<fullPrefix><id>/" → "<id>"
			rest := strings.TrimPrefix(*cp.Prefix, fullPrefix)
			rest = strings.TrimSuffix(rest, "/")
			if rest != "" {
				ids = append(ids, rest)
			}
		}
		if out.IsTruncated == nil || !*out.IsTruncated {
			break
		}
		token = out.NextContinuationToken
	}
	sort.Strings(ids)
	return ids, nil
}

// key joins the store prefix with the given path segments using S3
// "/" separators. Safe with empty prefix.
func (s *S3Store) key(parts ...string) string {
	segs := append([]string{s.prefix}, parts...)
	// Drop empty segments so "" prefix doesn't leave a leading "/".
	cleaned := segs[:0]
	for _, p := range segs {
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	return path.Join(cleaned...)
}

// parseS3URI is duplicated from internal/mlflow/client.go. Small
// helper; not worth an internal/awsutil package yet.
func parseS3URI(uri string) (bucket, key string, err error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", fmt.Errorf("parse s3 uri %q: %w", uri, err)
	}
	if u.Scheme != "s3" {
		return "", "", fmt.Errorf("not an s3:// uri: %q", uri)
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("s3 uri %q has no bucket", uri)
	}
	return u.Host, strings.TrimPrefix(u.Path, "/"), nil
}

// errNotExist is returned by S3Store.get when the requested key is
// absent. Callers can errors.Is against it to classify misses.
var errNotExist = errors.New("not found")

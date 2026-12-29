/*
Copyright AppsCode Inc. and Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package secretfs

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- used for blob attributes, not security
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

var (
	errKeyNotFound = errors.New("secretfs: key not found")
	errUnsupported = errors.New("secretfs: operation not supported")
)

// secretBucket is a driver.Bucket where every key is an entry in .data of the Secret.
type secretBucket struct {
	fs SecretFS
}

var _ driver.Bucket = &secretBucket{}

func (b *secretBucket) data(ctx context.Context) (map[string][]byte, *core.Secret, error) {
	var secret core.Secret
	if err := b.fs.kc.Get(ctx, b.fs.key, &secret); err != nil {
		return nil, nil, err
	}
	return secret.Data, &secret, nil
}

func (b *secretBucket) lookup(ctx context.Context, key string) ([]byte, *core.Secret, error) {
	data, secret, err := b.data(ctx)
	if err != nil {
		return nil, nil, err
	}
	v, found := data[encodeKey(key)]
	if !found {
		return nil, nil, fmt.Errorf("%w: %q in secret %s", errKeyNotFound, key, b.fs.key)
	}
	return v, secret, nil
}

func (b *secretBucket) ErrorCode(err error) gcerrors.ErrorCode {
	switch {
	case errors.Is(err, errKeyNotFound), apierrors.IsNotFound(err):
		return gcerrors.NotFound
	case errors.Is(err, errUnsupported):
		return gcerrors.Unimplemented
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return gcerrors.InvalidArgument
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return gcerrors.PermissionDenied
	default:
		return gcerrors.Unknown
	}
}

func (b *secretBucket) As(any) bool { return false }

func (b *secretBucket) ErrorAs(error, any) bool { return false }

func (b *secretBucket) Attributes(ctx context.Context, key string) (*driver.Attributes, error) {
	v, secret, err := b.lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	sum := md5.Sum(v) // #nosec G401
	return &driver.Attributes{
		ContentType: "application/octet-stream",
		CreateTime:  secret.CreationTimestamp.Time,
		ModTime:     secret.CreationTimestamp.Time,
		Size:        int64(len(v)),
		MD5:         sum[:],
		ETag:        fmt.Sprintf("%q", fmt.Sprintf("%x", sum)),
		AsFunc:      func(any) bool { return false },
	}, nil
}

func (b *secretBucket) ListPaged(ctx context.Context, opts *driver.ListOptions) (*driver.ListPage, error) {
	data, secret, err := b.data(ctx)
	if err != nil {
		return nil, err
	}

	// Secret data keys are flat; recover the "/" separated names before filtering.
	names := make(map[string][]byte, len(data))
	keys := make([]string, 0, len(data))
	for k, v := range data {
		name := decodeKey(k)
		if strings.HasPrefix(name, opts.Prefix) {
			names[name] = v
			keys = append(keys, name)
		}
	}
	sort.Strings(keys)
	data = names

	var page driver.ListPage
	seenDirs := map[string]struct{}{}
	for _, k := range keys {
		obj := &driver.ListObject{
			Key:     k,
			ModTime: secret.CreationTimestamp.Time,
			Size:    int64(len(data[k])),
			AsFunc:  func(any) bool { return false },
		}
		if opts.Delimiter != "" {
			if idx := strings.Index(k[len(opts.Prefix):], opts.Delimiter); idx >= 0 {
				dir := k[:len(opts.Prefix)+idx+len(opts.Delimiter)]
				if _, seen := seenDirs[dir]; seen {
					continue
				}
				seenDirs[dir] = struct{}{}
				obj = &driver.ListObject{Key: dir, IsDir: true, AsFunc: func(any) bool { return false }}
			}
		}
		if obj.MD5 == nil && !obj.IsDir {
			sum := md5.Sum(data[k]) // #nosec G401
			obj.MD5 = sum[:]
		}
		page.Objects = append(page.Objects, obj)
	}
	return &page, nil
}

func (b *secretBucket) NewRangeReader(ctx context.Context, key string, offset, length int64, _ *driver.ReaderOptions) (driver.Reader, error) {
	v, secret, err := b.lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	size := int64(len(v))
	if offset < 0 || offset > size {
		return nil, fmt.Errorf("secretfs: invalid offset %d for key %q of size %d", offset, key, size)
	}
	end := size
	if length >= 0 && offset+length < size {
		end = offset + length
	}
	return &secretReader{
		Reader: bytes.NewReader(v[offset:end]),
		attrs: driver.ReaderAttributes{
			ContentType: "application/octet-stream",
			ModTime:     secret.CreationTimestamp.Time,
			Size:        size,
		},
	}, nil
}

func (b *secretBucket) NewTypedWriter(ctx context.Context, key, _ string, _ *driver.WriterOptions) (driver.Writer, error) {
	return &secretWriter{ctx: ctx, fs: b.fs, key: key}, nil
}

func (b *secretBucket) Copy(ctx context.Context, dstKey, srcKey string, _ *driver.CopyOptions) error {
	v, _, err := b.lookup(ctx, srcKey)
	if err != nil {
		return err
	}
	return b.fs.WriteFile(ctx, dstKey, v)
}

func (b *secretBucket) Delete(ctx context.Context, key string, _ *driver.DeleteOptions) error {
	if _, _, err := b.lookup(ctx, key); err != nil {
		return err
	}
	return b.fs.DeleteFile(ctx, key)
}

func (b *secretBucket) SignedURL(context.Context, string, *driver.SignedURLOptions) (string, error) {
	return "", errUnsupported
}

func (b *secretBucket) Close() error { return nil }

type secretReader struct {
	*bytes.Reader
	attrs driver.ReaderAttributes
}

func (r *secretReader) Close() error { return nil }

func (r *secretReader) Attributes() *driver.ReaderAttributes { return &r.attrs }

func (r *secretReader) As(any) bool { return false }

// secretWriter buffers writes and stores them in the Secret on Close.
type secretWriter struct {
	ctx context.Context
	fs  SecretFS
	key string
	buf bytes.Buffer
}

var _ io.WriteCloser = &secretWriter{}

func (w *secretWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (w *secretWriter) Close() error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	return w.fs.WriteFile(w.ctx, w.key, w.buf.Bytes())
}

// Secret data keys can only contain alphanumerics, '-', '_' and '.', so "/" in
// a file path (or bucket prefix) is stored as keySeparator. Names that already
// contain keySeparator are therefore ambiguous and should be avoided.
const keySeparator = ".."

func encodeKey(name string) string { return strings.ReplaceAll(name, "/", keySeparator) }

func decodeKey(key string) string { return strings.ReplaceAll(key, keySeparator, "/") }

// ensureSecret creates the backing Secret, if it does not exist.
func (s SecretFS) ensureSecret(ctx context.Context) error {
	var secret core.Secret
	err := s.kc.Get(ctx, s.key, &secret)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	secret.Name = s.key.Name
	secret.Namespace = s.key.Namespace
	if err := s.kc.Create(ctx, &secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func newBucket(s SecretFS, dir string) *blob.Bucket {
	bucket := blob.NewBucket(&secretBucket{fs: s})
	if prefix := strings.Trim(dir, "/"); prefix != "" {
		return blob.PrefixedBucket(bucket, prefix+"/")
	}
	return bucket
}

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
	"context"
	"fmt"
	"regexp"
	"testing"

	"gocloud.dev/blob"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var validSecretKey = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

// memClient is a single-Secret client that enforces the API server's data key rules.
type memClient struct {
	client.Client
	secret *core.Secret
}

func (m *memClient) Scheme() *runtime.Scheme { return clientgoscheme.Scheme }

func (m *memClient) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if m.secret == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "test")
	}
	m.secret.DeepCopyInto(obj.(*core.Secret))
	return nil
}

func (m *memClient) store(obj client.Object) error {
	secret := obj.(*core.Secret)
	for k := range secret.Data {
		if !validSecretKey.MatchString(k) {
			return fmt.Errorf("invalid secret data key %q", k)
		}
	}
	m.secret = secret.DeepCopy()
	return nil
}

func (m *memClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return m.store(obj)
}

func (m *memClient) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
	return m.store(obj)
}

func TestOpenBucket(t *testing.T) {
	ctx := context.Background()
	mc := &memClient{}
	fs := New(mc, types.NamespacedName{Namespace: "ns", Name: "test"}).(*SecretFS)

	prefixed, err := fs.OpenBucket(ctx, "dir")
	if err != nil {
		t.Fatal(err)
	}
	if mc.secret == nil {
		t.Fatal("OpenBucket did not create the secret")
	}
	root, err := fs.OpenBucket(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	if err := prefixed.WriteAll(ctx, "x.txt", []byte("hi"), nil); err != nil {
		t.Fatalf("write through prefixed bucket: %v", err)
	}
	if err := root.WriteAll(ctx, "y.txt", []byte("yo"), nil); err != nil {
		t.Fatalf("write through root bucket: %v", err)
	}

	// flat SecretFS methods and the bucket must agree on keys
	if got, err := fs.ReadFile(ctx, "dir/x.txt"); err != nil || string(got) != "hi" {
		t.Fatalf("ReadFile(dir/x.txt) = %q, %v", got, err)
	}
	if got, err := root.ReadAll(ctx, "dir/x.txt"); err != nil || string(got) != "hi" {
		t.Fatalf("root.ReadAll(dir/x.txt) = %q, %v", got, err)
	}
	if ok, _ := fs.Exists(ctx, "dir/x.txt"); !ok {
		t.Fatal("Exists(dir/x.txt) = false")
	}

	list := func(b *blob.Bucket, opts *blob.ListOptions) map[string]bool {
		got := map[string]bool{}
		it := b.List(opts)
		for {
			o, err := it.Next(ctx)
			if err != nil {
				break
			}
			got[o.Key] = o.IsDir
		}
		return got
	}
	if got := list(prefixed, nil); len(got) != 1 || got["x.txt"] {
		t.Fatalf("prefixed list = %v", got)
	}
	got := list(root, &blob.ListOptions{Delimiter: "/"})
	if len(got) != 2 || !got["dir/"] || got["y.txt"] {
		t.Fatalf("root list = %v", got)
	}

	if err := prefixed.Delete(ctx, "x.txt"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := fs.Exists(ctx, "dir/x.txt"); ok {
		t.Fatal("dir/x.txt still exists after delete")
	}
	if err := prefixed.Delete(ctx, "x.txt"); err == nil {
		t.Fatal("deleting a missing key should fail")
	}
}

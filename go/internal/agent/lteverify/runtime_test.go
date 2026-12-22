package lteverify

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type memoryStore map[digest.Digest][]byte

type blob struct{ *bytes.Reader }

func (blob) Close() error { return nil }

func (s memoryStore) ReaderAt(_ context.Context, d ocispec.Descriptor) (content.ReaderAt, error) {
	b, ok := s[d.Digest]
	if !ok {
		return nil, fmt.Errorf("unknown blob %s", d.Digest)
	}
	return blob{bytes.NewReader(b)}, nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRuntimeLTEOffline(t *testing.T) {
	f := newFixture(t)
	signed := withProof(t, f, withAppDefinition(t, baseImage(t, "application"), lteDef), good())
	img := held(t, signed)
	store := memoryStore{digest.Digest(img.Digest): img.Manifest, digest.FromBytes(img.Config): img.Config}
	host := "api.dev.wendy.sh:443"
	enrolled := func() string { return host }
	dir := t.TempDir()
	ctx := t.Context()
	r := NewRuntime(dir, enrolled, store)
	if err := r.VerifyLTEApp(ctx, AppID, "", img.Digest); err == nil {
		t.Fatal("image trusted before installation")
	}
	roots := f.rootJSON
	requests := 0
	r.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != devRoot || req.Method != http.MethodGet {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(roots))}, nil
	})
	if err := r.PrepareLTEApp(ctx, img.Digest); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("expected one provisioning request, got %d", requests)
	}
	roots = newFixture(t).rootJSON
	if err := r.PrepareLTEApp(ctx, img.Digest); err == nil {
		t.Fatal("accepted a different signing authority")
	}

	// The agent restarts on site. Reopen using only disk and the content store.
	r = NewRuntime(dir, enrolled, store)
	r.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("network used on offline launch")
		return nil, nil
	})
	check := func(want bool) {
		t.Helper()
		err := r.VerifyLTEApp(ctx, AppID, "", img.Digest)
		if (err == nil) != want {
			t.Fatalf("host %q want verified=%t, err=%v", host, want, err)
		}
	}
	check(true)
	for _, host = range []string{"api.wendy.dev:443", "api.dev.wendy.sh:8443", "", "unconfigured.invalid:443"} {
		check(false)
	}
	host = "api.dev.wendy.sh:443"
	store[digest.FromBytes(img.Config)] = []byte("different config")
	check(false)
}

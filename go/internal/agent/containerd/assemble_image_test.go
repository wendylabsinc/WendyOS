package containerd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	containerdclient "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/zap"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// healthcheckImageConfig is an image config as a build sends it, with the
// healthcheck Examples/StagefileGettingStarted declares and Docker's two other
// extension fields. Its rootfs names a layer that no request carries, and
// NotAField is a key no config type has.
const healthcheckImageConfig = `{
	"architecture": "arm64",
	"os": "linux",
	"config": {
		"User": "1000:1000",
		"Env": ["PATH=/usr/local/bin:/usr/bin:/bin", "PYTHONUNBUFFERED=1"],
		"Cmd": ["python", "app.py"],
		"WorkingDir": "/app",
		"Healthcheck": {
			"Test": ["CMD", "python", "-c", "import urllib.request; urllib.request.urlopen('http://localhost:8000/health')"],
			"Interval": 30000000000,
			"Timeout": 3000000000,
			"StartPeriod": 5000000000,
			"Retries": 3,
			"NotAField": true
		},
		"OnBuild": ["RUN echo child"],
		"Shell": ["/bin/bash", "-c"],
		"NotAField": true
	},
	"rootfs": {"type": "layers", "diff_ids": ["sha256:1111111111111111111111111111111111111111111111111111111111111111"]}
}`

// recordedImage is an image store holding the record an assembly creates.
type recordedImage struct {
	images.Store
	image images.Image
}

func (s *recordedImage) Create(_ context.Context, image images.Image) (images.Image, error) {
	s.image = image
	return image, nil
}

// newImageAssemblyClient builds a Client whose AssembleImage runs without a
// daemon: it writes to an on-disk content store and records the image it
// creates.
func newImageAssemblyClient(t *testing.T) (*Client, content.Store, *recordedImage) {
	t.Helper()
	store, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	created := &recordedImage{}
	client, err := containerdclient.New("",
		containerdclient.WithDefaultNamespace("default"),
		containerdclient.WithServices(
			containerdclient.WithContentStore(store),
			containerdclient.WithImageStore(created),
			containerdclient.WithLeasesService(&recordingLeases{}),
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return &Client{client: client, logger: zap.NewNop(), namespace: "default"}, store, created
}

// compressedLayers returns headers for n layers, which AssembleImage never
// reads, and the diff IDs they claim. Every diff ID differs from its blob's
// digest, as a compressed layer's does.
func compressedLayers(n int) ([]*agentpb.RunContainerLayerHeader, []digest.Digest) {
	var (
		headers []*agentpb.RunContainerLayerHeader
		diffIDs []digest.Digest
	)
	for i := range n {
		diffID := digest.FromString(fmt.Sprint("layer ", i))
		headers = append(headers, &agentpb.RunContainerLayerHeader{
			Digest: digest.FromString(fmt.Sprint("compressed layer ", i)).String(),
			DiffId: diffID.String(),
			Size:   1,
			Gzip:   true,
		})
		diffIDs = append(diffIDs, diffID)
	}
	return headers, diffIDs
}

// assembledConfig returns the config blob of the assembled image at target.
func assembledConfig(t *testing.T, ctx context.Context, cs content.Store, target ocispec.Descriptor) []byte {
	t.Helper()
	data, err := content.ReadBlob(ctx, cs, target)
	if err != nil {
		t.Fatalf("reading the assembled manifest: %v", err)
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parsing the assembled manifest: %v", err)
	}
	config, err := content.ReadBlob(ctx, cs, manifest.Config)
	if err != nil {
		t.Fatalf("reading the assembled config: %v", err)
	}
	return config
}

// requireHealthcheckImageConfig fails unless the image at target, assembled
// from healthcheckImageConfig, kept its Docker extension fields and nothing
// untyped, and has diffIDs, not the supplied config's layer, as its rootfs.
func requireHealthcheckImageConfig(t *testing.T, ctx context.Context, cs content.Store, target ocispec.Descriptor, diffIDs []digest.Digest) {
	t.Helper()
	config := assembledConfig(t, ctx, cs, target)
	var got dockerspec.DockerOCIImage
	if err := json.Unmarshal(config, &got); err != nil {
		t.Fatalf("parsing the assembled config: %v", err)
	}
	want := dockerspec.DockerOCIImageConfigExt{
		Healthcheck: &dockerspec.HealthcheckConfig{
			Test:        []string{"CMD", "python", "-c", "import urllib.request; urllib.request.urlopen('http://localhost:8000/health')"},
			Interval:    30 * time.Second,
			Timeout:     3 * time.Second,
			StartPeriod: 5 * time.Second,
			Retries:     3,
		},
		OnBuild: []string{"RUN echo child"},
		Shell:   []string{"/bin/bash", "-c"},
	}
	if !reflect.DeepEqual(got.Config.DockerOCIImageConfigExt, want) {
		t.Errorf("the assembled config lost Docker fields of the supplied one:\n%s", config)
	}
	if bytes.Contains(config, []byte("NotAField")) {
		t.Errorf("the assembled config kept a key no type has:\n%s", config)
	}
	if got.RootFS.Type != "layers" || !slices.Equal(got.RootFS.DiffIDs, diffIDs) {
		t.Errorf("rootfs = %+v, want the request's layers %v", got.RootFS, diffIDs)
	}
}

// TestAssembleImageKeepsDockerConfigFields is WDY-4447: the supplied config
// was decoded into ocispec.Image, which has no field for Docker's Healthcheck,
// OnBuild or Shell, so a deployed image lost the healthcheck its build
// declared. The rootfs still comes from the request's layers.
func TestAssembleImageKeepsDockerConfigFields(t *testing.T) {
	c, cs, created := newImageAssemblyClient(t)
	headers, diffIDs := compressedLayers(2)

	if err := c.AssembleImage(context.Background(), "app:latest", headers, []byte(healthcheckImageConfig)); err != nil {
		t.Fatal(err)
	}

	requireHealthcheckImageConfig(t, defaultNS, cs, created.image.Target, diffIDs)
}

// TestAssembleImageRefusesAMalformedDockerConfigField: the Docker fields are
// decoded into their types like the rest of the config, not copied through.
func TestAssembleImageRefusesAMalformedDockerConfigField(t *testing.T) {
	c, _, created := newImageAssemblyClient(t)
	headers, _ := compressedLayers(1)

	err := c.AssembleImage(context.Background(), "app:latest", headers, []byte(`{"config":{"Healthcheck":{"Test":"python health.py"}}}`))

	if err == nil || !strings.Contains(err.Error(), "parsing supplied image config") {
		t.Fatalf("error = %v, want the config refused", err)
	}
	if created.image.Name != "" {
		t.Fatalf("created image %q from a config that does not parse", created.image.Name)
	}
}

// TestAssembleImageEncodesAConfigWithoutDockerFieldsAsBefore: such a config is
// still written exactly as ocispec.Image encodes it, so an image that has none
// of the Docker fields keeps the digest earlier agents assembled it under.
func TestAssembleImageEncodesAConfigWithoutDockerFieldsAsBefore(t *testing.T) {
	c, cs, created := newImageAssemblyClient(t)
	headers, diffIDs := compressedLayers(2)
	built := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	image := ocispec.Image{
		Created: &built,
		Author:  "wendy",
		Platform: ocispec.Platform{
			Architecture: "arm64",
			OS:           "linux",
			OSVersion:    "1",
			OSFeatures:   []string{"feature"},
			Variant:      "v8",
		},
		Config: ocispec.ImageConfig{
			User:         "1000:1000",
			ExposedPorts: map[string]struct{}{"8000/tcp": {}},
			Env:          []string{"PATH=/usr/local/bin:/usr/bin:/bin"},
			Entrypoint:   []string{"python"},
			Cmd:          []string{"app.py"},
			Volumes:      map[string]struct{}{"/data": {}},
			WorkingDir:   "/app",
			Labels:       map[string]string{"sh.wendy/test": "1"},
			StopSignal:   "SIGTERM",
			ArgsEscaped:  true,
		},
		History: []ocispec.History{{Created: &built, CreatedBy: "COPY app.py /app", Author: "wendy", Comment: "app", EmptyLayer: true}},
	}
	supplied, err := json.Marshal(image)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.AssembleImage(context.Background(), "app:latest", headers, supplied); err != nil {
		t.Fatal(err)
	}

	image.RootFS = ocispec.RootFS{Type: "layers", DiffIDs: diffIDs}
	want, err := json.Marshal(image)
	if err != nil {
		t.Fatal(err)
	}
	if got := assembledConfig(t, defaultNS, cs, created.image.Target); !bytes.Equal(got, want) {
		t.Fatalf("assembled config:\n%s\nwant ocispec.Image's encoding:\n%s", got, want)
	}
}

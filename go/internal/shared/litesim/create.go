// Package litesim creates and connects to local Wendy Lite simulator guests.
package litesim

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"github.com/wendylabsinc/wendy/go/simulator"
	"google.golang.org/protobuf/proto"
)

const maxLiteFirmwareBytes = 16 << 20

// PrepareFlash modifies only a private copy. Published firmware and local
// input images remain unchanged, including any physical device credentials.
func PrepareFlash(name string, data []byte) ([]byte, error) {
	if len(data) < litefirmware.TableOffset+litefirmware.EntrySize || len(data) > maxLiteFirmwareBytes {
		return nil, fmt.Errorf("expected a merged ESP32-C6 flash image of at most 16 MiB")
	}
	if data[0] != 0xe9 || binary.LittleEndian.Uint16(data[12:14]) != 13 {
		return nil, fmt.Errorf("wendy-lite simulation requires merged ESP32-C6 firmware, including its bootloader at offset 0")
	}
	img := litefirmware.NewImage(data)
	part, err := img.FindPartition("wendy_conf")
	if err != nil {
		return nil, err
	}
	if part.Size < 8 || uint64(part.Offset)+uint64(part.Size) > maxLiteFirmwareBytes || part.Offset < litefirmware.TableOffset+litefirmware.TableMaxLen {
		return nil, fmt.Errorf("invalid Wendy Lite configuration partition")
	}
	conf := &litepb.WendyConf{DeviceName: proto.String(name), Wifi: &litepb.WendyConfWifi{
		Networks: []*litepb.WendyConfWifiNetwork{{Ssid: vm.LiteSSID, Password: vm.LitePassword}},
	}}
	payload, err := litefirmware.ConfigPayload(conf)
	if err != nil {
		return nil, err
	}
	if err := img.SetPartition("wendy_conf", payload); err != nil {
		return nil, err
	}
	return img.Bytes(), nil
}

// Create creates a stopped Wendy Lite simulator. Without
// opts.Image, it builds Wendy Lite from source for the simulator profile, using
// the latest release, the latest nightly with opts.Nightly, or opts.Version.
func Create(ctx context.Context, store *vm.Store, opts simulator.CreateOptions) (*simulator.Info, error) {
	return CreateWithBuilder(ctx, store, opts, buildFirmware)
}

// Builder builds a merged flash image and reports its resolved version.
// The profile is always populated, including when a caller uses the default.
type Builder func(context.Context, simulator.CreateOptions) ([]byte, string, error)

// CreateWithBuilder also accepts a host that can offer toolchain installation
// and render build progress. Local firmware images never invoke the builder.
func CreateWithBuilder(ctx context.Context, store *vm.Store, opts simulator.CreateOptions, build Builder) (*simulator.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Image != "" && opts.Version != "" {
		return nil, fmt.Errorf("image and version cannot be combined")
	}
	if opts.Image != "" && opts.Nightly {
		return nil, fmt.Errorf("image and nightly cannot be combined")
	}
	if opts.Nightly && opts.Version != "" {
		return nil, fmt.Errorf("nightly and version cannot be combined")
	}
	// Before the build, which takes minutes.
	if err := store.CheckCreatable(opts.Name); err != nil {
		return nil, err
	}
	profile := opts.Profile
	if profile == "" {
		profile = vm.ProfileWendyLite
	}
	if !vm.IsLiteProfile(profile) {
		return nil, fmt.Errorf("invalid Lite simulator profile %q", profile)
	}
	opts.Profile = profile
	var data []byte
	version, source := "", "local"
	if opts.Image == "" {
		if build == nil {
			return nil, fmt.Errorf("missing Wendy Lite firmware builder")
		}
		var err error
		data, version, err = build(ctx, opts)
		if err != nil {
			return nil, err
		}
		source = "build"
	} else {
		var err error
		if data, err = readLiteFirmwareFile(ctx, opts.Image); err != nil {
			return nil, err
		}
	}
	data, err := PrepareFlash(opts.Name, data)
	if err != nil {
		return nil, err
	}
	if profile == vm.ProfileWendyLiteNative {
		img := litefirmware.NewImage(data)
		for _, part := range []string{"ota_0", "ota_1", "otadata"} {
			if _, err := img.FindPartition(part); err != nil {
				return nil, fmt.Errorf("native ESP-IDF simulation requires native firmware with OTA slots: %w", err)
			}
		}
	}
	size := int64(len(data))
	if err := store.CreateFromContext(ctx, opts.Name, bytes.NewReader(data), size, size, vm.Meta{
		Profile: profile, ImageVersion: version, ImageSource: source,
	}); err != nil {
		return nil, err
	}
	return simulator.Inspect(store, opts.Name)
}

// readLiteFirmwareFile reads a local merged firmware image, up to one byte
// more than PrepareFlash accepts.
func readLiteFirmwareFile(ctx context.Context, path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, fmt.Errorf("firmware must be a regular file")
	}
	return io.ReadAll(io.LimitReader(contextReader{ctx, f}, maxLiteFirmwareBytes+1))
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

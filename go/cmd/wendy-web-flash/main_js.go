//go:build js && wasm

// Browser entry point for the Wendy CLI's USB recovery installers.
// Chrome owns the selected USB handles. Go verifies and flashes the images.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall/js"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tegraflash/adbproto"
	"github.com/wendylabsinc/wendy/go/internal/cli/tegraflash/bringup"
	"github.com/wendylabsinc/wendy/go/internal/cli/tegraflash/flashengine"
	"github.com/wendylabsinc/wendy/go/internal/cli/tegraflash/flashpack"
	"github.com/wendylabsinc/wendy/go/internal/cli/tegraflash/rcm"
)

type result struct {
	value js.Value
	err   error
}

func usb(method string, args ...any) (js.Value, error) {
	ch := make(chan result, 1)
	ok := js.FuncOf(func(_ js.Value, v []js.Value) any { ch <- result{value: v[0]}; return nil })
	fail := js.FuncOf(func(_ js.Value, v []js.Value) any { ch <- result{err: errors.New(v[0].String())}; return nil })
	defer ok.Release()
	defer fail.Release()
	js.Global().Get("flashUSB").Invoke(append([]any{method}, args...)...).Call("then", ok, fail)
	r := <-ch
	return r.value, r.err
}

type pipe struct{ recovery bool }

func (p pipe) Read(buf []byte, timeout time.Duration) (int, error) {
	v, err := usb("read", len(buf), timeout.Milliseconds())
	if err != nil {
		return 0, err
	}
	return js.CopyBytesToGo(buf, v), nil
}
func (p pipe) Write(buf []byte) error {
	// Limit each copy across the JS heap. The transport frames RCM images
	// at the endpoint's packet boundary; ADB frames carry their own lengths.
	for len(buf) > 0 {
		n := min(len(buf), 1<<20)
		b := js.Global().Get("Uint8Array").New(n)
		js.CopyBytesToJS(b, buf[:n])
		if _, err := usb("write", b, p.recovery && n == len(buf)); err != nil {
			return err
		}
		buf = buf[n:]
	}
	return nil
}
func (p pipe) ReadWithTimeout(b []byte, t time.Duration) (int, error) { return p.Read(b, t) }
func (p pipe) ReadChipID() (string, error) {
	v, err := usb("chip")
	if err != nil {
		return "", err
	}
	return v.String(), nil
}
func (p pipe) String() string { return "Jetson AGX Thor (0955:7026)" }
func (p pipe) Close()         {} // The page releases the claimed handle after the stage.

var prepared *flashpack.Flashpack
var booted bool

func prepare(version, checksum string, size int64) error {
	prepared, booted = nil, false
	if version == "" || strings.ContainsAny(version, "/\\") {
		return errors.New("invalid release version")
	}
	if err := verifyArchive(flashpack.TarballCachePath("/", version), checksum, size); err != nil {
		return err
	}
	status("Unpacking and checking the flash images…")
	fp, err := flashpack.Resolve("/", version)
	if err != nil {
		return err
	}
	if fp.Manifest.Board != "jetson-agx-thor" || fp.IsT234() || fp.Manifest.WendyOSVersion != version {
		return errors.New("flashpack board or version mismatch")
	}
	prepared = fp
	return nil
}

func verifyArchive(path, checksum string, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, f, make([]byte, 1<<20))
	f.Close()
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != checksum {
		return errors.New("flashpack size or SHA-256 did not match the published release")
	}
	return nil
}

func stageOne(chip string) error {
	if prepared == nil || !rcm.ValidChipID(chip) || booted {
		return errors.New("select a Thor and verify its flashpack first")
	}
	err := bringup.Run(bringup.Options{Dir: prepared.Stage1Dir(), MemBCT: prepared.MemBCT(),
		ExpectedECID: chip, SendOrder: prepared.Manifest.Stage1SendOrder, Out: logWriter{},
		OpenDevice: func() (bringup.RecoveryDevice, error) { return pipe{recovery: true}, nil },
	})
	booted = err == nil
	return err
}

func stageTwo(enrollment string) error {
	if !booted || prepared == nil {
		return errors.New("the verified recovery boot must complete before writing")
	}
	booted = false // A failed write requires fresh selection and confirmation.
	conn := adbproto.NewConn(pipe{})
	if err := conn.Connect(); err != nil {
		return err
	}
	model, err := conn.Shell("cat /proc/device-tree/compatible")
	if err != nil || !strings.Contains(model, "nvidia,tegra264") {
		return errors.New("the selected flashing interface did not identify a Tegra264 board")
	}
	if enrollment != "" {
		if err := provisionFirstBoot(filepath.Join(prepared.FlashWorkspaceDir(), "flash-images"), enrollment); err != nil {
			return fmt.Errorf("preparing device enrollment: %w", err)
		}
	}
	return flashengine.Run(context.Background(), conn, flashengine.Options{
		FlashImagesDir: filepath.Join(prepared.FlashWorkspaceDir(), "flash-images"),
		NvddLocalPath:  filepath.Join(prepared.BundleDir(), "unified_flash/tools/flashtools/flash/nvdd"),
		Out:            logWriter{}, Progress: func(done, total int64) {
			if total > 0 {
				js.Global().Call("flashProgress", float64(done), float64(total))
			}
		},
	})
}

func status(s string) { js.Global().Call("flashStatus", strings.TrimSpace(s)) }

type logWriter struct{}

func (logWriter) Write(p []byte) (int, error) { status(string(p)); return len(p), nil }

func main() {
	js.Global().Set("wendyFlash", js.FuncOf(func(_ js.Value, args []js.Value) any {
		go func() {
			var err error
			switch args[0].String() {
			case "prepare":
				err = prepare(args[1].String(), args[2].String(), int64(args[3].Float()))
			case "prepare-edl":
				err = prepareEDL(args[1].String(), args[2].String(), int64(args[3].Float()))
			case "identify-edl":
				err = identifyEDL()
			case "write-edl":
				err = writeEDL(args[1].String())
			case "boot":
				err = stageOne(args[1].String())
			case "write":
				err = stageTwo(args[1].String())
			default:
				err = fmt.Errorf("unknown flash stage")
			}
			message := ""
			if err != nil {
				message = err.Error()
			}
			js.Global().Call("flashStageFinished", message)
		}()
		return nil
	}))
	select {}
}

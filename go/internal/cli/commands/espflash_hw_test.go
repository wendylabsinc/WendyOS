package commands

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
)

const espCmdSPIFlashMD5 = 0x13

// hwTestLastChunk is the size of the test image's partial, non-block-aligned
// last chunk.
const hwTestLastChunk = 0x5064

// TestESPFlashChunksOnHardware proves on a real board that a FLASH_BEGIN with
// no FLASH_DATA after it erases its chunk, and that the next FLASH_BEGIN (with
// or without data) still works. It overwrites the start of the board's flash,
// so the board does not boot afterwards. Run it on purpose only:
//
//	WENDY_ESP_FLASH_TEST_PORT=/dev/cu.usbmodem1101 go test ./internal/cli/commands -run TestESPFlashChunksOnHardware -v -count=1
//
// WENDY_ESP_FLASH_TEST_TARGET selects the chip (default esp32c6), and
// WENDY_ESP_FLASH_TEST_SAVE names a directory to save each pass's image in.
func TestESPFlashChunksOnHardware(t *testing.T) {
	port := os.Getenv("WENDY_ESP_FLASH_TEST_PORT")
	if port == "" {
		t.Skip("set WENDY_ESP_FLASH_TEST_PORT to a board's native USB port; the test overwrites its flash")
	}
	target := os.Getenv("WENDY_ESP_FLASH_TEST_TARGET")
	if target == "" {
		target = "esp32c6"
	}
	chip, err := chipModelForTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	transport := discovery.SerialTransportNativeUSB

	// D = random data (new seed each pass), E = all 0xFF (erase-only chunk).
	passes := []struct{ name, pattern string }{
		{"A", "DDDDDDD"}, // baseline: every chunk holds data
		{"B", "DEDEEDE"}, // erase after data, data after erase, erase after erase
		{"C", "EDEDDED"}, // every chunk flips state, through flashFirmwareBytes
	}
	images := make([][]byte, len(passes))
	for i, p := range passes {
		images[i] = hwTestImage(p.pattern, uint64(i+1))
		hwTestSave(t, p.name, images[i])
	}

	// Passes A and B run in one session, with MD5 checks only between passes.
	f, flashBytes, err := openFlasher(port, transport, chip)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("connected to %s, flash size %d KiB", chipModelName(f.chip), flashBytes/1024)
	if len(images[0]) > int(flashBytes) {
		f.port.Close()
		t.Fatalf("test image (%d bytes) does not fit in flash", len(images[0]))
	}
	for i := range 2 {
		start := time.Now()
		if err := f.writeFlashChunks(images[i], nil); err != nil {
			f.port.Close()
			t.Fatalf("pass %s: %v", passes[i].name, err)
		}
		t.Logf("pass %s (%s) written in %v", passes[i].name, passes[i].pattern, time.Since(start).Round(time.Millisecond))
		hwTestCheck(t, f, passes[i].name, passes[i].pattern, images[i])
		if t.Failed() {
			f.port.Close()
			t.FailNow()
		}
	}
	f.port.Close()

	// Pass C goes through the production entry point, which ends with a reset.
	start := time.Now()
	if err := flashFirmwareBytes(port, images[2], transport, chip, nil); err != nil {
		t.Fatalf("pass C: %v", err)
	}
	t.Logf("pass C (%s) written and board reset in %v", passes[2].pattern, time.Since(start).Round(time.Millisecond))
	f, _, err = openFlasher(port, transport, chip)
	if err != nil {
		t.Fatalf("reconnecting after pass C: %v", err)
	}
	defer f.port.Close()
	hwTestCheck(t, f, passes[2].name, passes[2].pattern, images[2])
}

// hwTestImage builds an image with one chunk per pattern letter: D is seeded
// random data, E is all 0xFF. The last chunk is hwTestLastChunk bytes.
func hwTestImage(pattern string, seed uint64) []byte {
	img := make([]byte, (len(pattern)-1)*espFlashChunkSize+hwTestLastChunk)
	rng := rand.New(rand.NewPCG(seed, 0))
	for i, kind := range pattern {
		chunk := img[i*espFlashChunkSize : min((i+1)*espFlashChunkSize, len(img))]
		if kind == 'E' {
			copy(chunk, bytes.Repeat([]byte{0xFF}, len(chunk)))
			continue
		}
		for j := 0; j < len(chunk); j += 8 {
			var word [8]byte
			binary.LittleEndian.PutUint64(word[:], rng.Uint64())
			copy(chunk[j:], word[:])
		}
	}
	return img
}

func hwTestSave(t *testing.T, pass string, img []byte) {
	dir := os.Getenv("WENDY_ESP_FLASH_TEST_SAVE")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pass"+pass+".bin"), img, 0o644); err != nil {
		t.Fatal(err)
	}
}

// hwTestCheck compares the board's MD5 of every chunk with the image and
// reports each chunk, so one bad chunk does not hide the others.
func hwTestCheck(t *testing.T, f *espFlasher, pass, pattern string, img []byte) {
	t.Helper()
	erasedDigest := md5.Sum(bytes.Repeat([]byte{0xFF}, espFlashChunkSize))
	for i, kind := range pattern {
		start := i * espFlashChunkSize
		chunk := img[start:min(start+espFlashChunkSize, len(img))]
		want := md5.Sum(chunk)
		got, err := f.flashMD5(uint32(start), uint32(len(chunk)))
		if err != nil {
			t.Errorf("pass %s chunk %d @0x%05x %c: %v", pass, i, start, kind, err)
			continue
		}
		state := "data"
		if kind == 'E' {
			state = "erased"
		}
		if !strings.EqualFold(got, hex.EncodeToString(want[:])) {
			if len(chunk) == espFlashChunkSize && strings.EqualFold(got, hex.EncodeToString(erasedDigest[:])) {
				state = "erased"
			}
			t.Errorf("pass %s chunk %d @0x%05x %c: board MD5 %s, want %s (board chunk looks %s)", pass, i, start, kind, got, hex.EncodeToString(want[:]), state)
			continue
		}
		t.Logf("pass %s chunk %d @0x%05x %c: ok (%s, %d bytes)", pass, i, start, kind, state, len(chunk))
	}
}

// flashMD5 asks the ROM for the MD5 of a flash region (SPI_FLASH_MD5). The ROM
// replies with 32 hex characters followed by the status bytes, while
// sendCommand reads the status from the start of the payload, so the reply is
// decoded here (the same layout esptool's flash_md5sum expects).
func (f *espFlasher) flashMD5(offset, size uint32) (string, error) {
	data := make([]byte, 16)
	binary.LittleEndian.PutUint32(data[0:4], offset)
	binary.LittleEndian.PutUint32(data[4:8], size)
	f.setReadTimeout(espCmdTimeout)
	if err := f.writeData(slipEncode(buildCommand(espCmdSPIFlashMD5, data, 0))); err != nil {
		return "", err
	}
	for range 10 {
		resp, err := f.slipDecode()
		if err != nil {
			return "", err
		}
		if len(resp) < 8 || resp[0] != 0x01 || resp[1] != espCmdSPIFlashMD5 {
			continue
		}
		payload := resp[8:]
		if len(payload) < 34 {
			if len(payload) >= 2 && payload[0] != 0 {
				return "", fmt.Errorf("MD5 rejected: %s", espLoaderErrorMessage(payload[1]))
			}
			return "", fmt.Errorf("MD5 reply too short (%d bytes)", len(payload))
		}
		if payload[32] != 0 {
			return "", fmt.Errorf("MD5 rejected: %s", espLoaderErrorMessage(payload[33]))
		}
		return string(payload[:32]), nil
	}
	return "", fmt.Errorf("no MD5 reply after 10 frames")
}

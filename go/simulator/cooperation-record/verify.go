package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"google.golang.org/protobuf/proto"
)

// verifyExport checks CRC32C through the production frame reader, then restores
// blob bytes by file offset. Large recordings do not require holding all images.
func verifyExport(dir string) (map[string]any, error) {
	counts := map[string]int{}
	ids := map[string]bool{}
	verified := 0
	for _, stream := range []string{"sensors", "truth"} {
		err := func() error {
			f, err := os.Open(filepath.Join(dir, stream+".wdr"))
			if err != nil {
				return err
			}
			defer f.Close()
			blobOffsets := map[string]int64{}
			for {
				offset, err := f.Seek(0, io.SeekCurrent)
				if err != nil {
					return err
				}
				stored, _, err := data.ReadRecording(f)
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
				next, err := f.Seek(0, io.SeekCurrent)
				if err != nil {
					return err
				}
				if stored.Stream != stream || stored.GetStreamDescriptor().GetSchema() != schema {
					return fmt.Errorf("stream identity/schema mismatch")
				}
				record := stored.GetRecord()
				expected, err := parseRecord(record.GetPayload())
				if err != nil {
					return err
				}
				if record.Id != expected.Id || !proto.Equal(record.Timing, expected.Timing) || record.ClientBoottimeNanos != nil || record.BootId != "" {
					return fmt.Errorf("clock or identity mismatch")
				}
				var r row
				json.Unmarshal(record.Payload, &r)
				if r.Truth != (stream == "truth") || ids[record.Id] {
					return fmt.Errorf("duplicate ID or wrong stream")
				}
				ids[record.Id] = true
				var p map[string]any
				json.Unmarshal(r.Payload, &p)
				if r.Kind == "blob" {
					blobOffsets[record.Id] = offset
				}
				if list, ok := p["blobs"].([]any); ok {
					for _, reference := range list {
						ref, ok := reference.(map[string]any)
						if !ok {
							return fmt.Errorf("invalid blob reference")
						}
						chunks, ok := ref["chunks"].([]any)
						if !ok {
							return fmt.Errorf("missing blob chunks")
						}
						digest := sha256.New()
						size := 0
						for _, id := range chunks {
							key, ok := id.(string)
							location, exists := blobOffsets[key]
							if !ok || !exists {
								return fmt.Errorf("missing or cross-stream blob %v", id)
							}
							if _, err := f.Seek(location, io.SeekStart); err != nil {
								return err
							}
							chunk, _, err := data.ReadRecording(f)
							if err != nil {
								return err
							}
							if !proto.Equal(chunk.Record.Timing, record.Timing) {
								return fmt.Errorf("blob acquisition clock mismatch")
							}
							var blobRow row
							json.Unmarshal(chunk.Record.Payload, &blobRow)
							var blob struct {
								Base64 string `json:"base64"`
							}
							json.Unmarshal(blobRow.Payload, &blob)
							content, err := base64.StdEncoding.DecodeString(blob.Base64)
							if err != nil {
								return err
							}
							digest.Write(content)
							size += len(content)
						}
						if hex.EncodeToString(digest.Sum(nil)) != ref["sha256"] || float64(size) != ref["size"] {
							return fmt.Errorf("blob checksum/size mismatch")
						}
						verified++
					}
				}
				if _, err := f.Seek(next, io.SeekStart); err != nil {
					return err
				}
				counts[stream]++
			}
			return nil
		}()
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"passed": true, "records": counts, "blobs_verified": verified, "crc32c": "verified by production ReadRecording", "clocks": "original simulation run/epoch; no client boottime"}, nil
}

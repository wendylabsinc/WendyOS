package data

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestSealExportsThermalSamplesAndDescriptorUnderCameraSource(t *testing.T) {
	const sourceID = "usbthermal:by-path:usb-1-2.3-thermal"
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetSourceProvider(func(context.Context) []Source { return []Source{{ID: sourceID, Kind: "camera", Healthy: true}} })
	if _, err := m.Start(StartOptions{Name: "thermal", Sources: []string{sourceID}}); err != nil {
		t.Fatal(err)
	}
	session, ok := m.ActiveSession(AdHocEpisodeKey)
	if !ok {
		t.Fatal("no session")
	}
	dir := filepath.Join(session.Directory, "cameras", safeName(sourceID))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	payloads := map[string][]byte{"thermal.raw": {0x20, 0x4e}, "thermal-index.jsonl": []byte("{\"source_sequence\":7,\"byte_length\":2}\n"), "thermal.json": []byte("{\"measurement_pre_roll_supported\":false}\n")}
	for name, payload := range payloads {
		if err := os.WriteFile(filepath.Join(dir, name), payload, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := m.Stop(AdHocEpisodeKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range payloads {
		file, ok := fileByPath(manifest.Files, "cameras/"+safeName(sourceID)+"/"+name)
		sum := sha256.Sum256(payload)
		if !ok || file.SourceID != sourceID || file.Size != int64(len(payload)) || file.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("unsealed thermal artifact %s: %+v", name, file)
		}
	}
}

package twincapture

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/foxglove/mcap/go/mcap"
)

func TestDownloadAndReadCaptureAfterRestart(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, "")
	r.Event("robot/one", "stop", map[string]string{"reason": "sidestep lost clearance"})
	r.enqueue(record{size: queueBytes + 1})
	r.Close()
	archive := New(dir, "")
	defer archive.Close()
	mux := http.NewServeMux()
	archive.Register(mux)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/v1/robot/captures"+path, nil))
		return w
	}
	var list []segment
	w := get("")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list) != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = get("/" + list[0].Name)
	if w.Code != 200 || int64(w.Body.Len()) != list[0].Bytes {
		t.Fatal("incomplete download", w.Code)
	}
	reader, err := mcap.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	info, err := reader.Info()
	if err != nil || info.Statistics.MessageCount != 1 || len(info.ChunkIndexes) == 0 {
		t.Fatal("invalid MCAP index", err)
	}
	meta, err := reader.GetMetadata(info.MetadataIndexes[0].Offset)
	if err != nil || meta.Metadata["dropped_records"] != "1" {
		t.Fatal(meta, err)
	}
	it, err := reader.Messages()
	if err != nil {
		t.Fatal(err)
	}
	_, channel, msg, err := it.NextInto(nil)
	if err != nil || channel.Topic != "/go2/robot%2Fone/stop" || string(msg.Data) != `{"reason":"sidestep lost clearance"}` {
		t.Fatal(channel, msg, err)
	}
	if _, _, _, err = it.NextInto(nil); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if got := get("/" + list[0].Name + ".partial"); got.Code != 404 {
		t.Fatal(got.Code)
	}
	if got := get("/%2e%2e%2fother"); got.Code != 404 {
		t.Fatal(got.Code)
	}
}

func TestRotationPrunesOnlyCompletedCaptures(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, "")
	other := filepath.Join(dir, "other.mcap")
	if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	// Bypass admission only to drive the real encoder over its rotation limit.
	data := bytes.Repeat([]byte("x"), (8<<20)-1)
	for i := 0; i < 3; i++ {
		r.queue <- record{serial: "a", topic: "state", at: 123, data: data}
	}
	r.Close()
	files, err := r.segments()
	if err != nil || len(files) != 2 {
		t.Fatal(files, err)
	}
	if err = r.prune(files[1].Bytes); err != nil {
		t.Fatal(err)
	}
	kept, err := r.segments()
	if err != nil || len(kept) != 1 || kept[0] != files[1] {
		t.Fatal(kept, err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
}

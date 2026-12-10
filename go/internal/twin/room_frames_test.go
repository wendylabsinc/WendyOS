package twin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRoomFramesPreserveLegacyAssetsAndSpatialHistory(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	first := room()
	first.Model = []byte("PK\x03\x04original mesh")
	first.VisualMap = json.RawMessage(`{"features":[1,2]}`)
	first, err = store.Put(first)
	if err != nil {
		t.Fatal(err)
	}
	id, original := first.Site.ID, first.Site.ModelRevision
	waypoint := RoomObject{X: 2, Z: 5, SeenUnix: 99}
	if err := store.SaveWaypoint(id+"/"+original, "dock", waypoint); err != nil {
		t.Fatal(err)
	}
	source := Contribution{Source: "robot:1", Sequence: 1, ModelRevision: original, Points: []Point{{1, 0, 0}}}
	if err := store.Contribute(id, source); err != nil {
		t.Fatal(err)
	}
	before, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	// Start from a full response as a generic HTTP client might do.
	replacement := before
	replacement.Site.ModelRevision = uuid.NewString()
	replacement.Model = []byte("PK\x03\x04second mesh")
	replacement.VisualMap = json.RawMessage(`{"features":[3,4]}`)
	handler := (&Server{Store: store}).Handler()
	call := func(method, rev string, body any, status int) Room {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, "/v1/rooms/"+id+"/frames/"+rev, bytes.NewReader(data))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, rev, w.Code, w.Body)
		}
		var room Room
		if status == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &room); err != nil {
				t.Fatal(err)
			}
		}
		return room
	}
	secondID := replacement.Site.ModelRevision
	call("PUT", uuid.NewString(), replacement, 400)
	second := call("PUT", secondID, replacement, 200)
	if second.Site.ID != id || second.Revision != before.Revision+1 || !slices.Equal(second.PreviousModelRevisions, []string{original}) ||
		len(second.Points) != 0 || len(second.Waypoints) != 0 || len(second.Sources) != 0 || !bytes.Equal(second.Model, replacement.Model) {
		t.Fatalf("new frame: %+v", second)
	}
	_, initialSHA, err := store.poseRoomIdentity(id)
	secondSHA := sha256.Sum256(replacement.Model)
	if err != nil || initialSHA != hex.EncodeToString(secondSHA[:]) {
		t.Fatalf("active frame used wrong mesh digest %q, %v", initialSHA, err)
	}
	if _, err := store.Frame(id + "/" + original); !errors.Is(err, errRoomFrameChanged) {
		t.Fatalf("old active frame status %v", err)
	}
	if err := store.Contribute(id, source); err == nil {
		t.Fatal("late old-frame points accepted")
	}
	if err := store.SaveWaypoint(id+"/"+original, "late", waypoint); err == nil {
		t.Fatal("old-frame waypoint accepted into replacement")
	}
	legacy := second
	legacy.PreviousModelRevisions = nil
	legacy.Site.Name = "New room name"
	renamed, err := store.Put(legacy)
	if err != nil || !slices.Equal(renamed.PreviousModelRevisions, []string{original}) {
		t.Fatalf("legacy rename lost history: %+v, %v", renamed, err)
	}
	retried := call("PUT", secondID, replacement, 200)
	if retried.Site.Name != legacy.Site.Name || retried.Revision != renamed.Revision {
		t.Fatal("retry reverted a newer room edit")
	}
	conflict := replacement
	conflict.Model = []byte("PK\x03\x04different")
	call("PUT", secondID, conflict, 409)
	conflict = replacement
	conflict.Site.ModelRevision = uuid.NewString()
	call("PUT", conflict.Site.ModelRevision, conflict, 409)
	call("GET", conflict.Site.ModelRevision, nil, 404)
	third := renamed
	third.Site.ModelRevision = uuid.NewString()
	third.Model, third.VisualMap = nil, nil
	call("PUT", third.Site.ModelRevision, third, 200)
	store, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	handler = (&Server{Store: store}).Handler()
	past := call("GET", strings.ToUpper(original), nil, 200)
	if past.Waypoints["dock"] != waypoint || !slices.Equal(past.Points, before.Points) ||
		len(past.PreviousModelRevisions) != 0 || !bytes.Equal(past.Model, first.Model) || !bytes.Equal(past.VisualMap, first.VisualMap) {
		t.Fatalf("original frame after restart %+v", past)
	}
	past = call("GET", secondID, nil, 200)
	if past.Site.Name != renamed.Site.Name || !bytes.Equal(past.Model, replacement.Model) ||
		!slices.Equal(past.PreviousModelRevisions, []string{original}) || !bytes.Equal(past.VisualMap, replacement.VisualMap) {
		t.Fatalf("second frame after restart %+v", past)
	}
	active := call("GET", third.Site.ModelRevision, nil, 200)
	if !slices.Equal(active.PreviousModelRevisions, []string{original, secondID}) || active.HasModel || active.Model != nil {
		t.Fatalf("current frame after restart %+v", active)
	}
	conflict = before
	conflict.Revision = active.Revision
	call("PUT", original, conflict, 409)
}

func TestRoomFrameConcurrentWritersAndFailedCapture(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initial, err := store.Put(room())
	if err != nil {
		t.Fatal(err)
	}
	next := initial
	next.Site.ModelRevision = uuid.NewString()
	next.Model = []byte("PK\x03\x04frame")
	base, err := store.frameBase(initial.Site.ID, next.Site.ModelRevision)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(base+".request", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutFrame(next); err == nil {
		t.Fatal("published incomplete rescan")
	}
	if _, err := store.ReadFrame(initial.Site.ID, next.Site.ModelRevision); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed rescan visible: %v", err)
	}
	if _, err := os.Stat(base + ".usdz"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed rescan kept staged mesh: %v", err)
	}
	if err := os.Remove(base + ".request"); err != nil {
		t.Fatal(err)
	}
	// A gateway lost power after staging a different capture, before publishing
	// the head or running its deferred cleanup. The next writer reclaims it.
	abandoned := uuid.NewString()
	if _, err := store.stageFrame(initial, abandoned); err != nil {
		t.Fatal(err)
	}
	unpublished, err := store.frameBase(initial.Site.ID, abandoned)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unpublished+".usdz", []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		room Room
		err  error
	}
	done := make(chan result, 2)
	other := next
	other.Site.ModelRevision = uuid.NewString()
	write := func(candidate Room) {
		r, e := store.PutFrame(candidate)
		done <- result{r, e}
	}
	go write(next)
	go write(other)
	a, b := <-done, <-done
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, ErrConflict) || !slices.Equal(a.room.PreviousModelRevisions, []string{initial.Site.ModelRevision}) {
		t.Fatalf("same revision writers: %+v, %+v", a, b)
	}
	if _, err := os.Stat(unpublished + ".usdz"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("abandoned capture still on disk: %v", err)
	}
}

func TestRoomFrameAllowsMappingDuringScanAndConflictsWithSiteEdits(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := store.Put(room())
	if err != nil {
		t.Fatal(err)
	}
	// Existing gateways only persisted the numeric room revision.
	legacy, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	path, err := store.path(initial.Site.ID, ".json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	replacement := initial
	replacement.Site.ModelRevision = uuid.NewString()
	c := Contribution{Source: "robot:live", ModelRevision: initial.Site.ModelRevision, Sequence: 1, Points: []Point{{1, 0, 0}}}
	if err := store.Contribute(initial.Site.ID, c); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	replaced, err := store.PutFrame(replacement)
	if err != nil || replaced.Revision != initial.Revision+2 {
		t.Fatalf("contribution during rescan: %d %v", replaced.Revision, err)
	}
	snapshot, err := store.ReadFrame(initial.Site.ID, initial.Site.ModelRevision)
	if err != nil || !slices.Equal(snapshot.Points, c.Points) || snapshot.Revision != initial.Revision+1 {
		t.Fatalf("lost contribution collected during scan: %+v %v", snapshot, err)
	}
	next := replaced
	next.Site.ModelRevision = uuid.NewString()
	change := replaced
	change.Site.Name = "Renamed during scan"
	change, err = store.Put(change)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutFrame(next); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaced concurrent rename: %v", err)
	}
	next.Revision = change.Revision
	change.Removed = true
	change, err = store.Put(change)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutFrame(next); !errors.Is(err, ErrConflict) {
		t.Fatalf("rescanned a removed room: %v", err)
	}
	change.Removed = false
	change, err = store.Put(change)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutFrame(next); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted scan from before removal/restoration: %v", err)
	}
	next.Revision = change.Revision + 1
	if _, err := store.PutFrame(next); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted future revision: %v", err)
	}
}

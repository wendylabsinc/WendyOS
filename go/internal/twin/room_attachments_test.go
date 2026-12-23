package twin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func attachmentRequest(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest(method, path, bytes.NewReader(raw)))
	return out
}

func TestRoomAttachmentsPersistenceAndPagination(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.Put(room())
	if err != nil {
		t.Fatal(err)
	}
	h := (&Server{Store: store}).Handler()
	path := "/v1/rooms/" + r.Site.ID + "/attachments"
	check := func(method, path string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := attachmentRequest(t, h, method, path, body)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w
	}
	page := func(query string) roomAttachmentPage {
		t.Helper()
		var p roomAttachmentPage
		w := check("GET", path+query, nil, 200)
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p.Items == nil {
			t.Fatalf("invalid page %s, error %v", w.Body, err)
		}
		return p
	}
	if len(page("").Items) != 0 {
		t.Fatal("New room already had attachments")
	}
	first := RoomAttachment{
		ID: uuid.NewString(), Type: "example.heat-map", Version: 2, Source: "thermal probe",
		ContentRef: "urn:example:samples:123", Frame: r.Site.ID + "/" + r.Site.ModelRevision, Units: "mm",
	}
	check("GET", path+"/"+first.ID, nil, 404)
	check("PUT", path+"/"+first.ID, first, 200)
	check("PUT", path+"/"+first.ID, first, 200)
	conflict := first
	conflict.ContentRef = "urn:example:different"
	check("PUT", path+"/"+first.ID, conflict, 409)
	second := RoomAttachment{ID: uuid.NewString(), Type: "some-new-format", Version: 1, Source: "robot A", ContentRef: "https://example.invalid/another-format"}
	check("PUT", path+"/"+second.ID, second, 200)
	p := page("?limit=1")
	if len(p.Items) != 1 || p.Items[0] != first || p.NextCursor == "" {
		t.Fatal(p)
	}
	third := second
	third.ID = uuid.NewString()
	check("PUT", path+"/"+third.ID, third, 200)
	p = page("?limit=2&after=" + p.NextCursor)
	if len(p.Items) != 2 || p.Items[0] != second || p.Items[1] != third || p.NextCursor != "" {
		t.Fatal(p)
	}

	// A legacy metadata write still succeeds using the room revision from
	// before attachment insertion. The descriptors survive that write and restart.
	r.Site.Name = "renamed"
	r, err = store.Put(r)
	if err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	h = (&Server{Store: store}).Handler()
	var got RoomAttachment
	if err := json.Unmarshal(check("GET", path+"/"+strings.ToUpper(first.ID), nil, 200).Body.Bytes(), &got); err != nil || got != first {
		t.Fatalf("stored first attachment: %+v, %v", got, err)
	}
	r.Removed = true
	r, err = store.Put(r)
	if err != nil {
		t.Fatal(err)
	}
	check("GET", path, nil, 404)
	check("PUT", path+"/"+first.ID, first, 404)
	r.Removed = false
	r, err = store.Put(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(page("").Items) != 3 {
		t.Fatal("Room restore lost attachments")
	}
	// Producers can deliver a result for a retained scan after a rescan.
	replacement := r
	replacement.Site.ModelRevision = uuid.NewString()
	replacement.Model = []byte("PK\x03\x04replacement")
	check("PUT", "/v1/rooms/"+r.Site.ID+"/frames/"+replacement.Site.ModelRevision, replacement, 200)
	late := first
	late.ID = uuid.NewString()
	check("PUT", path+"/"+late.ID, late, 200)
	check("PUT", path+"/"+first.ID, first, 200)
	p = page("")
	if len(p.Items) != 4 || p.Items[3] != late || p.Items[0] != first {
		t.Fatal("Rescan changed how historical attachments resolve", p)
	}
}

func TestRoomAttachmentsHTTPValidationAndConcurrentRetry(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.Put(room())
	if err != nil {
		t.Fatal(err)
	}
	h := (&Server{Store: store}).Handler()
	path := "/v1/rooms/" + r.Site.ID + "/attachments"
	a := RoomAttachment{ID: uuid.NewString(), Type: "some.stream", Version: 1, Source: "lidar", ContentRef: "urn:example:any"}
	for _, test := range []struct {
		edit func(*RoomAttachment)
		code int
	}{
		{func(a *RoomAttachment) { a.ID = uuid.NewString() }, 400},
		{func(a *RoomAttachment) { a.Type = "" }, 400},
		{func(a *RoomAttachment) { a.Version = 0 }, 400},
		{func(a *RoomAttachment) { a.Source = "" }, 400},
		{func(a *RoomAttachment) { a.ContentRef = "relative/file" }, 400},
		{func(a *RoomAttachment) { a.Units = "m" }, 400},
		{func(a *RoomAttachment) { a.Frame = r.Site.ID + "/" + r.Site.ModelRevision }, 400},
		{func(a *RoomAttachment) { a.Frame, a.Units = uuid.NewString()+"/"+r.Site.ModelRevision, "m" }, 400},
		{func(a *RoomAttachment) { a.Frame, a.Units = r.Site.ID+"/"+uuid.NewString(), "m" }, 409},
	} {
		edited := a
		test.edit(&edited)
		got := attachmentRequest(t, h, "PUT", path+"/"+a.ID, edited)
		if got.Code != test.code {
			t.Fatalf("%+v => %d (%s), want %d", edited, got.Code, got.Body, test.code)
		}
	}
	for _, query := range []string{"?limit=0", "?limit=257", "?after=-1"} {
		if got := attachmentRequest(t, h, "GET", path+query, nil); got.Code != 400 {
			t.Fatalf("invalid page %s: %d", query, got.Code)
		}
	}
	var writers sync.WaitGroup
	for range 8 {
		writers.Go(func() {
			if got := attachmentRequest(t, h, "PUT", path+"/"+a.ID, a); got.Code != 200 {
				t.Errorf("retry: %d %s", got.Code, got.Body)
			}
		})
	}
	writers.Wait()
	var page roomAttachmentPage
	out := attachmentRequest(t, h, "GET", path, nil)
	if err := json.Unmarshal(out.Body.Bytes(), &page); err != nil || len(page.Items) != 1 || page.Items[0] != a {
		t.Fatalf("retries generated duplicate descriptors: %s (%v)", out.Body, err)
	}
}

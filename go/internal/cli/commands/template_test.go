package commands

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// buildTestTarball constructs a minimal gzipped tarball that mirrors the
// layout of wendylabsinc/templates. The top-level directory name is arbitrary
// because extractTemplateArchive strips it; "templates-main/" matches what
// GitHub's tarball endpoint emits for the main branch.
func buildTestTarball(t *testing.T, topDir, language, templateName string, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for relPath, content := range files {
		name := topDir + "/" + language + "/" + templateName + "/" + relPath
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gz.Close: %v", err)
	}
	return buf.Bytes()
}

func TestExtractTemplateArchive_ReturnsFilesAndManifest(t *testing.T) {
	manifest := `{"name":"simple-api","description":"Test template","variables":[{"name":"PORT","type":"integer","default":8080}]}`
	files := map[string]string{
		"template.json": manifest,
		"main.go":       "package main\n",
		"README.md":     "# {{.APP_ID}}\n",
	}

	archive := buildTestTarball(t, "templates-main", "rust", "simple-api", files)

	got, gotManifest, err := extractTemplateArchive(bytes.NewReader(archive), "rust", "simple-api")
	if err != nil {
		t.Fatalf("extractTemplateArchive: %v", err)
	}

	if gotManifest == nil {
		t.Fatal("expected manifest to be returned")
	}
	if gotManifest.Name != "simple-api" {
		t.Errorf("manifest.Name = %q, want %q", gotManifest.Name, "simple-api")
	}
	if len(gotManifest.Variables) != 1 || gotManifest.Variables[0].Name != "PORT" {
		t.Errorf("manifest.Variables = %+v, want one PORT variable", gotManifest.Variables)
	}

	if _, ok := got["template.json"]; ok {
		t.Error("template.json should be stripped from the returned files map")
	}
	if string(got["main.go"]) != "package main\n" {
		t.Errorf("main.go contents = %q", got["main.go"])
	}
	if string(got["README.md"]) != "# {{.APP_ID}}\n" {
		t.Errorf("README.md contents = %q", got["README.md"])
	}
}

func TestExtractTemplateArchive_MissingManifestErrors(t *testing.T) {
	archive := buildTestTarball(t, "templates-main", "rust", "simple-api", map[string]string{
		"main.go": "package main\n",
	})

	_, _, err := extractTemplateArchive(bytes.NewReader(archive), "rust", "simple-api")
	if err == nil {
		t.Fatal("expected error for tarball missing template.json")
	}
	if !strings.Contains(err.Error(), "no template.json") {
		t.Errorf("error = %q, want error mentioning missing template.json", err.Error())
	}
}

func TestExtractTemplateArchive_IgnoresOtherLanguages(t *testing.T) {
	// Build a tarball containing two templates — rust/simple-api and
	// python/other — and ensure only the rust files come back.
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	write := func(name, content string) {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	write("templates-main/rust/simple-api/template.json", `{"name":"simple-api"}`)
	write("templates-main/rust/simple-api/main.rs", "fn main() {}\n")
	write("templates-main/python/other/template.json", `{"name":"other"}`)
	write("templates-main/python/other/app.py", "print('hi')\n")

	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gz.Close: %v", err)
	}

	files, manifest, err := extractTemplateArchive(bytes.NewReader(buf.Bytes()), "rust", "simple-api")
	if err != nil {
		t.Fatalf("extractTemplateArchive: %v", err)
	}
	if manifest == nil || manifest.Name != "simple-api" {
		t.Errorf("got manifest %+v, want simple-api", manifest)
	}
	if _, ok := files["main.rs"]; !ok {
		t.Errorf("expected main.rs in files map, got keys %v", keys(files))
	}
	if _, ok := files["app.py"]; ok {
		t.Error("python template should not leak into rust files map")
	}
}

func TestTemplateLanguagesForTemplate_ProbesRepoLayout(t *testing.T) {
	handlerErrs := make(chan string, 2)
	recordHandlerErr := func(msg string) {
		select {
		case handlerErrs <- msg:
		default:
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			recordHandlerErr("method = " + r.Method + ", want HEAD")
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/wendylabsinc/templates/main/python/realsense-camera/template.json":
			w.WriteHeader(http.StatusOK)
		case "/wendylabsinc/templates/main/swift/realsense-camera/template.json":
			w.WriteHeader(http.StatusNotFound)
		default:
			recordHandlerErr("unexpected probe path " + strconv.Quote(r.URL.Path))
			http.Error(w, "unexpected path", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	origBaseURL := templateRawBaseURL
	origClient := templateLanguageProbeClient
	templateRawBaseURL = srv.URL
	templateLanguageProbeClient = srv.Client()
	t.Cleanup(func() {
		templateRawBaseURL = origBaseURL
		templateLanguageProbeClient = origClient
	})

	meta := &repoMeta{
		Templates: []repoMetaTemplate{{Name: "realsense-camera"}},
		Languages: []repoMetaLanguage{
			{Key: langPython, Name: "Python"},
			{Key: langSwift, Name: "Swift"},
		},
	}

	languages, err := templateLanguagesForTemplate(context.Background(), meta, "realsense-camera", "")
	if err != nil {
		t.Fatalf("templateLanguagesForTemplate: %v", err)
	}
	select {
	case msg := <-handlerErrs:
		t.Fatal(msg)
	default:
	}
	if len(languages) != 1 || languages[0].Key != langPython {
		t.Fatalf("languages = %+v, want only python", languages)
	}
}

func TestTemplateLanguagesForTemplate_UsesMetadataLanguages(t *testing.T) {
	meta := &repoMeta{
		Templates: []repoMetaTemplate{{Name: "realsense-camera", Languages: []string{langPython}}},
		Languages: []repoMetaLanguage{
			{Key: langPython, Name: "Python"},
			{Key: langSwift, Name: "Swift"},
		},
	}

	languages, err := templateLanguagesForTemplate(context.Background(), meta, "realsense-camera", "")
	if err != nil {
		t.Fatalf("templateLanguagesForTemplate: %v", err)
	}
	if len(languages) != 1 || languages[0].Key != langPython {
		t.Fatalf("languages = %+v, want only python", languages)
	}
}

func TestDownloadTemplateArchiveFromURL_InvokesProgressCallback(t *testing.T) {
	archive := buildTestTarball(t, "templates-main", "rust", "simple-api", map[string]string{
		"template.json": `{"name":"simple-api"}`,
		"main.rs":       strings.Repeat("fn main() {}\n", 500),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	var (
		mu       sync.Mutex
		calls    int
		lastSize int64
		lastTot  int64
	)
	cb := func(written, total int64) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		lastSize = written
		lastTot = total
	}

	files, manifest, err := downloadTemplateArchiveFromURL(context.Background(), srv.URL, "main", "rust", "simple-api", cb)
	if err != nil {
		t.Fatalf("downloadTemplateArchiveFromURL: %v", err)
	}
	if manifest == nil || manifest.Name != "simple-api" {
		t.Errorf("manifest = %+v", manifest)
	}
	if _, ok := files["main.rs"]; !ok {
		t.Error("main.rs missing from files map")
	}

	mu.Lock()
	defer mu.Unlock()
	if calls == 0 {
		t.Error("progress callback was never invoked")
	}
	if lastTot != int64(len(archive)) {
		t.Errorf("final total = %d, want %d (Content-Length)", lastTot, len(archive))
	}
	if lastSize != int64(len(archive)) {
		t.Errorf("final written = %d, want %d", lastSize, len(archive))
	}
}

// TestDownloadTemplateArchiveFromURL_UnknownContentLengthNormalized verifies
// that when the server doesn't send Content-Length (chunked/unknown length),
// the progress callback receives total=0 rather than -1. This is the
// progressCallback doc contract.
func TestDownloadTemplateArchiveFromURL_UnknownContentLengthNormalized(t *testing.T) {
	archive := buildTestTarball(t, "templates-main", "rust", "simple-api", map[string]string{
		"template.json": `{"name":"simple-api"}`,
		"main.rs":       "fn main() {}\n",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Force chunked transfer encoding so ContentLength == -1 on the
		// client side.
		w.Header().Set("Transfer-Encoding", "chunked")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		half := len(archive) / 2
		_, _ = w.Write(archive[:half])
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = w.Write(archive[half:])
	}))
	t.Cleanup(srv.Close)

	var (
		mu       sync.Mutex
		sawTotal int64 = -99 // sentinel so we can tell if callback ran
	)
	cb := func(written, total int64) {
		mu.Lock()
		defer mu.Unlock()
		sawTotal = total
	}

	_, _, err := downloadTemplateArchiveFromURL(context.Background(), srv.URL, "main", "rust", "simple-api", cb)
	if err != nil {
		t.Fatalf("downloadTemplateArchiveFromURL: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if sawTotal < 0 {
		t.Errorf("progress callback received total = %d, want 0 (normalized from unknown)", sawTotal)
	}
}

func TestDownloadTemplateArchiveFromURL_NilCallbackIsSafe(t *testing.T) {
	archive := buildTestTarball(t, "templates-main", "rust", "simple-api", map[string]string{
		"template.json": `{"name":"simple-api"}`,
		"main.rs":       "fn main() {}\n",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	files, manifest, err := downloadTemplateArchiveFromURL(context.Background(), srv.URL, "main", "rust", "simple-api", nil)
	if err != nil {
		t.Fatalf("downloadTemplateArchiveFromURL with nil callback: %v", err)
	}
	if manifest == nil {
		t.Fatal("expected manifest")
	}
	if _, ok := files["main.rs"]; !ok {
		t.Error("main.rs missing from files map")
	}
}

// TestDownloadTemplateArchiveFromURL_CancelledContext verifies that a
// cancelled context aborts the HTTP request rather than blocking forever.
func TestDownloadTemplateArchiveFromURL_CancelledContext(t *testing.T) {
	// Server that hangs until the client disconnects. It never sends a
	// response body, so only a cancelled context can unblock the client.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel before the call so it aborts immediately

	_, _, err := downloadTemplateArchiveFromURL(ctx, srv.URL, "main", "rust", "simple-api", nil)
	if err == nil {
		t.Fatal("expected cancelled context to produce an error")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("error = %q, want it to mention cancellation", err.Error())
	}
}

func TestDownloadTemplateArchiveFromURL_404MentionsBranch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	_, _, err := downloadTemplateArchiveFromURL(context.Background(), srv.URL, "nonexistent-branch", "rust", "simple-api", nil)
	if err == nil {
		t.Fatal("expected 404 to return an error")
	}
	if !strings.Contains(err.Error(), "nonexistent-branch") {
		t.Errorf("error = %q, want it to mention the branch name", err.Error())
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error = %q, want it to mention 'not found'", err.Error())
	}
}

func TestDownloadTemplateArchiveFromURL_RetriesTransientTimeout(t *testing.T) {
	archive := buildTestTarball(t, "templates-main", "python", "simple-api", map[string]string{
		"template.json": `{"name":"simple-api"}`,
		"app.py":        "print('hi')\n",
	})

	origTimeout := templateArchiveAttemptTimeout
	origAttempts := templateArchiveMaxAttempts
	origDelay := templateArchiveRetryDelay
	templateArchiveAttemptTimeout = 50 * time.Millisecond
	templateArchiveMaxAttempts = 2
	templateArchiveRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() {
		templateArchiveAttemptTimeout = origTimeout
		templateArchiveMaxAttempts = origAttempts
		templateArchiveRetryDelay = origDelay
	})

	var (
		mu       sync.Mutex
		attempts int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		attempt := attempts
		mu.Unlock()

		if attempt == 1 {
			flusher, _ := w.(http.Flusher)
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
			_, _ = w.Write(archive[:len(archive)/2])
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(2 * templateArchiveAttemptTimeout)
			_, _ = w.Write(archive[len(archive)/2:])
			return
		}

		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	files, manifest, err := downloadTemplateArchiveFromURL(context.Background(), srv.URL, "main", "python", "simple-api", nil)
	if err != nil {
		t.Fatalf("downloadTemplateArchiveFromURL after retry: %v", err)
	}
	if manifest == nil || manifest.Name != "simple-api" {
		t.Fatalf("manifest = %+v, want simple-api", manifest)
	}
	if string(files["app.py"]) != "print('hi')\n" {
		t.Fatalf("app.py = %q", files["app.py"])
	}

	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

// A slow link that keeps delivering bytes must not time out: the attempt
// timeout bounds the wait for the next bytes, not the whole download.
func TestDownloadTemplateArchiveFromURL_SlowLinkDoesNotTimeOut(t *testing.T) {
	archive := buildTestTarball(t, "templates-main", "python", "simple-api", map[string]string{
		"template.json": `{"name":"simple-api"}`,
		"app.py":        "print('hi')\n",
	})

	origTimeout := templateArchiveAttemptTimeout
	origAttempts := templateArchiveMaxAttempts
	origDelay := templateArchiveRetryDelay
	templateArchiveAttemptTimeout = 100 * time.Millisecond
	templateArchiveMaxAttempts = 2
	templateArchiveRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() {
		templateArchiveAttemptTimeout = origTimeout
		templateArchiveMaxAttempts = origAttempts
		templateArchiveRetryDelay = origDelay
	})

	// 30 writes 10ms apart: never quiet for long, but three attempt timeouts in all.
	const pieces = 30
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
		for i := 0; i < pieces; i++ {
			if _, err := w.Write(archive[i*len(archive)/pieces : (i+1)*len(archive)/pieces]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)

	started := time.Now()
	files, _, err := downloadTemplateArchiveFromURL(context.Background(), srv.URL, "main", "python", "simple-api", nil)
	if err != nil {
		t.Fatalf("slow but live download failed after %s: %v", time.Since(started), err)
	}
	if string(files["app.py"]) != "print('hi')\n" {
		t.Fatalf("app.py = %q", files["app.py"])
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want the first one to finish", got)
	}
	if elapsed := time.Since(started); elapsed <= templateArchiveAttemptTimeout {
		t.Fatalf("transfer took %s, which does not outlast the %s attempt timeout", elapsed, templateArchiveAttemptTimeout)
	}
}

// A server that stops sending fails every attempt after the attempt timeout,
// and the error says that no data arrived.
func TestDownloadTemplateArchiveFromURL_StallFailsAfterIdleTimeout(t *testing.T) {
	archive := buildTestTarball(t, "templates-main", "python", "simple-api", map[string]string{
		"template.json": `{"name":"simple-api"}`,
		"app.py":        "print('hi')\n",
	})

	origTimeout := templateArchiveAttemptTimeout
	origAttempts := templateArchiveMaxAttempts
	origDelay := templateArchiveRetryDelay
	templateArchiveAttemptTimeout = 50 * time.Millisecond
	templateArchiveMaxAttempts = 2
	templateArchiveRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() {
		templateArchiveAttemptTimeout = origTimeout
		templateArchiveMaxAttempts = origAttempts
		templateArchiveRetryDelay = origDelay
	})

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
		_, _ = w.Write(archive[:len(archive)/2])
		w.(http.Flusher).Flush()
		<-r.Context().Done() // never sends the rest
	}))
	t.Cleanup(srv.Close)

	_, _, err := downloadTemplateArchiveFromURL(context.Background(), srv.URL, "main", "python", "simple-api", nil)
	if !errors.Is(err, errDownloadStalled) || !strings.Contains(err.Error(), "no data received for 50ms") {
		t.Fatalf("err = %v, want a stall error that names the timeout", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

func TestDownloadTemplateArchiveFromURL_CancelledDuringRetryWaitReturnsContextError(t *testing.T) {
	origTimeout := templateArchiveAttemptTimeout
	origAttempts := templateArchiveMaxAttempts
	origDelay := templateArchiveRetryDelay
	templateArchiveAttemptTimeout = 20 * time.Millisecond
	templateArchiveMaxAttempts = 3
	templateArchiveRetryDelay = 200 * time.Millisecond
	t.Cleanup(func() {
		templateArchiveAttemptTimeout = origTimeout
		templateArchiveMaxAttempts = origAttempts
		templateArchiveRetryDelay = origDelay
	})

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		time.Sleep(2 * templateArchiveAttemptTimeout)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := downloadTemplateArchiveFromURL(ctx, srv.URL, "main", "python", "simple-api", nil)
		errCh <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	err := <-errCh
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestProgressReader_TracksBytes(t *testing.T) {
	data := []byte("hello world from the progress reader")
	var calls []int64

	pr := &progressReader{
		r:     bytes.NewReader(data),
		total: int64(len(data)),
		onProgress: func(written, total int64) {
			calls = append(calls, written)
		},
	}

	buf := make([]byte, 8)
	var total int
	for {
		n, err := pr.Read(buf)
		total += n
		if err != nil {
			break
		}
	}

	if total != len(data) {
		t.Errorf("read %d bytes, want %d", total, len(data))
	}
	if len(calls) == 0 {
		t.Fatal("progress callback never invoked")
	}
	if calls[len(calls)-1] != int64(len(data)) {
		t.Errorf("final written = %d, want %d", calls[len(calls)-1], len(data))
	}
}

func TestExtractTemplateArchive_ParsesSchema(t *testing.T) {
	schema := `{
		"phases":[{
			"id":"p1","title":"Phase 1",
			"questions":[
				{"id":"MODE","label":"Mode?","type":"radio","required":true,
				 "options":[{"value":"local","label":"Local","size":"edge","parameters":"4B","comments":"small device"},{"value":"cloud","label":"Cloud"}]}
			]
		}]
	}`
	files := map[string]string{
		"template.json":        `{"name":"with-schema"}`,
		"template.schema.json": schema,
		"main.py":              "print('hi')\n",
	}
	archive := buildTestTarball(t, "templates-main", "python", "with-schema", files)

	_, manifest, err := extractTemplateArchive(bytes.NewReader(archive), "python", "with-schema")
	if err != nil {
		t.Fatalf("extractTemplateArchive: %v", err)
	}
	if manifest.Schema == nil {
		t.Fatal("expected Schema to be populated from template.schema.json")
	}
	if len(manifest.Schema.Phases) != 1 {
		t.Fatalf("Schema.Phases len = %d, want 1", len(manifest.Schema.Phases))
	}
	phase := manifest.Schema.Phases[0]
	if phase.ID != "p1" {
		t.Errorf("phase.ID = %q, want %q", phase.ID, "p1")
	}
	if len(phase.Questions) != 1 || phase.Questions[0].ID != "MODE" {
		t.Errorf("phase.Questions = %+v, want one MODE question", phase.Questions)
	}
	opt := phase.Questions[0].Options[0]
	if opt.Size != "edge" || opt.Parameters != "4B" || opt.Comments != "small device" {
		t.Errorf("schema option metadata = %+v, want size/parameters/comments", opt)
	}
}

func TestExtractTemplateArchive_NoSchema_SchemaIsNil(t *testing.T) {
	files := map[string]string{
		"template.json": `{"name":"no-schema"}`,
		"main.py":       "print('hi')\n",
	}
	archive := buildTestTarball(t, "templates-main", "python", "no-schema", files)

	_, manifest, err := extractTemplateArchive(bytes.NewReader(archive), "python", "no-schema")
	if err != nil {
		t.Fatalf("extractTemplateArchive: %v", err)
	}
	if manifest.Schema != nil {
		t.Error("expected Schema to be nil when template.schema.json is absent")
	}
}

func TestEvaluateSchemaCondition(t *testing.T) {
	eq := func(s string) *string { return &s }

	vals := map[string]interface{}{
		"MODE":     "local",
		"FEATURES": "gps,camera",
	}

	cases := []struct {
		name string
		cond *templateSchemaCondition
		want bool
	}{
		{"nil condition", nil, true},
		{"equals match", &templateSchemaCondition{QuestionID: "MODE", Equals: eq("local")}, true},
		{"equals no match", &templateSchemaCondition{QuestionID: "MODE", Equals: eq("cloud")}, false},
		{"in match", &templateSchemaCondition{QuestionID: "MODE", In: []string{"cloud", "local"}}, true},
		{"in no match", &templateSchemaCondition{QuestionID: "MODE", In: []string{"cloud"}}, false},
		{"contains match", &templateSchemaCondition{QuestionID: "FEATURES", Contains: eq("gps")}, true},
		{"contains no match", &templateSchemaCondition{QuestionID: "FEATURES", Contains: eq("lidar")}, false},
		{"missing questionId", &templateSchemaCondition{QuestionID: "UNKNOWN", Equals: eq("x")}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateSchemaCondition(tc.cond, vals)
			if got != tc.want {
				t.Errorf("evaluateSchemaCondition = %v, want %v", got, tc.want)
			}
		})
	}
}

// keys returns the sorted keys of a map[string][]byte — used in test failure
// messages so the output is deterministic.
func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestRenderTemplateContent(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		content string
		vals    map[string]interface{}
		want    string
	}{
		{
			name:    "simple variable substitution",
			path:    "Dockerfile",
			content: "EXPOSE {{.PORT}}\n",
			vals:    map[string]interface{}{"PORT": 3005},
			want:    "EXPOSE 3005\n",
		},
		{
			name: "if/else branches on variable (jetson)",
			path: "Dockerfile",
			content: `{{if eq .TARGET "jetson"}}FROM dustynv/pytorch:latest
{{else}}FROM python:3.11-slim-bookworm
{{end}}`,
			vals: map[string]interface{}{"TARGET": "jetson"},
			want: `FROM dustynv/pytorch:latest
`,
		},
		{
			name: "if/else branches on variable (generic)",
			path: "Dockerfile",
			content: `{{if eq .TARGET "jetson"}}FROM dustynv/pytorch:latest
{{else}}FROM python:3.11-slim-bookworm
{{end}}`,
			vals: map[string]interface{}{"TARGET": "generic"},
			want: `FROM python:3.11-slim-bookworm
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renderTemplateContent(tc.path, []byte(tc.content), tc.vals)
			if err != nil {
				t.Fatalf("renderTemplateContent: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("got %q, want %q", string(got), tc.want)
			}
		})
	}
}

func TestRenderTemplateContentParseError(t *testing.T) {
	// An invalid template action must surface a path-scoped parse error rather
	// than silently producing a file with unrendered actions.
	_, err := renderTemplateContent(
		"weird.txt",
		[]byte("{{ not valid go template }} but {{.PORT}} should still work"),
		map[string]interface{}{"PORT": 8080},
	)
	if err == nil {
		t.Fatal("expected parse error, got nil")
	}
	if !strings.Contains(err.Error(), "weird.txt") {
		t.Errorf("error should mention the file path, got: %v", err)
	}
}

func TestRenderTemplateContentMissingKeyError(t *testing.T) {
	// Referencing an undeclared variable must surface an error rather than
	// silently rendering as "<no value>".
	_, err := renderTemplateContent(
		"Dockerfile",
		[]byte("EXPOSE {{.MISSING}}\n"),
		map[string]interface{}{"PORT": 3005},
	)
	if err == nil {
		t.Fatal("expected error for missing key, got nil")
	}
	if !strings.Contains(err.Error(), "Dockerfile") {
		t.Errorf("error should mention the file path, got: %v", err)
	}
}

func TestRenderTemplateContentExecuteError(t *testing.T) {
	// Parse succeeds but Execute fails — calling a method that doesn't exist
	// on the data map. The error must be surfaced so the user sees it.
	_, err := renderTemplateContent(
		"Dockerfile",
		[]byte(`{{.PORT.NonExistentMethod}}`),
		map[string]interface{}{"PORT": 3005},
	)
	if err == nil {
		t.Fatal("expected error from Execute, got nil")
	}
	if !strings.Contains(err.Error(), "Dockerfile") {
		t.Errorf("error should mention the file path, got: %v", err)
	}
}

func TestCollectTemplateValues_NonInteractiveMissingVariable(t *testing.T) {
	origFn := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return false }
	t.Cleanup(func() { isInteractiveTerminalFn = origFn })

	manifest := &templateManifest{Variables: []templateVariable{
		{Name: "APP_ID", Type: "string"},
		{Name: "PORT", Type: "integer", Default: float64(8080)},
		{Name: "GOOGLE_API_KEY", Type: "string", Required: true},
	}}
	_, err := collectTemplateValues(manifest, "test-app", nil)
	if err == nil || !strings.Contains(err.Error(), "--var GOOGLE_API_KEY=VALUE") {
		t.Fatalf("missing variable should report the override flag, got %v", err)
	}

	values, err := collectTemplateValues(manifest, "test-app", map[string]string{"GOOGLE_API_KEY": "test-value"})
	if err != nil {
		t.Fatal(err)
	}
	if values["APP_ID"] != "test-app" || values["PORT"] != float64(8080) || values["GOOGLE_API_KEY"] != "test-value" {
		t.Errorf("unexpected template values: %v", values)
	}
}

// TestCollectSchemaAnswers_NonInteractiveDefaults verifies that in non-interactive
// mode, schema questions are answered using their declared defaults without
// launching TUI prompts.
func TestCollectSchemaAnswers_NonInteractiveDefaults(t *testing.T) {
	origFn := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return false }
	t.Cleanup(func() { isInteractiveTerminalFn = origFn })

	schema := &templateSchema{
		Phases: []templateSchemaPhase{
			{
				Title: "Project Type",
				Questions: []templateSchemaQuestion{
					{ID: "project_type", Label: "Project Type", Type: "radio", Default: "cloud", Options: []templateSchemaOption{
						{Value: "cloud", Label: "Cloud"},
						{Value: "edge", Label: "Edge"},
					}},
					{ID: "name", Label: "Name", Type: "input", Default: "my-app"},
					{ID: "features", Label: "Features", Type: "checkbox", Default: "a,b", Options: []templateSchemaOption{
						{Value: "a", Label: "A"},
						{Value: "b", Label: "B"},
						{Value: "c", Label: "C"},
					}},
				},
			},
		},
	}

	vals := map[string]interface{}{}
	if err := collectSchemaAnswers(schema, vals); err != nil {
		t.Fatalf("collectSchemaAnswers: %v", err)
	}

	if vals["project_type"] != "cloud" {
		t.Errorf("project_type = %v, want cloud", vals["project_type"])
	}
	if vals["name"] != "my-app" {
		t.Errorf("name = %v, want my-app", vals["name"])
	}
	if vals["features"] != "a,b" {
		t.Errorf("features = %v, want a,b", vals["features"])
	}
	if vals["features_a"] != true {
		t.Errorf("features_a = %v, want true", vals["features_a"])
	}
	if vals["features_b"] != true {
		t.Errorf("features_b = %v, want true", vals["features_b"])
	}
	if vals["features_c"] != false {
		t.Errorf("features_c = %v, want false", vals["features_c"])
	}
}

// TestCollectSchemaAnswers_NonInteractiveNoDefaultUsesFirstOption verifies
// that a radio question with no default falls back to the first option value.
func TestCollectSchemaAnswers_NonInteractiveNoDefaultUsesFirstOption(t *testing.T) {
	origFn := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return false }
	t.Cleanup(func() { isInteractiveTerminalFn = origFn })

	schema := &templateSchema{
		Phases: []templateSchemaPhase{
			{Questions: []templateSchemaQuestion{
				{ID: "mode", Label: "Mode", Type: "radio", Options: []templateSchemaOption{
					{Value: "first", Label: "First"},
					{Value: "second", Label: "Second"},
				}},
			}},
		},
	}

	vals := map[string]interface{}{}
	if err := collectSchemaAnswers(schema, vals); err != nil {
		t.Fatalf("collectSchemaAnswers: %v", err)
	}
	if vals["mode"] != "first" {
		t.Errorf("mode = %v, want first (first option fallback)", vals["mode"])
	}
}

// TestCollectSchemaAnswers_SkipsPreAnswered verifies that questions already
// present in vals (e.g. pre-supplied via --var) are not overwritten.
func TestCollectSchemaAnswers_SkipsPreAnswered(t *testing.T) {
	origFn := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return false }
	t.Cleanup(func() { isInteractiveTerminalFn = origFn })

	schema := &templateSchema{
		Phases: []templateSchemaPhase{
			{Questions: []templateSchemaQuestion{
				{ID: "project_type", Label: "Project Type", Type: "radio", Default: "cloud", Options: []templateSchemaOption{
					{Value: "cloud", Label: "Cloud"},
					{Value: "edge", Label: "Edge"},
				}},
			}},
		},
	}

	vals := map[string]interface{}{"project_type": "edge"}
	if err := collectSchemaAnswers(schema, vals); err != nil {
		t.Fatalf("collectSchemaAnswers: %v", err)
	}
	if vals["project_type"] != "edge" {
		t.Errorf("project_type = %v, want edge (pre-supplied value must not be overwritten)", vals["project_type"])
	}
}

// TestCollectSchemaAnswers_RequiredNoDefaultErrors verifies that a required
// input question with no default returns an error in non-interactive mode.
func TestCollectSchemaAnswers_RequiredNoDefaultErrors(t *testing.T) {
	origFn := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return false }
	t.Cleanup(func() { isInteractiveTerminalFn = origFn })

	schema := &templateSchema{
		Phases: []templateSchemaPhase{
			{Questions: []templateSchemaQuestion{
				{ID: "api_key", Label: "API Key", Type: "input", Required: true},
			}},
		},
	}

	vals := map[string]interface{}{}
	err := collectSchemaAnswers(schema, vals)
	if err == nil {
		t.Fatal("expected error for required question with no default, got nil")
	}
	if !strings.Contains(err.Error(), "--var") {
		t.Errorf("error = %q, want it to mention --var for supplying the value", err.Error())
	}
}

func TestIsTextFile_CoversTemplateSourceExtensions(t *testing.T) {
	// Every language the templates repo ships must have its source files
	// substituted; a miss leaves {{.PORT}}-style tokens in scaffolded code.
	for _, path := range []string{
		"main.py", "src/main.rs", "Sources/App/main.swift",
		"app/index.js", "main.mojo", "pkg/wendynet/net.mojo",
	} {
		if !isTextFile(path) {
			t.Errorf("isTextFile(%q) = false; template tokens would not be substituted", path)
		}
	}
	if isTextFile("assets/logo.jpeg") {
		t.Error("isTextFile should reject binary assets")
	}
}

// A file can arrive while a template is being downloaded, after the initial
// destination check. Exercise the real downloader, extractor, and renderer.
func TestRenderAndWriteTemplate_PreservesFileArrivingDuringDownload(t *testing.T) {
	cwd := t.TempDir()
	dest := filepath.Join(cwd, "sapi")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 0 {
		t.Fatalf("destination must start empty: %v, %v", entries, err)
	}
	original := []byte("valuable bytes written while template downloads\n")
	path := filepath.Join(dest, "Package.swift")
	archive := buildTestTarball(t, "templates-fixture", "swift", "simple-api", map[string]string{
		"template.json": `{"name":"simple-api"}`,
		"Package.swift": `name: "{{.APP_ID}}"`,
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile(path, original, 0o644); err != nil {
			t.Error(err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	files, _, err := downloadTemplateArchiveFromURL(context.Background(), server.URL, "fixture", "swift", "simple-api", nil)
	if err != nil {
		t.Fatal(err)
	}
	vals := map[string]interface{}{"APP_ID": "sapi"}
	err = renderAndWriteTemplate(files, dest, "sapi", "simple-api", vals, false)
	if !errors.Is(err, os.ErrExist) {
		t.Errorf("want an existing-file error, got %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("file written during download was replaced: %q", got)
	}

	// The same downloaded fixture must still render normally into a fresh tree.
	fresh := filepath.Join(cwd, "fresh")
	if err := renderAndWriteTemplate(files, fresh, "sapi", "simple-api", vals, false); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(filepath.Join(fresh, "Package.swift"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `name: "sapi"` {
		t.Fatalf("template was not rendered: %q", got)
	}
}

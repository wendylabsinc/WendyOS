package commands

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestDataCloudReaderCommands(t *testing.T) {
	const service = "spiffe://wendy.sh/tenant/" + liteTestTenant + "/service/review"
	uri, err := url.Parse(service)
	if err != nil {
		t.Fatal(err)
	}
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{uri},
	}
	serviceDER, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	servicePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serviceDER})
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(servicePEM) {
		t.Fatal("invalid ML-DSA service certificate")
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	type request struct {
		path  string
		query url.Values
		count int
	}
	var last request
	observed := func() request {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
	payload := []byte{0, '\n', 0xff, 0x7f}
	listing := `{"episodes":[{"episode_id":"e1","started_at_unix_nanos":1800000000000000123}],"next_cursor":"page+="}`
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.VerifiedChains) == 0 || r.TLS.PeerCertificates[0].URIs[0].String() != service {
			t.Error("missing authenticated service identity")
		}
		mu.Lock()
		last = request{path: r.URL.EscapedPath(), query: r.URL.Query(), count: last.count + 1}
		mu.Unlock()
		switch r.URL.EscapedPath() {
		case "/v1/episodes":
			io.WriteString(w, listing)
		case "/v1/facets", "/v1/episodes/e1", "/v1/episodes/e1/files", "/v1/episodes/e1/predictions":
			io.WriteString(w, `{"ok":true}`)
		case "/v1/episodes/e1/files/frames%2Fa%2Bb+%23.bin":
			w.Write(payload)
		case "/v1/episodes/e1/files/truncated":
			w.Header().Set("Content-Length", "100")
			w.Write(payload)
		case "/v1/episodes/missing":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"episode missing from catalogue"}`)
		case "/v1/episodes/redirect":
			http.Redirect(w, r, "/v1/facets", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	dir := t.TempDir()
	writePEM := func(name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("WENDY_DATA_READER_CERT", writePEM("service.pem", string(servicePEM)))
	t.Setenv("WENDY_DATA_READER_KEY", writePEM("key.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))))
	t.Setenv("WENDY_DATA_READER_CA", writePEM("ca.pem", string(pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: server.Certificate().Raw,
	}))))
	t.Setenv("WENDY_DATA_READER_URL", server.URL)
	old := jsonOutput
	t.Cleanup(func() { jsonOutput = old })
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		root := &cobra.Command{Use: "wendy", SilenceErrors: true, SilenceUsage: true}
		root.SetOut(&out)
		root.PersistentFlags().BoolVar(&jsonOutput, "json", false, "")
		root.AddCommand(newDataCmd())
		root.SetArgs(append([]string{"data", "cloud"}, args...))
		_, err := root.ExecuteC()
		return out.String(), err
	}

	got, err := run("episodes", "--json", "--campaign", "demo +", "--asset", "robot", "--cursor", "page+=", "--has-predictions=false", "--limit", "3")
	gotPath, gotQuery := observed().path, observed().query
	if err != nil || got != listing+"\n" || gotPath != "/v1/episodes" ||
		gotQuery.Get("campaign") != "demo +" || gotQuery.Get("asset") != "robot" ||
		gotQuery.Get("has_predictions") != "false" || gotQuery.Get("limit") != "3" || gotQuery.Get("cursor") != "page+=" {
		t.Fatalf("list returned %q, %v, request %q %v", got, err, gotPath, gotQuery)
	}
	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"facets"}, "/v1/facets"}, {[]string{"inspect", "e1"}, "/v1/episodes/e1"},
		{[]string{"files", "e1"}, "/v1/episodes/e1/files"}, {[]string{"predictions", "e1"}, "/v1/episodes/e1/predictions"},
	} {
		got, err := run(tc.args...)
		if err != nil || !strings.Contains(got, `"ok": true`) || observed().path != tc.path {
			t.Fatalf("%v returned %s, %v, path %s", tc.args, got, err, observed().path)
		}
	}
	got, err = run("download", "e1", "frames/a+b #.bin")
	if err != nil || got != string(payload) {
		t.Fatalf("download returned %q, %v", got, err)
	}

	output := filepath.Join(dir, "recording.bin")
	if got, err := run("download", "e1", "truncated", "-o", output); err == nil || got != "" {
		t.Fatalf("truncated stream returned %q, %v", got, err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatal("published partial file", err)
	}
	got, err = run("download", "e1", "frames/a+b #.bin", "--output", output, "--json")
	if err != nil || !strings.Contains(got, `"size_bytes":4`) {
		t.Fatal(got, err)
	}
	if _, err := run("download", "e1", "truncated", "-o", output); err == nil || !strings.Contains(err.Error(), "exist") {
		t.Fatal("failed to protect existing output", err)
	}
	stored, err := os.ReadFile(output)
	if err != nil || !bytes.Equal(stored, payload) {
		t.Fatalf("output = %q, %v", stored, err)
	}
	if got, err := run("inspect", "missing"); err == nil || !strings.Contains(err.Error(), "404") ||
		!strings.Contains(err.Error(), "episode missing") || got != "" {
		t.Fatalf("unexpected error output %q, %v", got, err)
	}
	before := observed().count
	if _, err := run("inspect", "redirect"); err == nil || observed().count != before+1 {
		t.Fatal("followed a reader redirect", err)
	}
	before = observed().count
	for _, args := range [][]string{{"download", "e1", "../x"}, {"inspect", "a/b"}, {"download", "e1", "x", "--json"}} {
		if _, err := run(args...); err == nil || observed().count != before {
			t.Fatal(args, "should fail before dial", err)
		}
	}
}

func TestDataCloudReaderOrigin(t *testing.T) {
	t.Setenv("WENDY_DATA_TENANT_SLUG", "acme")
	t.Setenv("WENDY_DATA_READER_URL", "")
	for _, tc := range []struct {
		o    dataReaderOptions
		want string
	}{
		{dataReaderOptions{}, "https://acme.reader.data.wendy.dev"},
		{dataReaderOptions{tenant: "north-1"}, "https://north-1.reader.data.wendy.dev"},
		{dataReaderOptions{readerURL: "https://reader.test:8443/"}, "https://reader.test:8443"},
		{dataReaderOptions{tenant: "acme.evil"}, ""}, {dataReaderOptions{readerURL: "http://reader.test"}, ""},
		{dataReaderOptions{readerURL: "https://reader.test/v1"}, ""}, {dataReaderOptions{readerURL: "https://name@reader.test"}, ""},
	} {
		got, err := tc.o.origin()
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%+v => %q, %v; want %q", tc.o, got, err, tc.want)
		}
	}
	t.Setenv("WENDY_DATA_READER_URL", "https://from-env.test")
	got, err := (&dataReaderOptions{tenant: "flag"}).origin()
	if err != nil || got != "https://flag.reader.data.wendy.dev" {
		t.Fatalf("flag ignored in favor of env URL: %q, %v", got, err)
	}
}

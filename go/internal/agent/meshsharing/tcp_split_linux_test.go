//go:build linux

package meshsharing

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const splitTestOrigin = "198.51.100.7"

func TestSplitTCPOrigin(t *testing.T) {
	for _, invalid := range []string{"", "::1", "192.168.10.3", "10.88.0.2", "169.254.1.1", "240.0.0.3", "invalid"} {
		if splitTCPOrigin(invalid).IsValid() {
			t.Errorf("selected split origin %q", invalid)
		}
	}
	if want := netip.MustParseAddr(splitTestOrigin); splitTCPOrigin(splitTestOrigin) != want {
		t.Fatal("explicit test origin did not enable split TCP")
	}
}

func TestLeaseTCPSplitNamespace(t *testing.T) {
	if os.Getenv("WENDY_MESH_NAMESPACE_TEST") != "1" {
		t.Skip("disposable privileged Linux network namespaces required")
	}
	donor, borrower, origin := fmt.Sprintf("wsd%d", os.Getpid()), fmt.Sprintf("wsb%d", os.Getpid()), fmt.Sprintf("wso%d", os.Getpid())
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %v\n%s", args, err, out)
		}
	}
	for _, ns := range []string{donor, borrower, origin} {
		run("netns", "add", ns)
		t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", ns).Run() })
		run("-n", ns, "link", "set", "lo", "up")
	}
	run("-n", donor, "link", "add", "wlmi2", "type", "veth", "peer", "name", "borrowed0", "netns", borrower)
	run("-n", donor, "link", "add", "uplink0", "type", "veth", "peer", "name", "origin0", "netns", origin)
	for _, link := range []struct{ ns, iface, address string }{
		{donor, "wlmi2", "10.88.0.1/30"}, {borrower, "borrowed0", "10.88.0.2/30"},
		{donor, "uplink0", "192.0.2.1/30"}, {origin, "origin0", "192.0.2.2/30"},
		{origin, "lo", splitTestOrigin + "/32"},
	} {
		run("-n", link.ns, "link", "set", link.iface, "up")
		run("-n", link.ns, "addr", "add", link.address, "dev", link.iface)
	}
	run("-n", donor, "route", "add", splitTestOrigin+"/32", "via", "192.0.2.2", "dev", "uplink0")
	run("-n", borrower, "route", "add", splitTestOrigin+"/32", "via", "10.88.0.1", "dev", "borrowed0")

	root := t.TempDir()
	t.Setenv("WENDY_SHARING_SYNC", root)
	start := func(ns, role string) *exec.Cmd {
		t.Helper()
		child := exec.Command("ip", "netns", "exec", ns, os.Args[0], "-test.run=^TestLeaseTCPSplitNamespaceProcess$", "-test.v")
		child.Env = append(os.Environ(), "WENDY_MESH_SPLIT_ROLE="+role)
		logFile, err := os.Create(filepath.Join(root, role+".log"))
		if err != nil {
			t.Fatal(err)
		}
		child.Stdout, child.Stderr = logFile, logFile
		if err := child.Start(); err != nil {
			_ = logFile.Close()
			t.Fatal(err)
		}
		_ = logFile.Close()
		t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
		return child
	}
	upstream := start(origin, "origin")
	proxy := start(donor, "donor")
	namespaceWait(t, "split-origin-ready")
	namespaceWait(t, "split-donor-ready")
	curl := []string{"netns", "exec", borrower, "curl", "--disable", "-4fsS", "--noproxy", "*",
		"--max-time", "7", "--cacert", filepath.Join(root, "certificate.pem"),
		"--resolve", "example.com:443:" + splitTestOrigin}
	cmd := exec.Command("ip", append(curl, "https://example.com/download")...)
	if output, err := cmd.CombinedOutput(); err != nil || !bytes.Equal(output, bytes.Repeat([]byte("payload"), 1024)) {
		t.Fatalf("TLS request via relay: %v, bytes=%d, prefix=%q", err, len(output), output[:min(200, len(output))])
	}
	active := exec.Command("ip", append(curl, "https://example.com/hold")...)
	if err := active.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = active.Process.Kill(); _ = active.Wait() })
	namespaceWait(t, "split-held-request")
	namespaceReady(t, "split-test-done")
	if err := active.Wait(); err == nil {
		t.Fatal("closed lease let active request complete")
	} else if code := active.ProcessState.ExitCode(); code == 28 {
		t.Fatal("active request only ended at the curl deadline")
	}
	namespaceReady(t, "split-origin-finish")
	for role, child := range map[string]*exec.Cmd{"origin": upstream, "donor": proxy} {
		if err := child.Wait(); err != nil {
			logFile, _ := os.ReadFile(filepath.Join(root, role+".log"))
			t.Fatalf("%s fixture: %v\n%s", role, err, logFile)
		}
	}
}

func TestLeaseTCPSplitNamespaceProcess(t *testing.T) {
	switch os.Getenv("WENDY_MESH_SPLIT_ROLE") {
	case "origin":
		listener, err := net.Listen("tcp4", splitTestOrigin+":443")
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if host != "192.0.2.1" {
				http.Error(w, "unexpected donor uplink source", http.StatusBadRequest)
				return
			}
			if r.URL.Path == "/hold" {
				namespaceReady(t, "split-held-request")
				<-r.Context().Done()
				return
			}
			_, _ = w.Write(bytes.Repeat([]byte("payload"), 1024))
		}))
		_ = server.Listener.Close()
		server.Listener = listener
		server.StartTLS()
		t.Cleanup(server.Close)
		certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		if err := os.WriteFile(filepath.Join(os.Getenv("WENDY_SHARING_SYNC"), "certificate.pem"), certificate, 0600); err != nil {
			t.Fatal(err)
		}
		namespaceReady(t, "split-origin-ready")
		namespaceWait(t, "split-origin-finish")
	case "donor":
		ctx := context.Background()
		if _, err := command(ctx, "iptables", "-A", "INPUT", "-i", "wlmi2", "-j", "DROP"); err != nil {
			t.Fatal(err)
		}
		relay, rules, err := installLeaseTCPSplit(ctx, "wlmi2", "uplink0", netip.MustParseAddr("10.88.0.2"), netip.MustParseAddr(splitTestOrigin))
		if err != nil {
			t.Fatal(err)
		}
		defer relay.close()
		namespaceReady(t, "split-donor-ready")
		namespaceWait(t, "split-test-done")
		relay.close()
		if err := removeInternetRules(ctx, &rules); err != nil {
			t.Fatal(err)
		}
		for _, item := range [][2]string{{"filter", "INPUT"}, {"nat", "PREROUTING"}} {
			rules, err := command(ctx, "iptables", "-t", item[0], "-S", item[1])
			if err != nil || strings.Contains(rules, internetMarker) {
				t.Fatalf("split TCP rules persisted: %v\n%s", err, rules)
			}
		}
	default:
		t.Skip("namespace subprocess")
	}
}

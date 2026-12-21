package containerd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const hostsLocalhostLine = "127.0.0.1\tlocalhost\n"

// readHeldHostsFile reads the whole file through f, a descriptor opened before
// the writes under test. Like a container's /etc/hosts mount, it stays on the
// file it was given.
func readHeldHostsFile(t *testing.T, f *os.File) string {
	t.Helper()
	data, err := io.ReadAll(io.NewSectionReader(f, 0, 1<<20))
	if err != nil {
		t.Fatalf("reading the held hosts file: %v", err)
	}
	return string(data)
}

// A running container has the hosts file mounted, and a mount stays on the
// file it was given. Every update must therefore go into that same file,
// whether the content grows or shrinks.
func TestWriteHostsFileUpdatesTheSameFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shop")
	if err := writeHostsFile(path, map[string]string{"api": "10.143.211.146"}); err != nil {
		t.Fatalf("writeHostsFile: %v", err)
	}
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	for _, step := range []struct {
		name string
		ips  map[string]string
		want string
	}{
		{"a service is added", map[string]string{"api": "10.143.211.146", "worker": "10.143.211.147"},
			hostsLocalhostLine + "10.143.211.146\tapi\n10.143.211.147\tworker\n"},
		{"an address changes", map[string]string{"api": "10.143.211.148", "worker": "10.143.211.147"},
			hostsLocalhostLine + "10.143.211.148\tapi\n10.143.211.147\tworker\n"},
		{"a longer line replaces a shorter one", map[string]string{"api": "10.143.211.148", "inventory-sync": "10.143.211.149"},
			hostsLocalhostLine + "10.143.211.148\tapi\n10.143.211.149\tinventory-sync\n"},
		{"a service is removed", map[string]string{"inventory-sync": "10.143.211.149"},
			hostsLocalhostLine + "10.143.211.149\tinventory-sync\n"},
		{"the last service is removed", nil, hostsLocalhostLine},
		{"nothing changes", nil, hostsLocalhostLine},
		{"a service comes back", map[string]string{"api": "10.143.211.150"},
			hostsLocalhostLine + "10.143.211.150\tapi\n"},
	} {
		if err := writeHostsFile(path, step.ips); err != nil {
			t.Fatalf("%s: writeHostsFile: %v", step.name, err)
		}
		now, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if !os.SameFile(first, now) {
			t.Fatalf("%s: the hosts file was replaced; a running container keeps reading the old one", step.name)
		}
		if got := readHeldHostsFile(t, held); got != step.want {
			t.Fatalf("%s: a reader holding the file sees %q, want %q", step.name, got, step.want)
		}
		if got := now.Mode().Perm(); got != 0o644 {
			t.Fatalf("%s: hosts file mode = %o, want 644", step.name, got)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("the hosts directory holds %d entries, want only the hosts file", len(entries))
	}
}

// While the file is rewritten, a container that reads /etc/hosts must never
// find it empty or without its localhost line.
func TestWriteHostsFileIsNeverSeenEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shop")
	versions := []map[string]string{
		{"api": "10.143.211.146"},
		{"api": "10.143.211.146", "worker": "10.143.211.147", "inventory-sync": "10.143.211.148"},
		nil,
		{"worker": "10.143.211.149"},
		{"api": "10.143.211.150", "db": "10.143.211.151", "worker": "10.143.211.149"},
	}
	if err := writeHostsFile(path, versions[0]); err != nil {
		t.Fatalf("writeHostsFile: %v", err)
	}
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	stop := make(chan struct{})
	var readers sync.WaitGroup
	problems := make(chan string, 4)
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			buf := make([]byte, 64<<10)
			for {
				select {
				case <-stop:
					return
				default:
				}
				n, err := held.ReadAt(buf, 0)
				if err != nil && err != io.EOF {
					problems <- "read error: " + err.Error()
					return
				}
				if !strings.HasPrefix(string(buf[:n]), hostsLocalhostLine) {
					problems <- "a reader saw the file without its localhost line: " + strings.TrimSpace(string(buf[:n]))
					return
				}
			}
		}()
	}
	for i := 0; i < 5000; i++ {
		if err := writeHostsFile(path, versions[i%len(versions)]); err != nil {
			close(stop)
			readers.Wait()
			t.Fatalf("writeHostsFile: %v", err)
		}
	}
	last := map[string]string{"api": "10.143.211.152", "worker": "10.143.211.153"}
	if err := writeHostsFile(path, last); err != nil {
		t.Fatalf("writeHostsFile: %v", err)
	}
	close(stop)
	readers.Wait()
	select {
	case problem := <-problems:
		t.Fatal(problem)
	default:
	}
	want := hostsLocalhostLine + "10.143.211.152\tapi\n10.143.211.153\tworker\n"
	if got := readHeldHostsFile(t, held); got != want {
		t.Fatalf("the readers' file ends as %q, want %q", got, want)
	}
}

// Between the write and the cut that follows it, the file holds the new
// content and, where that is shorter than the old, only blank lines after it:
// nothing of an old line that a reader could take for an entry. The localhost
// line, the same in every version, is not written at all.
func TestHostsFileEditLeavesNoOldTail(t *testing.T) {
	versions := []map[string]string{
		nil,
		{"api": "10.143.211.146"},
		{"api": "10.143.211.148"},
		{"api": "10.143.211.146", "worker": "10.143.211.147"},
		{"worker": "10.143.211.147"},
		{"api": "10.143.211.146", "db": "10.143.211.149", "inventory-sync": "10.143.211.150", "worker": "10.143.211.147"},
	}
	for _, from := range versions {
		for _, to := range versions {
			old, content := hostsFileContent(from), hostsFileContent(to)
			offset, out := hostsFileEdit(old, content)

			written := append(append([]byte(nil), old[:offset]...), out...)
			if len(written) < len(content) || string(written[:len(content)]) != string(content) {
				t.Fatalf("%v -> %v: after the write the file starts %q, want %q", from, to, written, content)
			}
			if rest := written[len(content):]; strings.Trim(string(rest), "\n") != "" || len(written) < len(old) {
				t.Fatalf("%v -> %v: the write leaves %q of the old content behind the new", from, to, rest)
			}
			if offset < len(hostsLocalhostLine) {
				t.Fatalf("%v -> %v: the write starts at byte %d, inside the localhost line", from, to, offset)
			}
			if string(old) == string(content) && len(out) != 0 {
				t.Fatalf("%v: an unchanged file is written again", from)
			}
		}
	}
}

// A name or address that could add fields or lines to the file is left out.
func TestWriteHostsFileSkipsInvalidEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shop")
	err := writeHostsFile(path, map[string]string{
		"api":           "10.143.211.146",
		"two words":     "10.143.211.147",
		"tab\tseparate": "10.143.211.148",
		"line\nbreak":   "10.143.211.149",
		"":              "10.143.211.150",
		"db":            "not-an-address",
		"cache":         "10.143.211.151\n10.143.211.152\tapi",
		"queue":         "",
	})
	if err != nil {
		t.Fatalf("writeHostsFile: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), hostsLocalhostLine+"10.143.211.146\tapi\n"; got != want {
		t.Fatalf("hosts file = %q, want %q", got, want)
	}
}

// The file is written in place, so the path must be the agent's own regular
// file: writing through a link would change whatever the link leads to.
func TestWriteHostsFileRefusesALink(t *testing.T) {
	const secret = "not the agent's to change\n"
	for _, kind := range []string{"symbolic link", "hard link"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte(secret), 0o600); err != nil {
				t.Fatal(err)
			}
			hostsDir := filepath.Join(dir, "hosts")
			if err := os.Mkdir(hostsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(hostsDir, "shop")
			var err error
			if kind == "symbolic link" {
				err = os.Symlink(target, path)
			} else {
				err = os.Link(target, path)
			}
			if err != nil {
				t.Fatal(err)
			}

			if err := writeHostsFile(path, map[string]string{"api": "10.143.211.146"}); err == nil {
				t.Error("writeHostsFile accepted a link at the hosts path, want it refused")
			}
			data, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != secret {
				t.Fatalf("the file behind the link was changed to %q", data)
			}
		})
	}
}

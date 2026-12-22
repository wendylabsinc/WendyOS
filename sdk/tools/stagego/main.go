// Command stagego writes a local file proxy for the committed Wendy module.
// Run from the checkout root. The only stdout output is the version to pin.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/zip"
)

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func git(args ...string) []byte {
	cmd := exec.Command("git", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	check(err)
	return out
}

func main() {
	log.SetFlags(0)
	if len(os.Args) != 2 {
		log.Fatal("usage: go run ./sdk/tools/stagego NEW_DIRECTORY")
	}
	// CreateFromVCS expects the primary checkout even from a linked worktree.
	common := strings.TrimSpace(string(git("rev-parse", "--path-format=absolute", "--git-common-dir")))
	revision := strings.TrimSpace(string(git("rev-parse", "HEAD")))
	timestamp, err := time.Parse(time.RFC3339, strings.TrimSpace(string(git("show", "-s", "--format=%cI", revision))))
	check(err)
	mod := git("show", revision+":go.mod")
	path := modfile.ModulePath(mod)
	escaped, err := module.EscapePath(path)
	check(err)
	version := module.PseudoVersion("v0", "", timestamp.UTC(), revision[:12])
	info, err := json.Marshal(struct {
		Version string
		Time    time.Time
	}{version, timestamp.UTC()})
	check(err)

	dest := os.Args[1]
	check(os.Mkdir(dest, 0755))
	dir := filepath.Join(dest, escaped, "@v")
	check(os.MkdirAll(dir, 0755))
	stem := filepath.Join(dir, version)
	archive, err := os.Create(stem + ".zip")
	check(err)
	check(zip.CreateFromVCS(archive, module.Version{Path: path, Version: version}, filepath.Dir(common), revision, ""))
	check(archive.Close())
	check(os.WriteFile(stem+".mod", mod, 0644))
	check(os.WriteFile(stem+".info", info, 0644))
	check(os.WriteFile(filepath.Join(dir, "list"), []byte(version+"\n"), 0644))
	fmt.Println(version)
}

package dbusproxy

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// defaultAppUID runs apps whose image sets no USER.
const defaultAppUID = 65532

var (
	userDBDir    = "/run/userdb"
	nsswitchPath = "/etc/nsswitch.conf"
)

func accountExists(uid uint32) bool {
	_, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	return err == nil
}

// hostReadsUserDB reports whether the host resolves accounts through systemd,
// as WendyOS, Debian and Ubuntu do. It then reads the records in userDBDir.
func hostReadsUserDB() bool {
	data, err := os.ReadFile(nsswitchPath)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		database, sources, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(database) == "passwd" {
			return slices.Contains(strings.Fields(sources), "systemd")
		}
	}
	return false
}

// ensureClientAccount gives the default app UID a locked account until the
// next reboot. Nothing in /etc changes. See systemd's nss-systemd(8).
func ensureClientAccount(uid uint32) error {
	if uid != defaultAppUID || accountExists(uid) {
		return nil
	}
	if err := os.MkdirAll(userDBDir, 0o755); err != nil {
		return fmt.Errorf("creating the app account: %w", err)
	}
	for kind, record := range map[string]string{
		"user":  `{"userName":"wendy-app","uid":65532,"gid":65532,"realName":"Wendy apps","homeDirectory":"/","shell":"/usr/sbin/nologin","disposition":"system","locked":true}`,
		"group": `{"groupName":"wendy-app","gid":65532,"disposition":"system"}`,
	} {
		// systemd looks records up by name and by number.
		for _, name := range []string{"wendy-app", strconv.Itoa(defaultAppUID)} {
			if err := writeRecord(filepath.Join(userDBDir, name+"."+kind), record); err != nil {
				return fmt.Errorf("creating the app account: %w", err)
			}
		}
	}
	return nil
}

// writeRecord replaces path in one step, since dbus-daemon can read it anytime.
func writeRecord(path, record string) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".wendy-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.WriteString(record + "\n")
	if chmodErr := temp.Chmod(0o644); err == nil {
		err = chmodErr
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

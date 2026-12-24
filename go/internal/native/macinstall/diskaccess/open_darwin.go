//go:build darwin && !ios

// Package diskaccess requests a descriptor from macOS without elevating the app.
package diskaccess

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"

	"golang.org/x/sys/unix"
)

var wholeDisk = regexp.MustCompile("^/dev/rdisk[1-9][0-9]*$")

// Open requests non-truncating read/write access to one whole raw disk.
// The caller must check physical identity before and after this call. A
// device can disappear or be replaced while the authorization panel is up.
func Open(ctx context.Context, rawPath string) (*os.File, error) {
	if !wholeDisk.MatchString(rawPath) {
		return nil, errors.New("expected a whole external raw disk")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(pair[0])
	unix.CloseOnExec(pair[1])
	defer unix.Close(pair[0])
	child := os.NewFile(uintptr(pair[1]), "authorization channel")
	cmd := exec.CommandContext(ctx, "/usr/libexec/authopen", "-stdoutpipe", "-o", strconv.Itoa(unix.O_RDWR|unix.O_NOFOLLOW), rawPath)
	cmd.Stdout = child
	err = cmd.Start()
	child.Close()
	if err != nil {
		return nil, err
	}
	file, recvErr := receive(pair[0], rawPath)
	if err := cmd.Wait(); err != nil {
		if file != nil {
			file.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("macOS did not authorize access to %s: %w", rawPath, err)
	}
	if recvErr != nil {
		return nil, recvErr
	}
	info, err := file.Stat()
	current, statErr := os.Lstat(rawPath)
	if err != nil || statErr != nil || info.Mode()&os.ModeCharDevice == 0 || !os.SameFile(info, current) || ctx.Err() != nil {
		file.Close()
		return nil, errors.New("disk changed during authorization or access was cancelled")
	}
	return file, nil
}

func receive(socket int, name string) (*os.File, error) {
	data := make([]byte, unix.CmsgSpace(4*8))
	_, n, flags, _, err := unix.Recvmsg(socket, make([]byte, 1), data, 0)
	if err != nil {
		return nil, err
	}
	messages, err := unix.ParseSocketControlMessage(data[:n])
	if err != nil {
		return nil, err
	}
	var fds []int
	for _, m := range messages {
		rights, err := unix.ParseUnixRights(&m)
		if err != nil {
			continue
		}
		for _, fd := range rights {
			unix.CloseOnExec(fd)
		}
		fds = append(fds, rights...)
	}
	if len(fds) != 1 || flags&unix.MSG_CTRUNC != 0 {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return nil, errors.New("expected one authorized disk descriptor")
	}
	return os.NewFile(uintptr(fds[0]), name), nil
}

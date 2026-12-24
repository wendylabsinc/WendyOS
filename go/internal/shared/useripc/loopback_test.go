package useripc

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMobileLoopbackLongPathAndMutualAuthentication(t *testing.T) {
	directory := filepath.Join(t.TempDir(), strings.Repeat("long-app-group-path-", 8))
	if err := EnsureDirectory(directory); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "broker.sock")
	listener, err := listenLoopback(path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.SetDeadline(time.Now().Add(time.Second))
			io.Copy(conn, conn)
			conn.Close()
		}
	}()
	defer func() { listener.Close(); <-done }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := dialLoopback(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Write([]byte("mesh")); err != nil {
		t.Fatal(err)
	}
	var reply [4]byte
	if _, err = io.ReadFull(client, reply[:]); err != nil || string(reply[:]) != "mesh" {
		t.Fatal("authenticated IPC", err)
	}
	client.Close()
	identity, err := identityFiles.read(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := identity.tlsConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Certificates = nil
	untrusted, err := (&tls.Dialer{Config: cfg}).DialContext(ctx, "tcp4", identity.Address)
	if err == nil {
		defer untrusted.Close()
		untrusted.SetDeadline(time.Now().Add(time.Second))
		untrusted.Write([]byte("bad"))
		if _, err = untrusted.Read(reply[:]); err == nil {
			t.Fatal("IPC accepted a caller without the shared identity")
		}
	}
	otherPath := filepath.Join(directory, "other.sock")
	other, err := listenLoopback(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	wrong, err := identityFiles.read(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	wrong.Address = identity.Address
	if err := identityFiles.publish(otherPath, wrong); err != nil {
		t.Fatal(err)
	}
	if conn, err := dialLoopback(ctx, otherPath); err == nil {
		conn.Close()
		t.Fatal("IPC accepted a different server identity")
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("closed listener retained credential file")
	}
	if conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", identity.Address); err == nil {
		conn.Close()
		t.Fatal("closed listener still accepts")
	}
}

func TestLoopbackIdentityProtection(t *testing.T) {
	original := filepath.Join(t.TempDir(), "broker.sock")
	moved := filepath.Join(t.TempDir(), "broker.sock")
	other := filepath.Join(t.TempDir(), "other.sock")
	identity := loopbackIdentity{Address: "127.0.0.1:12345", Certificate: []byte("certificate"), Key: []byte("private")}
	sealed := []byte("opaque")
	unavailable := errors.New("credential store unavailable")
	var stored []byte
	files := loopbackFiles{
		seal: func(purpose string, data []byte) ([]byte, error) {
			if purpose != "useripc/broker.sock" {
				t.Fatalf("unexpected purpose %q", purpose)
			}
			stored = bytes.Clone(data)
			return sealed, nil
		},
		open: func(purpose string, data []byte) ([]byte, error) {
			if purpose != "useripc/broker.sock" || !bytes.Equal(sealed, data) {
				return nil, unavailable
			}
			return bytes.Clone(stored), nil
		},
	}
	if err := files.publish(original, identity); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(original); err != nil || !bytes.Equal(data, sealed) {
		t.Fatalf("expected a protected file, read error %v", err)
	}
	if err := os.Rename(original, moved); err != nil {
		t.Fatal(err)
	}
	if value, err := files.read(moved); err != nil || !bytes.Equal(value.Key, identity.Key) {
		t.Fatalf("could not read after container relocation: %v", err)
	}
	if err := os.WriteFile(other, sealed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := files.read(other); !errors.Is(err, unavailable) {
		t.Fatalf("different socket: %v", err)
	}
	if err := os.WriteFile(moved, stored, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := files.read(moved); !errors.Is(err, unavailable) {
		t.Fatalf("plaintext: %v", err)
	}
	files.seal = func(string, []byte) ([]byte, error) { return nil, unavailable }
	if err := files.publish(other, identity); !errors.Is(err, unavailable) {
		t.Fatalf("locked: %v", err)
	}
	if data, err := os.ReadFile(other); err != nil || !bytes.Equal(data, sealed) {
		t.Fatal("failed write replaced existing file")
	}
}

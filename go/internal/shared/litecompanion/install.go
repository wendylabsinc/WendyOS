//go:build darwin || linux || windows

package litecompanion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
)

type Note func(string, ...any)
type Wait func(discovery.SerialPortInfo) (discovery.SerialPortInfo, error)

// Download materializes the image only if the running firmware differs.
// The caller owns the file until the last retry has finished.
type Download struct {
	BuildID string
	File    func(context.Context) (string, error)
}

type Client interface {
	HostedCompanionBuildID(context.Context) (string, error)
	PushHostedCompanion(context.Context, string, func(written, total uint32)) error
}

var errOTA = errors.New("applying companion OTA")

// WriteImage writes a companion image to a temporary file, the file
// that PushHostedCompanion sends.
func WriteImage(data []byte) (string, error) {
	file, err := os.CreateTemp("", "wendy-companion-*.bin")
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		os.Remove(file.Name())
		return "", fmt.Errorf("writing the companion firmware: %w", err)
	}
	return file.Name(), nil
}

// Install updates the ESP-Hosted companion of the P4 at port to
// the image of download (the catalog's, or a local build's), unless the
// companion already runs that build.
func Install(ctx context.Context, port discovery.SerialPortInfo, wait Wait, download Download, note Note) (discovery.SerialPortInfo, error) {

	open := func(port discovery.SerialPortInfo) (discovery.SerialPortInfo, *liteclient.WendyLiteClient, error) {
		ready, err := wait(port)
		if err != nil {
			return ready, nil, err
		}
		client := liteclient.NewWendyLiteClient()
		connectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := client.ConnectToSerialContext(connectCtx, ready.Port); err != nil {
			client.Close()
			return ready, nil, err
		}
		return ready, client, nil
	}

	note("Checking the ESP-Hosted companion firmware...")
	port, client, err := open(port)
	if err != nil {
		return port, err
	}
	defer func() { client.Close() }()
	identity, err := client.GetDeviceIdentity(5 * time.Second)
	if err != nil {
		return port, fmt.Errorf("identifying companion host: %w", err)
	}
	if identity.ID == "" {
		return port, fmt.Errorf("companion host returned an empty device identity")
	}

	const attempts = 2
	for attempt := 1; attempt <= attempts; attempt++ {
		updateCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		updated, updateErr := Update(updateCtx, note, client, download)
		cancel()
		if !updated && !errors.Is(updateErr, errOTA) {
			return port, updateErr
		}
		if err := ctx.Err(); err != nil {
			return port, err
		}
		if updateErr != nil && attempt < attempts {
			note("Companion transfer failed. Restarting the P4 and checking before retrying...")
		}

		// Legacy Hosted schedules a reboot five seconds after End. Allow it
		// time to switch slots even if the last USB reply was lost.
		select {
		case <-time.After(6 * time.Second):
		case <-ctx.Done():
			return port, ctx.Err()
		}
		if err := client.ResetTargetDevice(true, 0); err != nil {
			return port, errors.Join(updateErr, fmt.Errorf("restarting the P4 after companion transfer: %w", err))
		}
		client.WaitReboot(ctx)
		if err := client.Close(); err != nil {
			return port, errors.Join(updateErr, err)
		}

		ready, verified, err := open(port)
		if err != nil {
			return ready, errors.Join(updateErr, err)
		}
		port, client = ready, verified
		rebootedIdentity, err := client.GetDeviceIdentity(5 * time.Second)
		if err != nil {
			return port, errors.Join(updateErr, fmt.Errorf("identifying rebooted companion host: %w", err))
		}
		if rebootedIdentity.ID != identity.ID {
			return port, errors.Join(updateErr, fmt.Errorf("reconnected to device %q, expected companion host %q", rebootedIdentity.ID, identity.ID))
		}
		buildID, err := ReadBuildID(ctx, client)
		if err != nil {
			return port, errors.Join(updateErr, fmt.Errorf("reading updated companion build ID: %w", err))
		}
		if buildID == download.BuildID {
			note("ESP-Hosted companion firmware updated to %s.", buildID)
			return port, nil
		}
		if updated || attempt == attempts {
			return port, errors.Join(updateErr, fmt.Errorf("companion booted build %q, expected %q", buildID, download.BuildID))
		}
	}
	return port, nil
}

func Update(ctx context.Context, note Note, client Client, download Download) (bool, error) {

	buildID, err := ReadBuildID(ctx, client)
	if err != nil {
		return false, fmt.Errorf("reading companion build ID over USB: %w", err)
	}
	if buildID == download.BuildID {
		note("ESP-Hosted companion firmware already matches %s.", buildID)
		return false, nil
	}

	note("Updating the ESP-Hosted companion to %s...", download.BuildID)
	path, err := download.File(ctx)
	if err != nil {
		return false, err
	}
	if err := client.PushHostedCompanion(ctx, path, nil); err != nil {
		return false, fmt.Errorf("%w: %w", errOTA, err)
	}
	return true, nil
}

func ReadBuildID(ctx context.Context, client Client) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		queryCtx, finishQuery := context.WithTimeout(ctx, 8*time.Second)
		id, err := client.HostedCompanionBuildID(queryCtx)
		finishQuery()
		if !errors.Is(err, liteclient.ErrHostedCompanionUnavailable) && !errors.Is(err, context.DeadlineExceeded) {
			return id, err
		}
		// WendyCom may be ready before ESP-Hosted, and a status reply can
		// be lost during radio startup. Retrying this query is read-only.
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return "", fmt.Errorf("%w: %w", err, ctx.Err())
		}
	}
}

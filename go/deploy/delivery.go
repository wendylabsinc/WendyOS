package deploy

import (
	"context"
	"errors"
	"time"
)

// Delivery selects one delivery method for a single locally built image.
// Operations borrow the caller's connection and run synchronously.
type Delivery struct {
	// RegistryOnly describes agents without content-addressed delivery.
	// CreateOnly must not start a container. A recorded release must create a
	// new container so its release label can't be lost to reuse.
	RegistryOnly, CreateOnly, RecordRelease, DisableChunks bool

	// Reuse returns handled=true after verifying an existing container. Once
	// handled, even a subsequent lifecycle error is final.
	Reuse func(context.Context) (handled bool, err error)
	// Prepare runs host and device preflight only if a build is required.
	Prepare func(ctx context.Context, chunked bool) error
	// Chunks reports started once the agent acknowledged startup, even when
	// following output or waiting for readiness subsequently failed.
	Chunks func(ctx context.Context) (started bool, err error)
	// Fallback returns nil to allow one registry push after a failed transfer.
	// A nil callback forbids fallback. This is where caller-specific policy
	// (transport restrictions, build failures and operator approval) belongs.
	Fallback func(ctx context.Context, cause error, elapsed time.Duration) error
	Registry func(context.Context) error
}

// Deliver avoids rebuilding a verified deployment and never retries a
// cancelled operation or one that has already started an application.
func (d Delivery) Deliver(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	canStart := !d.RegistryOnly && !d.CreateOnly
	if canStart && !d.RecordRelease && d.Reuse != nil {
		handled, err := d.Reuse(ctx)
		if handled || err != nil {
			return err
		}
	}
	chunked := canStart && !d.DisableChunks && d.Chunks != nil
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.Prepare != nil {
		if err := d.Prepare(ctx, chunked); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if chunked {
		began := time.Now()
		started, err := d.Chunks(ctx)
		if err == nil || started || ctx.Err() != nil || d.Fallback == nil || d.Registry == nil {
			return err
		}
		if err := d.Fallback(ctx, err, time.Since(began)); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.Registry == nil {
		return errors.New("registry delivery is unavailable")
	}
	return d.Registry(ctx)
}

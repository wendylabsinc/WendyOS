package replicastore

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/servicejournal"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
)

// Host guards need not serialize readers with replication. Admission owns the
// journal before entering source authority, so a snapshot must acquire its
// source-authority batch in that same order.
func TestReadBatchDoesNotDeadlockConcurrentRecordAdmission(t *testing.T) {
	f := newFixture(t)
	f.lease(t)
	if _, err := f.syncService(t).SyncPeer(context.Background(), deviceA); err != nil {
		t.Fatal(err)
	}
	raw := f.publish(t)
	item := latestRecord(t, f)
	type operationTag struct{}
	admissionAtSchema, releaseAdmission, snapshotEntered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var schemaOnce, snapshotOnce sync.Once
	originalSchema := f.b.store.cfg.AdmitSchema
	f.b.store.cfg.AdmitSchema = func(ctx context.Context, v serviceorigin.VerifiedRecord) error {
		if ctx.Value(operationTag{}) == "admit" {
			schemaOnce.Do(func() { close(admissionAtSchema); <-releaseAdmission })
		}
		return originalSchema(ctx, v)
	}
	f.b.store.cfg.Guard = func(ctx context.Context, run func() error) error {
		if ctx.Value(operationTag{}) == "snapshot" {
			snapshotOnce.Do(func() { close(snapshotEntered) })
		}
		return run()
	}
	admitted := make(chan error, 1)
	go func() {
		admitted <- f.b.store.Admit(context.WithValue(context.Background(), operationTag{}, "admit"), item, func(context.Context) error { return nil })
	}()
	select {
	case <-admissionAtSchema:
	case <-time.After(3 * time.Second):
		t.Fatal("admission never reached its locked schema check")
	}
	type result struct {
		values []servicejournal.RecordExport
		err    error
	}
	read := make(chan result, 1)
	go func() {
		values, err := f.b.store.Snapshot(context.WithValue(context.Background(), operationTag{}, "snapshot"))
		read <- result{values, err}
	}()
	<-snapshotEntered
	// Give the competing read a scheduling opportunity to wait at the journal
	// boundary while admission still owns it. A reversed gate order deadlocks
	// when admission resumes its next authority check.
	time.Sleep(20 * time.Millisecond)
	close(releaseAdmission)
	select {
	case err := <-admitted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("admission blocked behind snapshot's authority gate")
	}
	select {
	case got := <-read:
		if got.err != nil || len(got.values) != 1 || !bytes.Equal(got.values[0].Envelope, raw) {
			t.Fatalf("snapshot lost original: %+v %v", got.values, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("snapshot did not resume after admission")
	}
}

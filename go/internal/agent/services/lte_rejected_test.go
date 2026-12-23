package services

import (
	"context"
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/ltemodempb"
)

// FACTORY_PASSWORD_REJECTED (#244 6973e50) is accepted before learning and
// with a rotation pending, changes nothing but the status (and so owes a
// report), and is reported as LTE_MODEM_STATE_FACTORY_PASSWORD_REJECTED
// with the last confirmed credential, if any. The generation fence holds.
func TestLTEFactoryPasswordRejected(t *testing.T) {
	dir := t.TempDir()
	lte, r := lteTestReporter(t, dir, &lteFakeCloud{})
	s := lteEnroll(t, dir, lteDeviceA, lte, r)
	ctx := context.Background()
	reject := func(gen uint32) error {
		_, err := lte.ReportState(ctx, &ltemodempb.ReportStateRequest{IntentId: lteIntent, ModemGeneration: gen,
			State: ltemodempb.LteReportedState_LTE_REPORTED_STATE_FACTORY_PASSWORD_REJECTED})
		return err
	}
	onlyStatus := func(before LTEState) {
		t.Helper()
		after := s.State()
		if after.ModemState != LTEModemFactoryPasswordRejected || !after.Owed || after.Changes != before.Changes+1 {
			t.Fatalf("status %v owed %v changes %d->%d", after.ModemState, after.Owed, before.Changes, after.Changes)
		}
		before.ModemState, before.Owed, before.Changes = after.ModemState, after.Owed, after.Changes
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("more than the status changed:\n%+v\n%+v", before, after)
		}
	}
	report := func() *cloudpbv2.LteModemReport {
		t.Helper()
		basis, st, ok := s.NextReport()
		if !ok {
			t.Fatal("no report owed")
		}
		payload, err := r.build(s, basis, st)
		if err != nil {
			t.Fatal(err)
		}
		var rep cloudpbv2.LteModemReport
		if err := proto.Unmarshal(payload, &rep); err != nil {
			t.Fatal(err)
		}
		return &rep
	}

	// Before learning.
	before := s.State()
	if err := reject(0); err != nil {
		t.Fatal(err)
	}
	onlyStatus(before)
	if rep := report(); rep.GetState() != cloudpbv2.LteModemState_LTE_MODEM_STATE_FACTORY_PASSWORD_REJECTED ||
		rep.GetCredential() != nil || rep.GetInventory() != nil || rep.GetObservedAt() == nil {
		t.Fatalf("report before learning: %v", rep)
	}

	// Learned, one rotation committed, the next pending: all kept.
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r1", []byte("P1"), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRotation(t.Context(), lteIntent, 1, "r1", true, []byte("A")); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r2", []byte("P2"), nil); err != nil {
		t.Fatal(err)
	}
	if err := reject(0); err == nil {
		t.Fatal("a stale generation was accepted")
	}
	before = s.State()
	if err := reject(1); err != nil {
		t.Fatal(err)
	}
	onlyStatus(before)
	if s.State().Pending == nil || string(s.State().Rotated) != "P1" || !s.State().Finished["r1"] {
		t.Fatal("rotation state lost")
	}
}

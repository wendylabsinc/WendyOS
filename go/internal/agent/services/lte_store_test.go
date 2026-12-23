package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"go.uber.org/zap"
)

// Synthetic values only.
const (
	ltePrincipal   = "spiffe://wendy.sh/tenant/11111111-1111-1111-1111-111111111111/device/d1"
	lteIntent      = "0f8b6c1e-4d2a-4e7b-9c3f-1a2b3c4d5e6f"
	lteOther       = "a1b2c3d4-0000-4000-8000-000000000000"
	lteFactoryName = "LTE_FACTORY_PASSWORD"
	lteFactory     = "SYNTHETIC-FACTORY"
	lteNext        = "SYNTHETIC-ROTATED"
)

var lteFactoryRef = &cloudpbv2.SecretRef{Name: lteFactoryName, Version: 1}
var lteGrant = &cloudpbv2.DeviceSecretWriteGrant{AppId: "wendy-lte-service", Name: "LTE_ROTATED_PASSWORD"}

func lteTestStore(t *testing.T, dir string) *LTEStore {
	t.Helper()
	if _, err := loadOrCreateDeviceEncryptionKey(zap.NewNop(), dir, ltePrincipal); err != nil {
		t.Fatal(err)
	}
	return lteReopen(t, dir)
}

func lteReopen(t *testing.T, dir string) *LTEStore {
	t.Helper()
	s, err := OpenLTEStore(dir, ltePrincipal)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// lteBound is a store with intent revision 1 applied.
func lteBound(t *testing.T, dir string) *LTEStore {
	t.Helper()
	s := lteTestStore(t, dir)
	if _, err := s.ApplyIntent(lteIntent, 1, lteFactoryRef, lteGrant, []byte("readers-1"), false); err != nil {
		t.Fatal(err)
	}
	return s
}

func assertNoPlaintext(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, lteCredentialsFile)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("store mode %v", info.Mode())
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("SYNTHETIC")) || bytes.Contains(raw, []byte("readers-")) {
		t.Fatal("store holds plaintext")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}
}

func TestLTEStoreOpensOnlyWithThisEnrollmentsKey(t *testing.T) {
	dir := t.TempDir()
	lteBound(t, dir)
	assertNoPlaintext(t, dir)
	sealed, _ := os.ReadFile(filepath.Join(dir, lteCredentialsFile))

	// A new enrollment's key (same file, new principal) does not open it.
	other := "spiffe://wendy.sh/tenant/11111111-1111-1111-1111-111111111111/device/d2"
	if _, err := loadOrCreateDeviceEncryptionKey(zap.NewNop(), dir, other); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLTEStore(dir, other); err == nil {
		t.Fatal("another enrollment opened the store")
	}
	if _, err := OpenLTEStore(dir, ltePrincipal); err == nil {
		t.Fatal("opened with the replaced key")
	}

	// Another device's or a tampered store does not open.
	dir2 := t.TempDir()
	lteTestStore(t, dir2)
	if err := os.WriteFile(filepath.Join(dir2, lteCredentialsFile), sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLTEStore(dir2, ltePrincipal); err == nil {
		t.Fatal("another key's store opened")
	}

	// No key, no store: the store never creates one.
	if _, err := OpenLTEStore(t.TempDir(), ltePrincipal); err == nil {
		t.Fatal("opened without an enrollment key")
	}
}

// lteStep is one step of a rotation scenario, after the draft contract's
// conformance/lte rotation vectors (service-protos WDY-4690, unmerged).
type lteStep struct {
	op         string // learn, begin, commit, abandon, restart, factory, mismatch, replace, remove
	gen        uint32
	modem, id  string // learn: modem; begin/finish: rotation id
	pw         string
	replace    bool
	login      string // finish: the modem the fresh login reached; default the learned one
	want       error
	wantState  bool
	wantGen    uint32
	learned    string
	pending    string
	rotated    string
	rotatedGen uint32
}

func ok(op string, gen uint32) lteStep { return lteStep{op: op, gen: gen} }

func (s lteStep) with(f func(*lteStep)) lteStep { f(&s); return s }

func learn(gen uint32, modem string, replace bool) lteStep {
	return lteStep{op: "learn", gen: gen, modem: modem, replace: replace}
}
func begin(gen uint32, id, pw string) lteStep { return lteStep{op: "begin", gen: gen, id: id, pw: pw} }
func finish(op string, gen uint32, id string) lteStep {
	return lteStep{op: op, gen: gen, id: id}
}
func want(err error) func(*lteStep) { return func(s *lteStep) { s.want = err } }
func state(gen uint32, learned, pending, rotated string, rotatedGen uint32) func(*lteStep) {
	return func(s *lteStep) {
		s.wantState, s.wantGen, s.learned, s.pending, s.rotated, s.rotatedGen = true, gen, learned, pending, rotated, rotatedGen
	}
}

func TestLTEStoreRotationVectors(t *testing.T) {
	stateOnly := func(op string, st func(*lteStep)) lteStep { return lteStep{op: op}.with(st) }
	for _, v := range []struct {
		name  string
		steps []lteStep
	}{
		{"rotate", []lteStep{
			learn(0, "A", false).with(state(1, "A", "", "", 0)),
			begin(1, "r1", "P1"),
			finish("commit", 1, "r1").with(state(1, "A", "", "P1", 1)),
		}},
		{"begin-refused-while-pending-unresolved", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"),
			begin(1, "r2", "P2").with(want(ErrLTEPrecondition)),
			stateOnly("check", state(1, "A", "r1", "", 0)),
		}},
		{"begin-retry", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), begin(1, "r1", "P1"),
			begin(1, "r1", "P2").with(want(ErrLTEInvalid)),
			stateOnly("check", state(1, "A", "r1", "", 0)),
		}},
		{"stale-finish-cannot-confirm-later-rotation", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("abandon", 1, "r1"), begin(1, "r2", "P2"),
			finish("commit", 1, "r1").with(want(ErrLTEPrecondition)),
			finish("abandon", 1, "r1"),
			stateOnly("check", state(1, "A", "r2", "", 0)),
			finish("commit", 1, "r2").with(state(1, "A", "", "P2", 1)),
		}},
		// A finished rotation never begins again in its modem generation,
		// after later rotations and restarts, whichever way either finished.
		{"finished-never-reopens-after-abandon-abandon", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("abandon", 1, "r1"),
			begin(1, "r2", "P2"), finish("abandon", 1, "r2"),
			begin(1, "r1", "P9").with(want(ErrLTEInvalid)),
			ok("restart", 0),
			begin(1, "r1", "P1").with(want(ErrLTEInvalid)),
			begin(1, "r2", "P9").with(want(ErrLTEInvalid)),
			finish("commit", 1, "r1").with(want(ErrLTEPrecondition)),
			// Only the last finished rotation is a retry.
			finish("abandon", 1, "r1").with(want(ErrLTEPrecondition)),
			finish("abandon", 1, "r2").with(state(1, "A", "", "", 0)),
		}},
		{"finished-never-reopens-after-abandon-commit", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("abandon", 1, "r1"),
			begin(1, "r2", "P2"), finish("commit", 1, "r2"),
			begin(1, "r1", "P9").with(want(ErrLTEInvalid)),
			ok("restart", 0),
			begin(1, "r1", "P1").with(want(ErrLTEInvalid)),
			begin(1, "r2", "P9").with(want(ErrLTEInvalid)),
			finish("commit", 1, "r1").with(want(ErrLTEPrecondition)),
			finish("abandon", 1, "r2").with(want(ErrLTEPrecondition)),
			finish("commit", 1, "r2").with(state(1, "A", "", "P2", 1)),
		}},
		{"finished-never-reopens-after-commit-commit", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("commit", 1, "r1"),
			begin(1, "r2", "P2"), finish("commit", 1, "r2"),
			ok("restart", 0),
			begin(1, "r1", "P9").with(want(ErrLTEInvalid)),
			stateOnly("check", state(1, "A", "", "P2", 1)),
		}},
		{"finish-retry", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("commit", 1, "r1"),
			finish("commit", 1, "r1").with(state(1, "A", "", "P1", 1)),
		}},
		{"finish-needs-a-login-to-the-learned-modem", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"),
			finish("commit", 1, "r1").with(func(s *lteStep) { s.login = "B"; s.want = ErrLTEPrecondition }),
			stateOnly("check", state(1, "A", "r1", "", 0)),
		}},
		{"restart-keeps-pending", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"),
			stateOnly("restart", state(1, "A", "r1", "", 0)),
			finish("commit", 1, "r1").with(state(1, "A", "", "P1", 1)),
		}},
		{"modem-changed-before-finish-then-back", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"),
			ok("restart", 0), ok("mismatch", 1),
			stateOnly("check", state(1, "A", "r1", "", 0)),
			finish("commit", 1, "r1").with(state(1, "A", "", "P1", 1)),
		}},
		{"automatic-replacement-fences-pending", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("commit", 1, "r1"), begin(1, "r2", "P2"),
			stateOnly("restart", state(1, "A", "r2", "P1", 1)),
			learn(1, "B", true).with(state(2, "B", "", "P1", 1)),
			finish("commit", 1, "r2").with(want(ErrLTEPrecondition)),
			learn(2, "B", true).with(want(ErrLTEPrecondition)),
			begin(2, "r3", "P3").with(state(2, "B", "r3", "P1", 1)),
		}},
		{"explicit-replacement", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("commit", 1, "r1"),
			stateOnly("replace", state(2, "", "", "P1", 1)),
			begin(2, "r2", "P2").with(want(ErrLTEPrecondition)),
			learn(1, "B", false).with(want(ErrLTEPrecondition)),
			learn(2, "B", false).with(state(2, "B", "", "P1", 1)),
			begin(2, "r2", "P2").with(state(2, "B", "r2", "P1", 1)),
		}},
		{"learn-twice-refused", []lteStep{
			learn(0, "A", false),
			learn(1, "B", false).with(want(ErrLTEPrecondition)),
			learn(1, "A", true).with(want(ErrLTEPrecondition)),
		}},
		{"factory-reset-keeps-last-confirmed", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"), finish("commit", 1, "r1"), begin(1, "r2", "P2"),
			ok("factory", 1).with(want(ErrLTEPrecondition)),
			stateOnly("check", state(1, "A", "r2", "P1", 1)),
			finish("abandon", 1, "r2"),
			ok("factory", 1).with(state(1, "A", "", "P1", 1)),
		}},
		{"rotation-password-distinct", []lteStep{
			learn(0, "A", false),
			begin(1, "r1", lteFactory).with(want(ErrLTEInvalid)),
			begin(1, "r1", "P1"), finish("commit", 1, "r1"),
			begin(1, "r2", "P1").with(want(ErrLTEInvalid)),
			stateOnly("check", state(1, "A", "", "P1", 1)),
		}},
		{"removal-drops-everything", []lteStep{
			learn(0, "A", false), begin(1, "r1", "P1"),
			stateOnly("remove", state(0, "", "", "", 0)),
			finish("commit", 1, "r1").with(want(ErrLTEPrecondition)),
			learn(0, "A", false).with(want(ErrLTEPrecondition)),
		}},
	} {
		t.Run(v.name, func(t *testing.T) {
			dir := t.TempDir()
			s := lteBound(t, dir)
			for i, step := range v.steps {
				var err error
				switch step.op {
				case "learn":
					_, err = s.LearnModem(t.Context(), lteIntent, step.gen, []byte(step.modem), step.replace, nil)
				case "begin":
					err = s.BeginRotation(t.Context(), lteIntent, step.gen, step.id, []byte(step.pw), map[string][]byte{lteFactoryName: []byte(lteFactory)})
				case "commit", "abandon":
					login := []byte(step.login)
					if step.login == "" {
						login = s.State().Modem
					}
					err = s.FinishRotation(t.Context(), lteIntent, step.gen, step.id, step.op == "commit", login)
				case "factory":
					err = s.ReportState(t.Context(), lteIntent, step.gen, LTEModemFactory, nil)
				case "mismatch":
					err = s.ReportState(t.Context(), lteIntent, step.gen, LTEModemMismatch, nil)
				case "replace":
					_, err = s.ApplyIntent(lteIntent, s.State().Revision+1, nil, lteGrant, []byte("readers-1"), true)
				case "remove":
					err = s.Remove(lteIntent)
				case "restart":
					s = lteReopen(t, dir)
				}
				if !errors.Is(err, step.want) || (err != nil) != (step.want != nil) {
					t.Fatalf("step %d %s: err %v, want %v", i, step.op, err, step.want)
				}
				if !step.wantState {
					continue
				}
				c := lteReopen(t, dir).State() // what a restart would see
				pending := ""
				if c.Pending != nil {
					pending = c.Pending.RotationID
				}
				if c.ModemGen != step.wantGen || string(c.Modem) != step.learned || pending != step.pending ||
					string(c.Rotated) != step.rotated || c.RotatedModemGen != step.rotatedGen {
					t.Fatalf("step %d %s: gen=%d learned=%q pending=%q rotated=%q/%d, want %d %q %q %q/%d", i, step.op,
						c.ModemGen, c.Modem, pending, c.Rotated, c.RotatedModemGen,
						step.wantGen, step.learned, step.pending, step.rotated, step.rotatedGen)
				}
			}
			assertNoPlaintext(t, dir)
		})
	}
}

// After the draft contract's modem_selection_vectors.
func TestLTEStoreAttempts(t *testing.T) {
	for _, v := range []struct {
		name                        string
		learned                     string
		gen, rotatedGen, pendingGen uint32
		found                       string
		auto                        bool
		want                        []string
	}{
		{"first-discovery", "", 0, 0, 0, "A", false, []string{"factory"}},
		{"same-modem-rotated", "A", 1, 1, 0, "A", false, []string{"rotated", "factory"}},
		{"same-modem-mid-rotation", "A", 1, 1, 1, "A", false, []string{"rotated", "pending", "factory"}},
		{"different-modem-no-auto", "A", 1, 1, 1, "B", false, nil},
		{"different-modem-auto", "A", 1, 1, 1, "B", true, []string{"factory"}},
		{"unidentified-modem-no-auto", "A", 1, 1, 0, "", false, nil},
		{"unidentified-modem-auto", "A", 1, 1, 0, "", true, []string{"factory"}},
		{"after-explicit-replacement-old-modem", "", 2, 1, 0, "A", false, []string{"factory"}},
		{"after-replacement-old-password-withheld", "B", 2, 1, 0, "B", false, []string{"factory"}},
		{"after-replacement-old-modem-back", "B", 2, 1, 0, "A", false, nil},
	} {
		t.Run(v.name, func(t *testing.T) {
			s := &LTEStore{state: LTEState{IntentID: lteIntent, Factory: lteFactoryRef, ModemGen: v.gen}}
			if v.learned != "" {
				s.state.Modem = []byte(v.learned)
			}
			if v.rotatedGen != 0 {
				s.state.Rotated, s.state.RotatedModemGen = []byte("P0"), v.rotatedGen
			}
			if v.pendingGen != 0 {
				s.state.Pending = &LTEPending{RotationID: "r", Password: []byte("P1"), ModemGen: v.pendingGen}
			}
			if got := s.Attempts([]byte(v.found), v.auto); !slices.Equal(got, v.want) {
				t.Fatalf("attempts %v, want %v", got, v.want)
			}
		})
	}
}

// After the draft contract's device_intent_vectors (reader bounds are the
// caller's: it parses the readers).
func TestLTEStoreIntentVectors(t *testing.T) {
	type step struct {
		op, intent string
		revision   int32
		factory    string // opens, none, fails
		replace    bool
		want       error
		duplicate  bool
	}
	apply := func(intent string, rev int32, factory string, want error) step {
		return step{op: "apply", intent: intent, revision: rev, factory: factory, want: want}
	}
	for _, v := range []struct {
		name  string
		steps []step
	}{
		{"readers-only-revision", []step{apply(lteIntent, 1, "opens", nil), apply(lteIntent, 2, "none", nil)}},
		{"first-revision-expired-readers-only-refused-then-recovered", []step{
			apply(lteIntent, 2, "none", ErrLTEUnwrap), apply(lteIntent, 3, "opens", nil), apply(lteIntent, 4, "none", nil)}},
		{"factory-did-not-open-then-recovered", []step{
			apply(lteIntent, 1, "fails", ErrLTEUnwrap), apply(lteIntent, 2, "none", ErrLTEUnwrap), apply(lteIntent, 3, "opens", nil)}},
		{"equal-revision-duplicate-lower-stale", []step{
			apply(lteIntent, 1, "opens", nil), apply(lteIntent, 2, "none", nil),
			{op: "apply", intent: lteIntent, revision: 2, factory: "none", duplicate: true},
			apply(lteIntent, 1, "opens", ErrLTEStale)}},
		{"other-intent-while-current", []step{apply(lteIntent, 1, "opens", nil), apply(lteOther, 1, "opens", ErrLTETarget)}},
		{"removed-intent-never-again", []step{
			apply(lteIntent, 1, "opens", nil), {op: "remove", intent: lteIntent},
			apply(lteIntent, 2, "opens", ErrLTEStale), apply(lteOther, 1, "opens", nil)}},
		// lte.proto: replace_modem is refused on revision 1 only; a binding
		// whose revision 1 expired may start at a later revision that
		// carries the factory password, replace_modem set or not.
		{"replace-refused-on-revision-1", []step{
			{op: "apply", intent: lteIntent, revision: 1, factory: "opens", replace: true, want: ErrLTEInvalid},
			apply(lteIntent, 1, "opens", nil)}},
		{"first-revision-expired-start-at-2-with-replace", []step{
			{op: "apply", intent: lteIntent, revision: 2, factory: "none", replace: true, want: ErrLTEUnwrap},
			{op: "apply", intent: lteIntent, revision: 2, factory: "opens", replace: true},
			{op: "apply", intent: lteIntent, revision: 3, factory: "none", replace: true}}},
		{"removal-of-unknown-intent-recorded", []step{{op: "remove", intent: lteOther}, apply(lteOther, 1, "opens", ErrLTEStale)}},
	} {
		t.Run(v.name, func(t *testing.T) {
			dir := t.TempDir()
			s := lteTestStore(t, dir)
			for i, st := range v.steps {
				var err error
				var dup bool
				if st.op == "remove" {
					err = s.Remove(st.intent)
				} else {
					factory := map[string]*cloudpbv2.SecretRef{"opens": lteFactoryRef, "fails": {Name: lteFactoryName}}[st.factory]
					dup, err = s.ApplyIntent(st.intent, st.revision, factory, lteGrant, []byte("readers"), st.replace)
				}
				if !errors.Is(err, st.want) || (err != nil) != (st.want != nil) || dup != st.duplicate {
					t.Fatalf("step %d: err %v dup %v, want %v %v", i, err, dup, st.want, st.duplicate)
				}
				s = lteReopen(t, dir)
			}
		})
	}
}

func lteQueue(t *testing.T, s *LTEStore, payload string) LTEReportBasis {
	t.Helper()
	b, _, owed := s.NextReport()
	if !owed {
		t.Fatal("no report owed")
	}
	if err := s.QueueReport(b, []byte(payload)); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLTEStoreReportQueue(t *testing.T) {
	dir := t.TempDir()
	s := lteBound(t, dir)
	b1 := lteQueue(t, s, "sealed-1")
	if b1.Sequence != 1 || b1.IntentID != lteIntent || b1.Revision != 1 {
		t.Fatalf("basis %+v", b1)
	}
	if _, _, owed := s.NextReport(); owed {
		t.Fatal("queued work still owed")
	}
	// A retry of the same sequence must be the same bytes.
	if err := s.QueueReport(b1, []byte("sealed-1")); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueReport(b1, []byte("other")); !errors.Is(err, ErrLTEInvalid) {
		t.Fatalf("same sequence, other bytes: %v", err)
	}
	// A send refused (PERMISSION_DENIED, UNAVAILABLE, ABORTED: no ReportDone)
	// keeps it across a restart.
	s = lteReopen(t, dir)
	if id, seq, p := s.QueuedReport(); id != lteIntent || seq != 1 || string(p) != "sealed-1" {
		t.Fatalf("queued %s %d %q", id, seq, p)
	}

	// Newer work while report 1 is in flight: report 1's answer clears only
	// report 1, never the newer work or its report.
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	b2, st, owed := s.NextReport()
	if !owed || b2.Sequence != 2 || string(st.Modem) != "A" {
		t.Fatalf("basis %+v owed %v", b2, owed)
	}
	if err := s.ReportDone(lteIntent, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, owed := s.NextReport(); !owed {
		t.Fatal("an older answer cleared newer work")
	}
	if err := s.QueueReport(b2, []byte("sealed-2")); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportDone(lteIntent, 1); err != nil { // a late answer for 1
		t.Fatal(err)
	}
	if _, seq, _ := s.QueuedReport(); seq != 2 {
		t.Fatal("an older answer dropped the newer report")
	}
	// A basis the state moved past is refused.
	b3, _, _ := s.NextReport()
	if err := s.ReportState(t.Context(), lteIntent, 1, LTEModemMismatch, nil); err != nil {
		t.Fatal(err)
	}
	if b3.IntentID != "" {
		t.Fatal("no work was owed")
	}
	b3, _, _ = s.NextReport()
	if err := s.ReportState(t.Context(), lteIntent, 1, LTEModemNotFound, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueReport(b3, []byte("sealed-3")); !errors.Is(err, ErrLTEPrecondition) {
		t.Fatalf("stale basis queued: %v", err)
	}
	if err := s.ReportDone(lteIntent, 2); err != nil {
		t.Fatal(err)
	}
	if _, _, p := lteReopen(t, dir).QueuedReport(); p != nil {
		t.Fatal("answered report still queued")
	}

	// A new revision discards the queued report (sealed to the old readers).
	lteQueue(t, s, "sealed-3")
	if _, err := s.ApplyIntent(lteIntent, 2, nil, lteGrant, []byte("readers-2"), false); err != nil {
		t.Fatal(err)
	}
	if _, _, p := s.QueuedReport(); p != nil {
		t.Fatal("report of the previous revision kept")
	}
	if b, _, owed := s.NextReport(); !owed || b.Revision != 2 || b.Sequence != 4 {
		t.Fatalf("after revision: %+v %v", b, owed)
	}
	assertNoPlaintext(t, dir)
}

func TestLTEStoreRemovalFencesReports(t *testing.T) {
	dir := t.TempDir()
	s := lteBound(t, dir)
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	old := lteQueue(t, s, "sealed-1")
	if _, err := s.ApplyIntent(lteIntent, 2, nil, lteGrant, []byte("readers-2"), false); err != nil {
		t.Fatal(err)
	}
	owedBasis, _, _ := s.NextReport()
	if err := s.Remove(lteIntent); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*LTEStore{s, lteReopen(t, dir)} {
		if _, _, p := s.QueuedReport(); p != nil {
			t.Fatal("removal kept a queued report")
		}
		if _, _, owed := s.NextReport(); owed {
			t.Fatal("removed work still owed")
		}
		for _, b := range []LTEReportBasis{old, owedBasis} {
			if err := s.QueueReport(b, []byte("sealed-1")); !errors.Is(err, ErrLTEPrecondition) {
				t.Fatalf("queued a removed binding's report: %v", err)
			}
		}
		if err := s.ReportDone(lteIntent, old.Sequence); err != nil {
			t.Fatal(err)
		}
		c := s.State()
		if c.Factory != nil || c.Rotated != nil || c.Modem != nil || c.Pending != nil || c.IntentID != "" {
			t.Fatalf("removal kept binding state: %+v", c)
		}
	}
	// A new binding starts its own sequence; the old one's basis stays fenced.
	s = lteReopen(t, dir)
	if _, err := s.ApplyIntent(lteOther, 1, lteFactoryRef, lteGrant, []byte("readers"), false); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueReport(old, []byte("sealed-1")); !errors.Is(err, ErrLTEPrecondition) {
		t.Fatalf("old binding's report queued under the new one: %v", err)
	}
	if b, _, _ := s.NextReport(); b.IntentID != lteOther || b.Sequence != 1 {
		t.Fatalf("new binding basis %+v", b)
	}
}

// Each rotation writes the store twice: 1 saves pending (before the modem is
// touched), 2 commits it (after the modem took it). The child exits before or
// after each write; a new process finishes against the synthetic modem as the
// LTE service would and must reach the password the modem holds.
func TestLTEStoreProcessCrash(t *testing.T) {
	if dir := os.Getenv("WENDY_LTE_CRASH_DIR"); dir != "" {
		runLTECrashChild(t, dir, os.Getenv("WENDY_LTE_CRASH_PHASE"), os.Getenv("WENDY_LTE_CRASH_ACTION"))
		return
	}
	for _, phase := range []string{"before:1", "after:1", "before:2", "after:2"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := lteBound(t, dir).LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{"crash", "verify"} {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLTEStoreProcessCrash$", "-test.count=1")
				cmd.Env = append(os.Environ(), "WENDY_LTE_CRASH_DIR="+dir, "WENDY_LTE_CRASH_PHASE="+phase, "WENDY_LTE_CRASH_ACTION="+action)
				out, err := cmd.CombinedOutput()
				cancel()
				code := 0
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					code = exit.ExitCode()
				} else if err != nil {
					t.Fatalf("child: %v: %s", err, out)
				}
				if want := map[string]int{"crash": 73, "verify": 0}[action]; code != want {
					t.Fatalf("%s exit=%d want=%d: %s", action, code, want, out)
				}
			}
			assertNoPlaintext(t, dir)
		})
	}
}

func runLTECrashChild(t *testing.T, dir, phase, action string) {
	modemTookNext := strings.HasSuffix(phase, ":2") // the modem takes it between writes
	if action == "verify" {
		s := lteReopen(t, dir)
		if p := s.State().Pending; p != nil {
			// The LTE service logs in afresh to modem A and finishes.
			if err := s.FinishRotation(t.Context(), lteIntent, 1, p.RotationID, modemTookNext, []byte("A")); err != nil {
				t.Fatal(err)
			}
		}
		c := lteReopen(t, dir).State()
		wantRotated := ""
		if modemTookNext {
			wantRotated = lteNext
		}
		if string(c.Rotated) != wantRotated || c.Pending != nil || string(c.Modem) != "A" || c.Factory.GetName() != lteFactoryName {
			t.Fatalf("recovered to rotated=%q pending=%v, modem took next: %v", c.Rotated, c.Pending, modemTookNext)
		}
		return
	}
	writes := 0
	provisioningWriteFile = func(path string, data []byte, perm os.FileMode) error {
		if filepath.Base(path) != lteCredentialsFile {
			return syncWriteFile(path, data, perm)
		}
		writes++
		if phase == fmt.Sprintf("before:%d", writes) {
			os.Exit(73)
		}
		if err := syncWriteFile(path, data, perm); err != nil {
			return err
		}
		if phase == fmt.Sprintf("after:%d", writes) {
			os.Exit(73)
		}
		return nil
	}
	s := lteReopen(t, dir)
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r1", []byte(lteNext), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRotation(t.Context(), lteIntent, 1, "r1", true, []byte("A")); err != nil {
		t.Fatal(err)
	}
	t.Fatal("child did not crash")
}

func TestLTEStoreFinishedRotationsClearWithTheGeneration(t *testing.T) {
	dir := t.TempDir()
	s := lteBound(t, dir)
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		id := fmt.Sprintf("r%d", i)
		if err := s.BeginRotation(t.Context(), lteIntent, 1, id, []byte("P"+id), nil); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRotation(t.Context(), lteIntent, 1, id, i%2 == 0, []byte("A")); err != nil {
			t.Fatal(err)
		}
	}
	s = lteReopen(t, dir)
	// Only the last finished rotation is a retry; an older one is refused.
	if err := s.FinishRotation(t.Context(), lteIntent, 1, "r2", true, []byte("A")); err != nil {
		t.Fatalf("retry of the last finish: %v", err)
	}
	if err := s.FinishRotation(t.Context(), lteIntent, 1, "r0", true, []byte("A")); !errors.Is(err, ErrLTEPrecondition) {
		t.Fatalf("finish of an older finished rotation: %v", err)
	}
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r0", []byte("Pnew"), nil); !errors.Is(err, ErrLTEInvalid) {
		t.Fatalf("finished r0 reopened: %v", err)
	}
	gen, err := s.LearnModem(t.Context(), lteIntent, 1, []byte("B"), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r0", []byte("Pnew"), nil); !errors.Is(err, ErrLTEPrecondition) {
		t.Fatalf("old generation's begin accepted: %v", err)
	}
	if c := lteReopen(t, dir).State(); len(c.Finished) != 0 || c.LastFinished != "" {
		t.Fatalf("new generation remembers %d rotations, last %q", len(c.Finished), c.LastFinished)
	}
	if err := s.BeginRotation(t.Context(), lteIntent, gen, "r-new", []byte("Pnew"), nil); err != nil {
		t.Fatal(err)
	}
}

func TestLTEFactoryStatusPreservesReplacementUntilConfirmedRotation(t *testing.T) {
	s := lteBound(t, t.TempDir())
	learn := func(generation uint32, modem string) uint32 {
		t.Helper()
		gen, err := s.LearnModem(t.Context(), lteIntent, generation, []byte(modem), false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return gen
	}
	rotate := func(gen uint32, modem, password string) {
		t.Helper()
		if err := s.BeginRotation(t.Context(), lteIntent, gen, "rotation", []byte(password), nil); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRotation(t.Context(), lteIntent, gen, "rotation", true, []byte(modem)); err != nil {
			t.Fatal(err)
		}
	}
	gen := learn(0, "A")
	rotate(gen, "A", "first")
	if _, err := s.ApplyIntent(lteIntent, 2, nil, lteGrant, []byte("readers-1"), true); err != nil {
		t.Fatal(err)
	}
	gen = learn(gen+1, "B")
	if err := s.ReportState(t.Context(), lteIntent, gen, LTEModemFactory, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.State().ModemState; got != LTEModemReplaced {
		t.Fatalf("factory login after replacement reported %v", got)
	}
	rotate(gen, "B", "second")
	if err := s.ReportState(t.Context(), lteIntent, gen, LTEModemFactory, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.State().ModemState; got != LTEModemFactory {
		t.Fatalf("factory reset of the same modem reported %v", got)
	}
}

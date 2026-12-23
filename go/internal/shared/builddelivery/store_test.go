package builddelivery

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
)

func TestDurableAdmissionSurvivesOperatorExpiryAndPinsOutput(t *testing.T) {
	f := newFixture(t)
	clock := f.now
	dir := t.TempDir()
	s, err := Open(dir, f.roots, f.target, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	block, _ := pem.Decode([]byte(f.op))
	operator, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	compact := f.sign(t, f.claims)
	id, err := s.Admit(compact, operator)
	if err != nil {
		t.Fatal(err)
	}
	after := f.now.Add(20 * time.Minute)
	clock = after
	s.Close()
	s, err = Open(dir, f.roots, f.target, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Authorize(id, f.builder, f.claims.Reference); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Authorize(id, operator, ""); err == nil {
		t.Fatal("operator substituted for bound builder")
	}
	other, key := f.mint(f.claims.Builder, 45*time.Minute)
	_ = key
	block, _ = pem.Decode([]byte(other))
	rotated, _ := x509.ParseCertificate(block.Bytes)
	if _, err = s.Authorize(id, rotated, ""); err == nil {
		t.Fatal("rotated builder key inherited grant")
	}
	if _, err = s.Authorize(id, f.builder, "another:tag"); err == nil {
		t.Fatal("reference expanded")
	}
	output := "sha256:" + strings.Repeat("a", 64)
	calls := 0
	current := ""
	mutations := 0
	fail := errors.New("publication interrupted")
	apply := func(expected, got string) error {
		calls++
		if got != output {
			t.Fatal("lost CAS/output binding")
		}
		if current == got {
			return nil
		}
		if current != expected {
			return errors.New("reference superseded")
		}
		if calls == 1 {
			return fail
		}
		current = got
		mutations++
		return nil
	}
	if err = s.Publish(id, f.builder, f.claims.Reference, output, apply); !errors.Is(err, fail) {
		t.Fatalf("publish %v", err)
	}
	s.Close()
	s, err = Open(dir, f.roots, f.target, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Publish(id, f.builder, f.claims.Reference, "sha256:"+strings.Repeat("b", 64), apply); err == nil {
		t.Fatal("changed pending output")
	}
	if _, err = s.Authorize(id, f.builder, ""); err != nil {
		t.Fatal("pending preparation blocked concurrent chunks", err)
	}
	if err = s.Publish(id, f.builder, f.claims.Reference, output, apply); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("unexpected publication calls")
	}
	if _, err = s.Authorize(id, f.builder, ""); err == nil {
		t.Fatal("staging continued after completed publication")
	}
	if err = s.Publish(id, f.builder, f.claims.Reference, output, apply); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || mutations != 1 {
		t.Fatal("replay repeated a completed image mutation")
	}
	current = "sha256:" + strings.Repeat("c", 64)
	if err = s.Publish(id, f.builder, f.claims.Reference, output, apply); err == nil {
		t.Fatal("completed replay restored a superseded reference")
	}
	deadline := time.Unix(f.claims.ValidUntil, 0)
	clock = deadline
	if err = s.Publish(id, f.builder, f.claims.Reference, output, apply); err == nil {
		t.Fatal("publication after expiry")
	}
	if calls != 4 || mutations != 1 {
		t.Fatal("expired publication invoked backend")
	}
}
func TestJobReplayAndDurableBudget(t *testing.T) {
	f := newFixture(t)
	f.claims.MaxBytes = 8
	clock := f.now
	dir := t.TempDir()
	s, err := Open(dir, f.roots, f.target, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	j := f.sign(t, f.claims)
	if _, err = s.Admit(j, nil); err == nil {
		t.Fatal("anonymous admission")
	}
	id, err := s.Admit(j, f.builder)
	if err != nil {
		t.Fatal(err)
	}
	clock = f.now.Add(2 * time.Minute)
	if again, err := s.Admit(j, f.builder); err != nil || again != id {
		t.Fatalf("retry must use original admission: %s %v", again, err)
	}
	clock = f.now
	c := f.claims
	c.Reference = "other:tag"
	if _, err = s.Admit(f.sign(t, c), f.builder); err == nil {
		t.Fatal("job replay with different scope")
	}
	if err = s.ReserveBytes(id, f.builder, 5); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(dir, f.roots, f.target, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ReserveBytes(id, f.builder, 4); err == nil {
		t.Fatal("restart reset byte budget")
	}
	if err = s.ReserveBytes(id, f.builder, 3); err != nil {
		t.Fatal(err)
	}
	if err = s.ReserveBytes(id, f.builder, -1); err == nil {
		t.Fatal("negative byte budget")
	}
}

func TestStoreRejectsExpiredPeerOnAnAdmittedSession(t *testing.T) {
	f := newFixture(t)
	clock := f.now
	s, err := Open(t.TempDir(), f.roots, f.target, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	compact := f.sign(t, f.claims)
	expiredOperatorPEM, _ := f.mint(f.claims.Operator, 0)
	block, _ := pem.Decode([]byte(expiredOperatorPEM))
	expiredOperator, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	clock = f.now.Add(clockskew.Allowance) // expired by more than the clock allowance
	if _, err := s.Admit(compact, expiredOperator); err == nil {
		t.Fatal("expired operator connection admitted a valid grant")
	}
	clock = f.now
	id, err := s.Admit(compact, f.builder)
	if err != nil {
		t.Fatal(err)
	}
	clock = f.builder.NotAfter.Add(clockskew.Allowance)
	if _, err := s.Policy(id, f.builder); err == nil {
		t.Fatal("expired builder connection retained session access")
	}
	if _, err := s.Admit(compact, f.builder); err == nil {
		t.Fatal("expired builder connection retried admission")
	}
}

func TestStoreExcludesConcurrentProcessesAndFailsClosedAfterClose(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	clock := func() time.Time { return f.now }
	s, err := Open(dir, f.roots, f.target, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if other, err := Open(dir, f.roots, f.target, clock); err == nil {
		other.Close()
		t.Fatal("two stores could mutate replay state")
	}
	s.Close()
	if _, err = s.Admit(f.sign(t, f.claims), f.builder); err == nil {
		t.Fatal("closed store admitted authorization")
	}
	called := false
	if err = s.Direct(func() error { called = true; return nil }); err == nil || called {
		t.Fatal("closed store allowed image mutation")
	}
	reopened, err := Open(dir, f.roots, f.target, clock)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}

func TestUploadIssuanceSurvivesRestartAndRejectsInventedResumeIDs(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	clock := func() time.Time { return f.now }
	s, err := Open(dir, f.roots, f.target, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	id, err := s.Admit(f.sign(t, f.claims), f.builder)
	if err != nil {
		t.Fatal(err)
	}
	const issued = "44444444-4444-4444-8444-444444444444"
	if err = s.CheckUpload(id, f.builder, issued); err == nil {
		t.Fatal("invented upload accepted")
	}
	if err = s.RegisterUpload(id, f.builder, issued); err != nil {
		t.Fatal(err)
	}
	if err = s.RegisterUpload(id, f.builder, issued); err == nil {
		t.Fatal("duplicate upload accepted")
	}
	s.Close()
	s, err = Open(dir, f.roots, f.target, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CheckUpload(id, f.builder, issued); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckUpload(id, f.builder, "55555555-5555-4555-8555-555555555555"); err == nil {
		t.Fatal("restart allowed invented upload")
	}
}

// A contract is admitted until admit_before + clockskew.Allowance, so its job
// stays bound that long: inside that window a second contract for the same
// job is refused and the first one maps to its existing session (WDY-4643).
func TestStoreKeepsJobThroughClockAllowance(t *testing.T) {
	f := newFixture(t)
	clock := f.now
	s, err := Open(t.TempDir(), f.roots, f.target, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	first := f.sign(t, f.claims)
	id, err := s.Admit(first, f.builder)
	if err != nil {
		t.Fatal(err)
	}
	other := f.claims
	other.ValidUntil = f.claims.ValidUntil - 1
	clock = time.Unix(f.claims.AdmitBefore, 0).Add(30 * time.Second)
	if again, err := s.Admit(first, f.builder); err != nil || again != id {
		t.Fatalf("replayed contract: session %q, %v; want %q", again, err, id)
	}
	if _, err := s.Admit(f.sign(t, other), f.builder); err == nil || !strings.Contains(err.Error(), "already has a different authorization") {
		t.Fatalf("second contract for the job inside the clock allowance: %v", err)
	}
}

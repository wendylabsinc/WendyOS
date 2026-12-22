package services

import (
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// The service-protos conformance/lte vectors, as vendored with the
// registrycrypto helpers (testdata/SOURCE names the revision).
const lteVectorsPath = "../../shared/registrycrypto/testdata/lte-vectors-v1.json"

type lteVectors struct {
	Material struct {
		Device    string `json:"device"`
		DeviceIKM string `json:"device_kem_ikm_hex"`
	} `json:"material"`
	Factory []struct {
		Name, Expect, Password string
		Enc                    string `json:"enc_hex"`
		WrapCT                 string `json:"wrap_ciphertext_hex"`
		Nonce                  string `json:"nonce_hex"`
		CT                     string `json:"ciphertext_hex"`
		Wrap                   struct {
			Org        string `json:"organization_id"`
			ScopeKind  int    `json:"scope_kind"`
			ScopeID    string `json:"scope_id"`
			KeyID      string `json:"key_id"`
			Recipient  string `json:"recipient"`
			RecipKeyID string `json:"recipient_key_id"`
		} `json:"wrap_binding"`
		Seal struct {
			IntentID string `json:"intent_id"`
			Counter  int32  `json:"counter"`
		} `json:"seal_binding"`
	} `json:"factory_vectors"`
	Resource []struct {
		Name, Expect, Operation, Resource, Device string
		Org                                       string `json:"organization_id"`
		IntentID                                  string `json:"intent_id"`
		PayloadType                               string `json:"payload_type"`
		Receiving                                 string `json:"receiving_device"`
	} `json:"resource_vectors"`
	Intent []struct {
		Name  string
		Steps []struct {
			Op, Expect, Factory string
			IntentID            string `json:"intent_id"`
			Revision            int32
			Readers             int
			Duplicate           bool `json:"duplicate_reader"`
		}
	} `json:"device_intent_vectors"`
	Rotation []struct {
		Name  string
		Steps []map[string]any
	} `json:"rotation_vectors"`
	Selection []struct {
		Name, Learned, Found string
		Attempts             []string
		Gen                  uint32 `json:"generation"`
		RotGen               uint32 `json:"rotated_generation"`
		PendGen              uint32 `json:"pending_generation"`
		Auto                 bool   `json:"auto_replace"`
	} `json:"modem_selection_vectors"`
}

func loadLTEVectors(t *testing.T) *lteVectors {
	t.Helper()
	raw, err := os.ReadFile(lteVectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var v lteVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return &v
}

func lteUnhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func lteIdentity(t *testing.T, uri string) *postboxIdentity {
	t.Helper()
	var tenant, uuid string
	if _, err := fmt.Sscanf(uri, "spiffe://wendy.sh/tenant/%36s", &tenant); err != nil {
		t.Fatal(err)
	}
	uuid = uri[len(uri)-36:]
	return &postboxIdentity{tenant: tenant, uuid: uuid, uri: uri}
}

// factory_vectors through the agent's own open of a signed intent's factory
// password: the wrap's served metadata and the seal are bound to the intent
// and this device, never to what the wrap claims.
func TestLTEVectorsFactory(t *testing.T) {
	v := loadLTEVectors(t)
	priv, err := registrycrypto.KEM.DeriveKeyPair(lteUnhex(t, v.Material.DeviceIKM))
	if err != nil {
		t.Fatal(err)
	}
	p := NewPostbox(zap.NewNop(), nil, t.TempDir(), nil)
	p.encryptionKey = func(string) (hpke.PrivateKey, error) { return priv, nil }
	id := lteIdentity(t, v.Material.Device)
	if len(v.Factory) == 0 {
		t.Fatal("no factory vectors")
	}
	for _, f := range v.Factory {
		scope := &cloudpbv2.WrapScope{KeyId: f.Wrap.KeyID, Scope: &cloudpbv2.WrapScope_LteFactory{LteFactory: f.Wrap.ScopeID}}
		if f.Wrap.ScopeKind == int(registrycrypto.ScopeLTECredential) {
			scope.Scope = &cloudpbv2.WrapScope_LteCredential{LteCredential: f.Wrap.ScopeID}
		}
		intent := &cloudpbv2.LteModemIntent{
			// The bindings are what the receiver opens with: the intent's.
			OrganizationId: id.tenant, Device: id.uri, IntentId: f.Seal.IntentID, Revision: f.Seal.Counter,
			FactoryPassword: &cloudpbv2.LteSealedPassword{KeyId: f.Wrap.KeyID, Nonce: lteUnhex(t, f.Nonce), Ciphertext: lteUnhex(t, f.CT)},
			FactoryWrap: &cloudpbv2.KeyWrap{
				Suite: cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519, RecipientKind: cloudpbv2.RecipientKind_RECIPIENT_KIND_DEVICE,
				Recipient: f.Wrap.Recipient, RecipientKeyId: f.Wrap.RecipKeyID, Scope: scope,
				Enc: lteUnhex(t, f.Enc), Ciphertext: lteUnhex(t, f.WrapCT),
			},
		}
		pw, err := p.openLTEFactory(id, intent)
		switch f.Expect {
		case "valid":
			if err != nil || string(pw) != f.Password {
				t.Errorf("%s: %q, %v", f.Name, pw, err)
			}
		default:
			if err == nil {
				t.Errorf("%s: opened, want %s refusal", f.Name, f.Expect)
			}
		}
	}
}

// resource_vectors through the postbox's target check.
func TestLTEVectorsResource(t *testing.T) {
	v := loadLTEVectors(t)
	if len(v.Resource) == 0 {
		t.Fatal("no resource vectors")
	}
	for _, r := range v.Resource {
		if postboxOperations[r.Operation] != r.PayloadType {
			t.Errorf("%s: operation %s not accepted with %s", r.Name, r.Operation, r.PayloadType)
		}
		var msg proto.Message = &cloudpbv2.LteModemIntent{OrganizationId: r.Org, Device: r.Device, IntentId: r.IntentID}
		if r.PayloadType == "wendycloud.v2.LteModemRemoval" {
			msg = &cloudpbv2.LteModemRemoval{OrganizationId: r.Org, Device: r.Device, IntentId: r.IntentID}
		}
		err := bindsThisDevice(msg, r.Resource, lteIdentity(t, r.Receiving))
		if (r.Expect == "valid") != (err == nil) {
			t.Errorf("%s: %v, want %s", r.Name, err, r.Expect)
		}
	}
}

// device_intent_vectors as operator-signed postbox entries through the
// agent's pull, verification and apply, then a restart of the postbox and
// the store: the applied state is durable.
func TestLTEVectorsDeviceIntentThroughPostbox(t *testing.T) {
	v := loadLTEVectors(t)
	want := map[string]cloudpbv2.ApplyOutcome{
		"applied": cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLIED, "duplicate": cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLIED,
		"rejected_unwrap": cloudpbv2.ApplyOutcome_APPLY_OUTCOME_REJECTED_UNWRAP, "rejected_stale": cloudpbv2.ApplyOutcome_APPLY_OUTCOME_REJECTED_STALE,
		"rejected_target": cloudpbv2.ApplyOutcome_APPLY_OUTCOME_REJECTED_TARGET,
	}
	if len(v.Intent) == 0 {
		t.Fatal("no device intent vectors")
	}
	for _, vec := range v.Intent {
		t.Run(vec.Name, func(t *testing.T) {
			f := newPBFixture(t)
			devKey, err := loadOrCreateDeviceEncryptionKey(zap.NewNop(), f.dir, f.uri)
			if err != nil {
				t.Fatal(err)
			}
			lte := NewLTE(f.dir)
			lte.SetPrincipal(f.uri)
			if lte.Store() == nil {
				t.Fatal("no store")
			}
			core, logs := observer.New(zap.InfoLevel)
			f.p.logger = zap.New(core)
			f.p.SetLTE(lte)
			// Cloud holds LTE entries until the pull lists the operations.
			f.cloud.onPull = func(in *cloudpbv2.PullChangesRequest) {
				if !slices.Contains(in.GetAcceptedOperations(), lteSetOperation) || !slices.Contains(in.GetAcceptedOperations(), lteRemoveOperation) {
					t.Errorf("LTE operations not accepted: %v", in.GetAcceptedOperations())
				}
			}
			for i, s := range vec.Steps {
				before := lte.Store().State()
				f.lteEntry(t, devKey.PublicKey().Bytes(), s.Op, s.IntentID, s.Revision, s.Factory, s.Readers, s.Duplicate)
				f.cycle()
				var entries []observer.LoggedEntry
				for _, e := range logs.TakeAll() {
					if e.ContextMap()["audit"] == "postbox" {
						entries = append(entries, e)
					}
				}
				if len(entries) != 1 {
					t.Fatalf("step %d: %d audit lines", i, len(entries))
				}
				if got := entries[0].ContextMap()["outcome"]; got != want[s.Expect].String() {
					t.Fatalf("step %d (%s rev %d, factory %s): %v, want %s", i, s.Op, s.Revision, s.Factory, got, s.Expect)
				}
				after := lte.Store().State()
				if s.Expect != "applied" && !reflect.DeepEqual(before, after) {
					t.Fatalf("step %d: %s changed the store", i, s.Expect)
				}
				if s.Expect == "applied" && s.Op == "apply" && (after.IntentID != s.IntentID || after.Revision != s.Revision || string(after.Factory) != lteVectorFactory) {
					t.Fatalf("step %d: store %s rev %d", i, after.IntentID, after.Revision)
				}
			}
			// Durable offline restart: the store reads the same from disk.
			live := lte.Store().State()
			reopened, err := OpenLTEStore(f.dir, f.uri)
			if err != nil || !reflect.DeepEqual(reopened.State(), live) {
				t.Fatalf("after restart: %v", err)
			}
		})
	}
}

const lteVectorFactory = "SYNTHETIC-VECTOR-FACTORY"

// lteEntry signs a SetLteIntent or RemoveLteIntent as an operator would and
// queues it in the fixture's Cloud.
func (f *pbFixture) lteEntry(t *testing.T, devicePub []byte, op, intentID string, revision int32, factory string, readers int, duplicate bool) {
	t.Helper()
	resource := "org/" + f.tenant + "/device/" + f.uuid + "/lte/" + intentID
	validUntil := timestamppb.New(f.now.Add(time.Hour))
	x5c := []*x509.Certificate{f.opLeaf, f.opCA}
	if op == "remove" {
		msg := &cloudpbv2.LteModemRemoval{OrganizationId: f.tenant, Device: f.uri, IntentId: intentID, ValidUntil: validUntil}
		jws, payload, typ := f.sign(cloudpbv2.LteModemService_RemoveLteIntent_FullMethodName, msg, resource, x5c, f.opKey, nil)
		f.cloud.add(jws, payload, typ)
		return
	}
	msg := &cloudpbv2.LteModemIntent{OrganizationId: f.tenant, Device: f.uri, IntentId: intentID, Revision: revision, ValidUntil: validUntil}
	for i := range readers {
		key := make([]byte, 1216)
		if !duplicate || i == 0 {
			_, _ = rand.Read(key)
		} else {
			key = msg.Readers[0].GetPublicKey()
		}
		sum := sha256.Sum256(key)
		msg.Readers = append(msg.Readers, &cloudpbv2.LteReader{
			Principal: "spiffe://wendy.sh/tenant/" + f.tenant + "/operator/op-" + fmt.Sprint(i), PublicKey: key, RecipientKeyId: hex.EncodeToString(sum[:]),
		})
	}
	if factory != "none" {
		key := registrycrypto.NewKey()
		keyID := registrycrypto.KeyID(key)
		nonce, ct, err := registrycrypto.LTESeal{OrganizationID: f.tenant, Device: f.uri, IntentID: intentID, Counter: uint64(revision), KeyID: keyID}.
			SealFactory(key, []byte(lteVectorFactory))
		if err != nil {
			t.Fatal(err)
		}
		scope := registrycrypto.LTEScopeID(f.uuid, intentID, uint64(revision))
		devKeyID := registrycrypto.KeyID(devicePub)
		enc, wct, err := registrycrypto.Wrap{
			OrganizationID: f.tenant, Scope: registrycrypto.ScopeLTEFactory, ScopeID: scope, KeyID: keyID,
			RecipientKind: registrycrypto.RecipientDevice, Recipient: f.uri, RecipientKeyID: devKeyID,
		}.Seal(devicePub, key)
		if err != nil {
			t.Fatal(err)
		}
		if factory == "fails" {
			wct[len(wct)-1] ^= 1
		}
		msg.FactoryPassword = &cloudpbv2.LteSealedPassword{KeyId: keyID, Nonce: nonce, Ciphertext: ct}
		msg.FactoryWrap = &cloudpbv2.KeyWrap{
			Suite: cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519, RecipientKind: cloudpbv2.RecipientKind_RECIPIENT_KIND_DEVICE,
			Recipient: f.uri, RecipientKeyId: devKeyID,
			Scope: &cloudpbv2.WrapScope{KeyId: keyID, Scope: &cloudpbv2.WrapScope_LteFactory{LteFactory: scope}},
			Enc:   enc, Ciphertext: wct,
		}
	}
	jws, payload, typ := f.sign(cloudpbv2.LteModemService_SetLteIntent_FullMethodName, msg, resource, x5c, f.opKey, nil)
	f.cloud.add(jws, payload, typ)
}

// rotation_vectors against the store, restarts reopening it from disk.
func TestLTEVectorsRotation(t *testing.T) {
	v := loadLTEVectors(t)
	if len(v.Rotation) == 0 {
		t.Fatal("no rotation vectors")
	}
	str := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }
	gen := func(m map[string]any, k string) uint32 { n, _ := m[k].(float64); return uint32(n) }
	states := map[string]LTEModemState{
		"not_found": LTEModemNotFound, "factory": LTEModemFactory, "mismatch": LTEModemMismatch,
		"factory_password_rejected": LTEModemFactoryPasswordRejected, "rotated": LTEModemRotated, "replaced": LTEModemReplaced,
	}
	steps := 0
	for _, vec := range v.Rotation {
		t.Run(vec.Name, func(t *testing.T) {
			dir := t.TempDir()
			s := lteTestStore(t, dir)
			revision := int32(1)
			if _, err := s.ApplyIntent(lteIntent, revision, []byte("FACTORY"), []byte("readers"), false); err != nil {
				t.Fatal(err)
			}
			for i, st := range vec.Steps {
				before := s.State()
				watch := s.Changed()
				var err error
				switch st["op"] {
				case "restart":
					s = lteReopen(t, dir)
				case "remove":
					err = s.Remove(lteIntent)
				case "explicit_replace":
					revision++
					_, err = s.ApplyIntent(lteIntent, revision, nil, []byte("readers"), true)
				case "learn":
					_, err = s.LearnModem(lteIntent, gen(st, "generation"), []byte(str(st, "modem")), st["replace"].(bool), nil)
				case "begin":
					err = s.BeginRotation(lteIntent, gen(st, "generation"), str(st, "rotation_id"), []byte(str(st, "password")))
				case "finish":
					err = s.FinishRotation(lteIntent, gen(st, "generation"), str(st, "rotation_id"), str(st, "outcome") == "committed", []byte(str(st, "logged_in_modem")))
				case "report_state":
					state := states[str(st, "state")]
					if state == 0 {
						t.Fatalf("step %d: state %v", i, st["state"])
					}
					err = s.ReportState(lteIntent, gen(st, "generation"), state, []byte(str(st, "logged_in_modem")))
				default:
					t.Fatalf("step %d: op %v", i, st["op"])
				}
				got := "ok"
				switch {
				case errors.Is(err, ErrLTEPrecondition):
					got = "precondition"
				case errors.Is(err, ErrLTEInvalid):
					got = "invalid"
				case err != nil:
					t.Fatalf("step %d: %v", i, err)
				}
				if got != st["expect"] {
					t.Fatalf("step %d (%v): %s, want %v", i, st["op"], got, st["expect"])
				}
				c := s.State()
				if name, ok := st["modem_state"].(string); ok && (states[name] == 0 || c.ModemState != states[name]) {
					t.Fatalf("step %d: modem state %d, want %s", i, c.ModemState, name)
				}
				if changed, ok := st["changed"].(bool); ok {
					if changed {
						if c.Changes != before.Changes+1 || !c.Owed || s.Changed() == watch {
							t.Fatalf("step %d: missing report or watch event", i)
						}
					} else if !reflect.DeepEqual(before, c) || s.Changed() != watch {
						t.Fatalf("step %d: unexpected state change or watch event", i)
					}
				}
				if after, ok := st["after"].(map[string]any); ok {
					pending := ""
					if c.Pending != nil {
						pending = c.Pending.RotationID
					}
					have := [5]any{c.ModemGen, string(c.Modem), pending, string(c.Rotated), c.RotatedModemGen}
					wantState := [5]any{gen(after, "generation"), str(after, "learned"), str(after, "pending"), str(after, "rotated"), gen(after, "rotated_generation")}
					if have != wantState {
						t.Fatalf("step %d (%v): state %v, want %v", i, st["op"], have, wantState)
					}
				}
				steps++
			}
		})
	}
	t.Logf("%d rotation vectors, %d steps", len(v.Rotation), steps)
}

// modem_selection_vectors against the store's attempt order.
func TestLTEVectorsSelection(t *testing.T) {
	v := loadLTEVectors(t)
	if len(v.Selection) == 0 {
		t.Fatal("no selection vectors")
	}
	for _, sv := range v.Selection {
		s := lteTestStore(t, t.TempDir())
		s.state = LTEState{IntentID: lteIntent, Revision: 1, Factory: []byte("FACTORY"), ModemGen: sv.Gen, RotatedModemGen: sv.RotGen}
		if sv.Learned != "" {
			s.state.Modem = []byte(sv.Learned)
		}
		if sv.RotGen > 0 {
			s.state.Rotated = []byte("R")
		}
		if sv.PendGen > 0 {
			s.state.Pending = &LTEPending{RotationID: "r", Password: []byte("P"), ModemGen: sv.PendGen}
		}
		var found []byte
		if sv.Found != "" {
			found = []byte(sv.Found)
		}
		got := s.Attempts(found, sv.Auto)
		if !slices.Equal(got, sv.Attempts) && !(len(got) == 0 && len(sv.Attempts) == 0) {
			t.Errorf("%s: %v, want %v", sv.Name, got, sv.Attempts)
		}
	}
}

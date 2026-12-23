package services

import (
	"bytes"
	"context"
	"crypto/hpke"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
)

// lteCredentialsFile holds the LTE modem credentials of this appliance
// (WDY-4690), one binding at a time: the factory secret reference, the last confirmed
// rotated password, the pending rotation, the learned modem, the report
// sequence and the queued report. On disk there is only HPKE
// ciphertext to the device's own enrollment-bound encryption key
// (device-encryption-key.json), written atomically next to it, so no app,
// other device or other enrollment's key opens it.
const lteCredentialsFile = "lte-credentials.sealed"

// lteSealInfo binds the ciphertext to this store, principal and key, so a
// registry wrap or app secret sealed to the same key never opens as it.
const lteSealInfo = "wendy-lte-store-v1"

var (
	// ErrLTEPrecondition: not the current binding, modem generation or
	// pending rotation, or the step is not allowed in this state.
	ErrLTEPrecondition = errors.New("lte: precondition failed")
	ErrLTEInvalid      = errors.New("lte: invalid argument")
	// Intent refusals: a removed or older intent, another binding current,
	// no factory secret.
	ErrLTEStale  = errors.New("lte: stale intent")
	ErrLTETarget = errors.New("lte: another binding is current")
	ErrLTEUnwrap = errors.New("lte: no usable factory password")
	// ErrLTERetired: the store's enrollment ended; nothing more is written.
	ErrLTERetired = errors.New("lte: the store's enrollment ended")
)

// errLTEUnchanged ends an update that has nothing to write.
var errLTEUnchanged = errors.New("lte: unchanged")

// LTEModemState is what the LTE service last established about the modem.
type LTEModemState uint8

const (
	LTEModemNotFound LTEModemState = iota + 1
	LTEModemFactory
	LTEModemRotated
	LTEModemReplaced
	LTEModemMismatch
	// LTEModemFactoryPasswordRejected: the modem explicitly refused the
	// factory password in a login the LTE service was allowed to make.
	LTEModemFactoryPasswordRejected
)

// LTEInventory is what the LTE service read from the learned modem. It is
// reported signed in clear.
type LTEInventory struct {
	Serial           string `json:"serial,omitempty"`
	Manufacturer     string `json:"manufacturer,omitempty"`
	Model            string `json:"model,omitempty"`
	FirmwareRevision string `json:"firmwareRevision,omitempty"`
}

func (i *LTEInventory) valid() bool {
	if i == nil {
		return true
	}
	for _, f := range []string{i.Serial, i.Manufacturer, i.Model, i.FirmwareRevision} {
		if len(f) > 128 || !utf8.ValidString(f) {
			return false
		}
	}
	return true
}

// LTEPending is a rotation saved before the modem is asked to take it.
type LTEPending struct {
	RotationID string `json:"rotationId"`
	Password   []byte `json:"password"`
	ModemGen   uint32 `json:"modemGen"`
}

// LTEState is the store's plaintext, held only in memory.
type LTEState struct {
	IntentID string `json:"intentId,omitempty"` // empty: no binding
	Revision int32  `json:"revision,omitempty"`
	// Readers is the applied revision's reader list, opaque here.
	Readers []byte `json:"readers,omitempty"`
	// Removed lists every intent removed on this device; none applies again.
	// ponytail: grows by one id per removal, prune if removals ever churn.
	Removed []string `json:"removed,omitempty"`

	// Factory is the selection mounted through the normal app assignment.
	Factory         *cloudpbv2.SecretRef              `json:"factorySecret,omitempty"`
	Grant           *cloudpbv2.DeviceSecretWriteGrant `json:"secretWrite,omitempty"`
	WritePayload    []byte                            `json:"writePayload,omitempty"`
	WriteNeeded     bool                              `json:"writeNeeded,omitempty"`
	WrittenModemGen uint32                            `json:"writtenModemGen,omitempty"`
	WrittenSecret   []byte                            `json:"writtenSecret,omitempty"`
	// Modem is the learned identity (empty: none in this generation), with
	// the inventory the LTE service read when it learned it.
	Modem     []byte        `json:"modem,omitempty"`
	Inventory *LTEInventory `json:"inventory,omitempty"`
	ModemGen  uint32        `json:"modemGen,omitempty"`
	// Rotated is the last confirmed rotated password, kept through reset
	// and replacement until superseded, with the generation that confirmed it.
	Rotated         []byte        `json:"rotated,omitempty"`
	RotatedModemGen uint32        `json:"rotatedModemGen,omitempty"`
	Pending         *LTEPending   `json:"pending,omitempty"`
	ModemState      LTEModemState `json:"modemState,omitempty"`
	// Finished holds every rotation finished in this modem generation: none
	// begins again. A finish of LastFinished with its outcome again is a
	// no-op (a retry). A new generation starts both empty (writes of an
	// older generation are fenced anyway).
	// TODO(ruling WDY-4690): Finished grows by one id per rotation within a
	// generation. Bounding it exactly needs a product or API choice (a cap on
	// rotations per generation, or rotation ids the agent can order); until
	// ruled, none is assumed.
	Finished           map[string]bool `json:"finished,omitempty"`
	LastFinished       string          `json:"lastFinished,omitempty"`
	LastFinishedCommit bool            `json:"lastFinishedCommit,omitempty"`

	// Sequence is the last report sequence made for IntentID. Changes counts
	// reportable changes; Owed says one is not yet in a queued report.
	Sequence uint64 `json:"sequence,omitempty"`
	Changes  uint64 `json:"changes,omitempty"`
	Owed     bool   `json:"owed,omitempty"`
	// Report is the newest unsent report payload, already sealed to the
	// readers and unsigned (it is signed afresh at each send).
	Report    []byte `json:"report,omitempty"`
	ReportSeq uint64 `json:"reportSeq,omitempty"`
}

func (c LTEState) clone() LTEState {
	c.Readers, c.Modem, c.Rotated, c.Report = bytes.Clone(c.Readers), bytes.Clone(c.Modem), bytes.Clone(c.Rotated), bytes.Clone(c.Report)
	c.Factory, c.Grant = proto.CloneOf(c.Factory), proto.CloneOf(c.Grant)
	c.WritePayload, c.WrittenSecret = bytes.Clone(c.WritePayload), bytes.Clone(c.WrittenSecret)
	c.Removed = append([]string(nil), c.Removed...)
	c.Finished = maps.Clone(c.Finished)
	if c.Pending != nil {
		p := *c.Pending
		p.Password = bytes.Clone(p.Password)
		c.Pending = &p
	}
	return c
}

func (c LTEState) clear() {
	clear(c.Rotated)
	if c.Pending != nil {
		clear(c.Pending.Password)
	}
}

// newModemGen starts a modem generation: its rotations start afresh.
func (c *LTEState) newModemGen() {
	c.ModemGen++
	c.Finished, c.LastFinished, c.LastFinishedCommit = nil, "", false
	c.dropPending()
}

func (c *LTEState) dropPending() {
	if c.Pending != nil {
		clear(c.Pending.Password)
		c.Pending = nil
	}
}

// changed records a reportable change: the queued report, if any, is
// superseded by the next one.
func (c *LTEState) changed() {
	c.Changes++
	c.Owed = true
}

// fence admits a write only for the current binding and modem generation.
// Check the assignment under the store lock too. A new factory selection
// can leave both the intent ID and the modem generation unchanged.
func (c *LTEState) fence(ctx context.Context, principal, intentID string, modemGen uint32) error {
	if !lteAssigned(ctx, principal, *c) {
		return fmt.Errorf("%w: LTE binding does not match the caller's secret assignment", ErrLTEPrecondition)
	}
	if c.IntentID == "" || intentID != c.IntentID || modemGen != c.ModemGen {
		return fmt.Errorf("%w: not the current binding or modem generation", ErrLTEPrecondition)
	}
	return nil
}

// LTEStore is the agent-private sealed LTE credential store. Every change is
// on disk before it is visible, so a crash leaves either the old or the new
// state, never a mix.
type LTEStore struct {
	mu         sync.Mutex
	configPath string
	principal  string
	key        hpke.PrivateKey
	state      LTEState
	changed    chan struct{} // closed and replaced on every durable change
	retired    bool
}

// Changed is closed at the next durable change of the store.
func (s *LTEStore) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// OpenLTEStore loads principal's store. It needs the enrollment's existing
// encryption key and never creates one.
func OpenLTEStore(configPath, principal string) (*LTEStore, error) {
	key, err := loadDeviceEncryptionKey(configPath, principal)
	if err != nil {
		return nil, fmt.Errorf("lte: device encryption key: %w", err)
	}
	s := &LTEStore{configPath: configPath, principal: principal, key: key}
	sealed, err := os.ReadFile(filepath.Join(configPath, lteCredentialsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lte: reading store: %w", err)
	}
	info, err := s.info()
	if err != nil {
		return nil, err
	}
	plain, err := hpke.Open(key, hpke.HKDFSHA256(), hpke.AES256GCM(), info, sealed)
	if err != nil {
		return nil, errors.New("lte: store does not open with this enrollment's key")
	}
	defer clear(plain)
	if err := json.Unmarshal(plain, &s.state); err != nil {
		return nil, errors.New("lte: store does not decode")
	}
	return s, nil
}

// info = lteSealInfo ‖ lp(principal) ‖ lp(key id), lp a uint16 length prefix.
func (s *LTEStore) info() ([]byte, error) {
	b := []byte(lteSealInfo)
	for _, f := range []string{s.principal, registrycrypto.KeyID(s.key.PublicKey().Bytes())} {
		if len(f) > math.MaxUint16 {
			return nil, errors.New("lte: principal too long")
		}
		b = append(binary.BigEndian.AppendUint16(b, uint16(len(f))), f...)
	}
	return b, nil
}

// State returns a copy; the caller clears it.
// Retire ends the store: it waits for a write in progress, then refuses
// every later one and reads empty. Call it before the enrollment's files go.
func (s *LTEStore) Retire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
	s.state.clear()
	s.state = LTEState{}
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

// Principal is the enrolled device the store belongs to.
func (s *LTEStore) Principal() string { return s.principal }

func (s *LTEStore) State() LTEState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.clone()
}

// update applies change to a copy under the lock and makes it the state only
// once it is sealed on disk: a write that returns nil is durable.
func (s *LTEStore) update(change func(*LTEState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired {
		return ErrLTERetired
	}
	next := s.state.clone()
	if err := change(&next); err != nil {
		next.clear()
		if errors.Is(err, errLTEUnchanged) {
			return nil
		}
		return err
	}
	plain, err := json.Marshal(next)
	if err != nil {
		next.clear()
		return err
	}
	defer clear(plain)
	info, err := s.info()
	if err != nil {
		next.clear()
		return err
	}
	sealed, err := hpke.Seal(s.key.PublicKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), info, plain)
	if err == nil {
		err = writeProvisioningFile(s.configPath, lteCredentialsFile, sealed)
	}
	if err != nil {
		next.clear()
		return fmt.Errorf("lte: saving store: %w", err)
	}
	s.state.clear()
	s.state = next
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
	return nil
}

// ApplyIntent applies revision of intentID as one durable step. factory is
// the assigned factory secret (nil retains the selection); readers is the
// revision's reader list; replace is an explicit modem replacement.
// duplicate reports an equal revision, consumed without effect.
func (s *LTEStore) ApplyIntent(intentID string, revision int32, factory *cloudpbv2.SecretRef, grant *cloudpbv2.DeviceSecretWriteGrant, readers []byte, replace bool) (duplicate bool, err error) {
	err = s.update(func(c *LTEState) error {
		switch {
		case intentID == "" || revision < 1:
			return ErrLTEInvalid
		case slices.Contains(c.Removed, intentID):
			return ErrLTEStale
		case c.IntentID != "" && c.IntentID != intentID:
			return ErrLTETarget
		case c.IntentID == intentID && revision == c.Revision:
			duplicate = true
			return errLTEUnchanged
		case c.IntentID == intentID && revision < c.Revision:
			return ErrLTEStale
		case factory != nil && (factory.GetVersion() < 1 || !appconfig.IsEnvVarName(factory.GetName()) || appconfig.IsAgentEnvName(factory.GetName())):
			return ErrLTEUnwrap
		case factory == nil && c.Factory == nil:
			return ErrLTEUnwrap
		case grant.GetAppId() == "" || !appconfig.IsEnvVarName(grant.GetName()) || appconfig.IsAgentEnvName(grant.GetName()):
			return ErrLTEInvalid
		case c.Grant != nil && !proto.Equal(c.Grant, grant):
			return ErrLTETarget
		case factory != nil && factory.GetName() == grant.GetName():
			return ErrLTEInvalid
		case replace && revision == 1:
			return ErrLTEInvalid
		}
		if c.IntentID == "" { // a new binding starts empty
			removed := c.Removed
			c.clear()
			*c = LTEState{IntentID: intentID, Removed: removed, ModemState: LTEModemNotFound}
		}
		if len(c.Rotated) > 0 && !bytes.Equal(c.Readers, readers) {
			c.WriteNeeded = true
		}
		c.Revision, c.Readers = revision, bytes.Clone(readers)
		if factory != nil {
			c.Factory = proto.CloneOf(factory)
		}
		c.Grant = proto.CloneOf(grant)
		c.WritePayload = nil
		if replace {
			c.Modem, c.Inventory = nil, nil
			c.newModemGen()
			c.ModemState = LTEModemNotFound
		}
		// The queued report is sealed to the previous revision's readers.
		c.Report, c.ReportSeq = nil, 0
		c.changed()
		return nil
	})
	return duplicate, err
}

// Remove ends intentID's binding, if current: every password, the learned
// modem and the queued report are gone at once. Either way the intent is
// recorded as removed, so it never applies again and nothing of it can be
// queued or acknowledged.
func (s *LTEStore) Remove(intentID string) error {
	return s.update(func(c *LTEState) error {
		if intentID == "" {
			return ErrLTEInvalid
		}
		known := slices.Contains(c.Removed, intentID)
		if c.IntentID != intentID && known {
			return errLTEUnchanged
		}
		removed := c.Removed
		if !known {
			removed = append(removed, intentID)
		}
		if c.IntentID == intentID {
			c.clear()
			*c = LTEState{}
		}
		c.Removed = removed
		return nil
	})
}

// Attempts is what the LTE service may present, in order, to the modem it
// found (empty: it cannot identify it): to the learned modem its own
// generation's rotated and pending passwords, then the factory one; to any
// other modem only the factory password, and only when learning (none
// learned) or replacing automatically. Never a managed password of another
// generation or to another modem.
func (s *LTEStore) Attempts(found []byte, autoReplace bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &s.state
	if c.IntentID == "" || c.Factory == nil {
		return nil
	}
	if c.Modem == nil || len(found) == 0 || !bytes.Equal(found, c.Modem) {
		if c.Modem == nil || autoReplace {
			return []string{"factory"}
		}
		return nil
	}
	var out []string
	if c.Rotated != nil && c.RotatedModemGen == c.ModemGen {
		out = append(out, "rotated")
	}
	if c.Pending != nil && c.Pending.ModemGen == c.ModemGen {
		out = append(out, "pending")
	}
	return append(out, "factory")
}

// LearnModem records that modem accepted the factory password in a fresh
// login: the only way a modem is learned. Without replace, only when none is
// learned (generation 0 becomes 1). With replace (automatic replacement),
// only when modem differs from the learned one: the generation goes up and
// the pending rotation is dropped. The rotated password stays.
func (s *LTEStore) LearnModem(ctx context.Context, intentID string, modemGen uint32, modem []byte, replace bool, inventory *LTEInventory) (uint32, error) {
	var gen uint32
	err := s.update(func(c *LTEState) error {
		if err := c.fence(ctx, s.principal, intentID, modemGen); err != nil {
			return err
		}
		switch {
		case len(modem) == 0 || !inventory.valid():
			return ErrLTEInvalid
		case !replace && c.Modem != nil, replace && (c.Modem == nil || bytes.Equal(modem, c.Modem)):
			return fmt.Errorf("%w: learning is for no learned modem, replacing for another one", ErrLTEPrecondition)
		}
		if replace {
			c.newModemGen()
		}
		c.ModemGen = max(c.ModemGen, 1)
		c.Modem = bytes.Clone(modem)
		if inventory != nil {
			inv := *inventory
			c.Inventory = &inv
		} else {
			c.Inventory = nil
		}
		c.ModemState = LTEModemFactory
		if c.ModemGen > 1 {
			c.ModemState = LTEModemReplaced
		}
		c.changed()
		gen = c.ModemGen
		return nil
	})
	return gen, err
}

// BeginRotation saves password as rotationID's pending password, durably,
// before the LTE service may send it to the modem. The same rotation with
// the same password again is a no-op (a retry); another rotation is refused
// until the pending one is finished, since the modem may already hold it.
func (s *LTEStore) BeginRotation(ctx context.Context, intentID string, modemGen uint32, rotationID string, password []byte, values map[string][]byte) error {
	return s.update(func(c *LTEState) error {
		if err := c.fence(ctx, s.principal, intentID, modemGen); err != nil {
			return err
		}
		factory := values[c.Factory.GetName()]
		if values != nil && !registrycrypto.ValidLTEPassword(factory) {
			return ErrLTEUnwrap
		}
		switch {
		case c.Modem == nil:
			return fmt.Errorf("%w: no learned modem", ErrLTEPrecondition)
		case c.Pending != nil && c.Pending.RotationID == rotationID:
			if bytes.Equal(c.Pending.Password, password) {
				return errLTEUnchanged
			}
			return ErrLTEInvalid
		case c.Pending != nil:
			return fmt.Errorf("%w: rotation %s is unresolved", ErrLTEPrecondition, c.Pending.RotationID)
		case rotationID == "" || !registrycrypto.ValidLTEPassword(password) || bytes.Equal(password, factory) || bytes.Equal(password, c.Rotated):
			return ErrLTEInvalid
		}
		if _, done := c.Finished[rotationID]; done {
			return fmt.Errorf("%w: rotation %s is already finished", ErrLTEInvalid, rotationID)
		}
		c.Pending = &LTEPending{RotationID: rotationID, Password: bytes.Clone(password), ModemGen: c.ModemGen}
		return nil
	})
}

// FinishRotation resolves the pending rotation. loggedIn is the identity
// the LTE service's fresh login reached: with the pending password to commit,
// with the rotated or factory one to abandon. It must be the learned modem.
// Finishing the last finished rotation again the same way is a no-op.
func (s *LTEStore) FinishRotation(ctx context.Context, intentID string, modemGen uint32, rotationID string, committed bool, loggedIn []byte) error {
	return s.update(func(c *LTEState) error {
		if err := c.fence(ctx, s.principal, intentID, modemGen); err != nil {
			return err
		}
		switch {
		case rotationID != "" && rotationID == c.LastFinished && committed == c.LastFinishedCommit:
			return errLTEUnchanged
		case c.Pending == nil || c.Pending.RotationID != rotationID || c.Pending.ModemGen != c.ModemGen:
			return fmt.Errorf("%w: rotation %s is not pending", ErrLTEPrecondition, rotationID)
		case len(loggedIn) == 0 || !bytes.Equal(loggedIn, c.Modem):
			return fmt.Errorf("%w: the login did not reach the learned modem", ErrLTEPrecondition)
		}
		if committed {
			clear(c.Rotated)
			c.Rotated, c.RotatedModemGen = bytes.Clone(c.Pending.Password), c.Pending.ModemGen
			c.ModemState = LTEModemRotated
			c.WritePayload = nil
			c.WriteNeeded = true
			c.changed()
		}
		if c.Finished == nil {
			c.Finished = map[string]bool{}
		}
		c.Finished[rotationID] = true
		c.LastFinished, c.LastFinishedCommit = rotationID, committed
		c.dropPending()
		return nil
	})
}

// ReportState updates the observed state without changing credentials.
// ROTATED confirms a fresh login with the current generation's password.
func (s *LTEStore) ReportState(ctx context.Context, intentID string, modemGen uint32, state LTEModemState, loggedIn []byte) error {
	return s.update(func(c *LTEState) error {
		if err := c.fence(ctx, s.principal, intentID, modemGen); err != nil {
			return err
		}
		switch state {
		case LTEModemFactory:
			if c.Modem == nil || c.Pending != nil {
				return fmt.Errorf("%w: no learned modem, or a rotation is pending", ErrLTEPrecondition)
			}
			if c.ModemGen > 1 && c.RotatedModemGen != c.ModemGen {
				state = LTEModemReplaced
			}
		case LTEModemRotated:
			if len(loggedIn) == 0 || !bytes.Equal(loggedIn, c.Modem) ||
				len(c.Rotated) == 0 || c.RotatedModemGen != c.ModemGen || c.Pending != nil {
				return fmt.Errorf("%w: no confirmed login on the current rotated credential", ErrLTEPrecondition)
			}
		case LTEModemNotFound, LTEModemMismatch:
		case LTEModemFactoryPasswordRejected:
			// Before learning and with a rotation pending alike; only the
			// status changes (#244).
		default:
			return ErrLTEInvalid
		}
		// Check the evidence even when the requested state is unchanged.
		if c.ModemState == state {
			return errLTEUnchanged
		}
		c.ModemState = state
		c.changed()
		return nil
	})
}

// LTEReportBasis is what the next report describes. The caller builds and
// seals its payload, then queues it with QueueReport.
type LTEReportBasis struct {
	IntentID string
	Revision int32
	Sequence uint64
	changes  uint64
}

// NextReport is the basis of the report owed, if any, with a copy of the
// state to build it from (never put Factory or Pending in a report).
func (s *LTEStore) NextReport() (LTEReportBasis, LTEState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.state
	if c.IntentID == "" || !c.Owed {
		return LTEReportBasis{}, LTEState{}, false
	}
	return LTEReportBasis{IntentID: c.IntentID, Revision: c.Revision, Sequence: c.Sequence + 1, changes: c.Changes}, c.clone(), true
}

// QueueReport keeps payload as the report of basis, replacing an older
// unsent one. A basis the state moved past (a later change, revision or
// removal) is refused: build again. A sequence's payload never changes.
func (s *LTEStore) QueueReport(basis LTEReportBasis, payload []byte) error {
	return s.update(func(c *LTEState) error {
		switch {
		case len(payload) == 0:
			return ErrLTEInvalid
		case c.IntentID != "" && basis.IntentID == c.IntentID && basis.Sequence == c.ReportSeq && c.Report != nil:
			if bytes.Equal(payload, c.Report) {
				return errLTEUnchanged
			}
			return fmt.Errorf("%w: report %d is queued with other bytes", ErrLTEInvalid, basis.Sequence)
		case c.IntentID == "" || basis.IntentID != c.IntentID || basis.Revision != c.Revision ||
			basis.changes != c.Changes || basis.Sequence != c.Sequence+1 || !c.Owed:
			return fmt.Errorf("%w: the report's basis is stale", ErrLTEPrecondition)
		}
		c.Report, c.ReportSeq, c.Sequence, c.Owed = bytes.Clone(payload), basis.Sequence, basis.Sequence, false
		return nil
	})
}

// QueuedReport is the unsent report: its binding, sequence and payload.
func (s *LTEStore) QueuedReport() (intentID string, sequence uint64, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Report == nil {
		return "", 0, nil
	}
	return s.state.IntentID, s.state.ReportSeq, bytes.Clone(s.state.Report)
}

// ReportDone drops the queued report of intentID and sequence once Cloud
// answered OK or FAILED_PRECONDITION (it holds a newer one). Any other answer,
// PERMISSION_DENIED included (clock skew, a reused nonce), keeps it. An
// answer for an older report or another binding clears nothing.
func (s *LTEStore) ReportDone(intentID string, sequence uint64) error {
	return s.update(func(c *LTEState) error {
		if c.Report == nil || intentID != c.IntentID || sequence != c.ReportSeq {
			return errLTEUnchanged
		}
		c.Report, c.ReportSeq = nil, 0
		return nil
	})
}

package registrycrypto

import (
	"bytes"
	"strings"
	"testing"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestLTEVectors(t *testing.T) {
	type vector struct {
		Name   string `json:"name"`
		Expect string `json:"expect"`
		Wrap   struct {
			OrganizationID string `json:"organization_id"`
			ScopeKind      byte   `json:"scope_kind"`
			ScopeID        string `json:"scope_id"`
			KeyID          string `json:"key_id"`
			RecipientKind  byte   `json:"recipient_kind"`
			Recipient      string `json:"recipient"`
			RecipientKeyID string `json:"recipient_key_id"`
		} `json:"wrap_binding"`
		Seal struct {
			Label          string `json:"label"`
			OrganizationID string `json:"organization_id"`
			Device         string `json:"device"`
			IntentID       string `json:"intent_id"`
			Counter        uint64 `json:"counter"`
			KeyID          string `json:"key_id"`
		} `json:"seal_binding"`
		WrapInfo   string `json:"wrap_info_hex"`
		AAD        string `json:"aad_hex"`
		Enc        string `json:"enc_hex"`
		WrapCT     string `json:"wrap_ciphertext_hex"`
		Nonce      string `json:"nonce_hex"`
		Ciphertext string `json:"ciphertext_hex"`
		Password   string `json:"password"`
	}
	var v struct {
		Material struct {
			DeviceIKM string `json:"device_kem_ikm_hex"`
			ReaderIKM string `json:"reader_kem_ikm_hex"`
		} `json:"material"`
		Factory    []vector `json:"factory_vectors"`
		Credential []vector `json:"credential_vectors"`
	}
	load(t, "lte-vectors-v1.json", &v)
	if len(v.Factory) == 0 || len(v.Credential) == 0 {
		t.Fatal("LTE crypto vectors missing")
	}
	run := func(ikm string, vs []vector) {
		priv, err := KEM.DeriveKeyPair(unhex(t, ikm))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range vs {
			w := Wrap{c.Wrap.OrganizationID, c.Wrap.ScopeKind, c.Wrap.ScopeID, c.Wrap.KeyID, c.Wrap.RecipientKind, c.Wrap.Recipient, c.Wrap.RecipientKeyID}
			if info, err := w.info(); err == nil && !bytes.Equal(info, unhex(t, c.WrapInfo)) {
				t.Errorf("%s: wrap info differs", c.Name)
			}
			key, err := w.Open(priv, unhex(t, c.Enc), unhex(t, c.WrapCT))
			if c.Expect == "unwrap" {
				if err == nil {
					t.Errorf("%s: wrap opened", c.Name)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: wrap: %v", c.Name, err)
			}
			s := LTESeal{c.Seal.OrganizationID, c.Seal.Device, c.Seal.IntentID, c.Seal.Counter, c.Seal.KeyID}
			open := s.OpenCredential
			label := lteCredentialLabel
			if c.Seal.Label == lteFactoryLabel {
				open, label = s.OpenFactory, lteFactoryLabel
			}
			if aad, _ := s.aad(label); !bytes.Equal(aad, unhex(t, c.AAD)) {
				t.Errorf("%s: aad differs", c.Name)
			}
			pw, err := open(key, unhex(t, c.Nonce), unhex(t, c.Ciphertext))
			switch {
			case c.Expect == "seal" && err == nil:
				t.Errorf("%s: seal opened", c.Name)
			case c.Expect == "valid" && (err != nil || string(pw) != c.Password):
				t.Errorf("%s: got %q, %v", c.Name, pw, err)
			}
			if c.Expect == "valid" {
				// Round trip through our own sealer.
				n, ct, err := (func() ([]byte, []byte, error) {
					if label == lteFactoryLabel {
						return s.SealFactory(key, pw)
					}
					return s.SealCredential(key, pw)
				})()
				if again, oerr := open(key, n, ct); err != nil || oerr != nil || string(again) != c.Password {
					t.Errorf("%s: round trip: %v %v", c.Name, err, oerr)
				}
				if _, _, err := w.Seal(priv.PublicKey().Bytes(), key); err != nil {
					t.Errorf("%s: wrap seal: %v", c.Name, err)
				}
			}
		}
	}
	run(v.Material.DeviceIKM, v.Factory)
	run(v.Material.ReaderIKM, v.Credential)
}

func TestLTEPasswordBounds(t *testing.T) {
	key := NewKey()
	s := LTESeal{"o", "d", "i", 1, KeyID(key)}
	for _, p := range []string{"", "a\x00b", "\xff", string(bytes.Repeat([]byte("a"), 257))} {
		if _, _, err := s.SealFactory(key, []byte(p)); err == nil {
			t.Errorf("sealed invalid password %q", p)
		}
	}
	if _, _, err := s.SealCredential(key, bytes.Repeat([]byte("a"), 256)); err != nil {
		t.Error(err)
	}
	if LTEScopeID("d", "i", 7) != "d/i/7" {
		t.Error("scope id")
	}
}

func TestLTEResourceVectors(t *testing.T) {
	var v struct {
		Resources []struct {
			Name, Expect, Resource string
			Org                    string `json:"organization_id"`
			Device                 string `json:"device"`
			Receiving              string `json:"receiving_device"`
			IntentID               string `json:"intent_id"`
		} `json:"resource_vectors"`
	}
	load(t, "lte-vectors-v1.json", &v)
	if len(v.Resources) == 0 {
		t.Fatal("no resource vectors")
	}
	for _, c := range v.Resources {
		uuid := c.Device[strings.LastIndex(c.Device, "/")+1:]
		ok := c.Device == c.Receiving && LTEResource(c.Org, uuid, c.IntentID) == c.Resource
		if ok != (c.Expect == "valid") {
			t.Errorf("%s: got %v", c.Name, ok)
		}
	}
}

func TestCheckLTERecovery(t *testing.T) {
	cred := &cloudpbv2.LteSealedPassword{KeyId: "k"}
	old := &cloudpbv2.LteModemReport{IntentId: "a", Credential: cred}
	for name, c := range map[string]struct {
		report, recovery *cloudpbv2.LteModemReport
		ok               bool
	}{
		"none":                 {&cloudpbv2.LteModemReport{IntentId: "b"}, nil, true},
		"after new binding":    {&cloudpbv2.LteModemReport{IntentId: "b"}, old, true},
		"no current report":    {nil, old, true},
		"current has password": {&cloudpbv2.LteModemReport{IntentId: "b", Credential: cred}, old, false},
		"recovery has none":    {&cloudpbv2.LteModemReport{IntentId: "b"}, &cloudpbv2.LteModemReport{IntentId: "a"}, false},
		"same binding":         {&cloudpbv2.LteModemReport{IntentId: "a"}, old, false},
	} {
		if err := CheckLTERecovery(c.report, c.recovery); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

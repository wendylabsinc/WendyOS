package services

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// A reader is an operator of the device's own tenant, by the canonical
// principal Cloud accepts; aliases and other tenants are refused.
func TestLTEReadersAreCanonicalOperatorsOfTheTenant(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	reader := func(principal string, seed byte) *cloudpbv2.LteReader {
		key := make([]byte, 1216)
		key[0] = seed
		sum := sha256.Sum256(key)
		return &cloudpbv2.LteReader{Principal: principal, PublicKey: key, RecipientKeyId: hex.EncodeToString(sum[:])}
	}
	op := "spiffe://wendy.sh/tenant/" + tenant + "/operator/"
	if err := lteReaders(tenant, []*cloudpbv2.LteReader{reader(op+"alice", 1), reader(op+"22222222-2222-4222-8222-222222222222", 2), reader(op+"op-lte-reader", 3)}); err != nil {
		t.Fatalf("canonical operators refused: %v", err)
	}
	many := make([]*cloudpbv2.LteReader, 33)
	for i := range many {
		many[i] = reader(op+"alice", byte(i))
	}
	badKey := reader(op+"alice", 1)
	badKey.RecipientKeyId = "00"
	for name, readers := range map[string][]*cloudpbv2.LteReader{
		"service/user alias": {reader("spiffe://wendy.sh/tenant/"+tenant+"/service/user-alice", 1)},
		"user path":          {reader("spiffe://wendy.sh/tenant/"+tenant+"/user/alice", 1)},
		"other tenant":       {reader("spiffe://wendy.sh/tenant/33333333-3333-4333-8333-333333333333/operator/alice", 1)},
		"upper-case tenant":  {reader("spiffe://wendy.sh/tenant/11111111-1111-4111-8111-11111111111A/operator/alice", 1)},
		"device":             {reader("spiffe://wendy.sh/tenant/"+tenant+"/device/7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f", 1)},
		"empty sub":          {reader(op, 1)},
		"nested sub":         {reader(op+"alice/x", 1)},
		"key id mismatch":    {badKey},
		"duplicate key":      {reader(op+"alice", 1), reader(op+"bob", 1)},
		"none":               {},
		"33 readers":         many,
	} {
		if err := lteReaders(tenant, readers); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

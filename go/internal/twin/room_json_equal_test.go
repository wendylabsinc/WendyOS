package twin

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestRoomMetadataRoundtripPreservesImmutableAssets(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	r := room()
	r.Model = []byte("PK\x03\x04model")
	r.VisualMap = json.RawMessage(`{"version":1,"values":[1,2,3],"landmarks":"abc"}`)
	r, err := s.Put(r)
	if err != nil {
		t.Fatal(err)
	}
	original := append([]byte(nil), r.VisualMap...)
	r.VisualMap = json.RawMessage(`{"landmarks":"abc", "values":[1.0,2e0,3], "version":1}`)
	r.Site.Name = "Room 3"
	updated, err := s.Put(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(updated.VisualMap, original) {
		t.Fatal("rewrote stored asset bytes")
	}
	for _, changed := range []string{
		`{"version":1,"values":[1,2,4],"landmarks":"abc"}`,
		`{"version":1,"values":[3,2,1],"landmarks":"abc"}`,
		`{"version":1,"values":[1,2,3],"landmarks":"def"}`,
	} {
		candidate := updated
		candidate.VisualMap = json.RawMessage(changed)
		if _, err := s.Put(candidate); err == nil {
			t.Fatal("accepted changed asset", changed)
		}
	}
	updated.Site.MetresPerModelUnit = 2
	if _, err := s.Put(updated); err == nil {
		t.Fatal("accepted changed scale")
	}
}

func TestJSONAssetExactNumbersAndTypes(t *testing.T) {
	for _, pair := range [][2]string{{`9007199254740992`, `9007199254740993`}, {`null`, `{}`}, {`[1,2]`, `[2,1]`}, {`{"a":null}`, `{"b":null}`}} {
		if sameJSONAsset([]byte(pair[0]), []byte(pair[1])) {
			t.Fatal("accepted distinct JSON values", pair)
		}
	}
}

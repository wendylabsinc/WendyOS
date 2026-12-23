package registrycrypto

import (
	"strings"
	"testing"
)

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

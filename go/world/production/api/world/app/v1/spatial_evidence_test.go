package appv1

import (
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/world/production/sensorrecord"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

func TestPutEvidenceJSONRequiresExactSpatialComponent(t *testing.T) {
	for _, component := range []string{spatialrecord.ComponentType, sensorrecord.ComponentType, "wendy.unrelated.v1"} {
		for _, mime := range []string{"application/json", "application/octet-stream", "application/json; charset=utf-8", "image/png", "audio/wav"} {
			p := &PutEvidenceRequest{ComponentType: component, Stream: "spatial", Sha256: strings.Repeat("a", 64), Size: 2, Data: []byte("{}"), ContentType: mime}
			r, err := DecodePutEvidence(p)
			allowed := component == spatialrecord.ComponentType && mime == "application/json" || component != spatialrecord.ComponentType && (mime == "image/png" || mime == "audio/wav")
			if (err == nil) != allowed {
				t.Fatalf("component=%s mime=%s allowed=%t err=%v", component, mime, allowed, err)
			}
			if allowed && (r.ContentType != mime || string(r.Data) != "{}") {
				t.Fatal("wire decoder altered evidence")
			}
		}
	}
}

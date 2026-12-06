//go:build linux

package nanprovider

import (
	"crypto/tls"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRetirementProofIsDirectionalAndBoundToCurrentTLSConnection(t *testing.T) {
	serverTLS := make(chan tls.ConnectionState, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverTLS <- *r.TLS
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	self, peer := testDevice(t, 1), testDevice(t, 2)
	connect := func() (retirementProofs, retirementProofs) {
		resp, err := server.Client().Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		a := retirementForSession(*resp.TLS, self, peer)
		b := retirementForSession(<-serverTLS, peer, self)
		if a.local == (retirementToken{}) || a.local != b.remote || b.local != a.remote || a.local == a.remote {
			t.Fatal("incorrect directional binding")
		}
		return a, b
	}
	a, b := connect()
	const nmi = "02:00:00:00:00:02"
	l := &radioLink{peer: radioPeer{NMI: nmi}, proofs: b}
	active := map[string]*radioLink{nmi: l}
	v := map[string]string{"id": "1", "peer_instance_id": "2", "address": nmi}
	ssi := func(token retirementToken) string { return retirementPrefix + hex.EncodeToString(token[:]) }
	v["ssi"] = ssi(a.local)
	if retiredLink("1", v, active) != l {
		t.Fatal("addressed peer retirement lost")
	}
	v["address"] = "00:00:00:00:00:00"
	if retiredLink("1", v, active) != l {
		t.Fatal("missing transmitter prevented authenticated retirement")
	}
	for key, values := range map[string][]string{"id": {"2"}, "peer_instance_id": {"0"}, "address": {"", "02:00:00:00:00:03"}, "ssi": {ssi(b.local), ssi(retirementToken{}), v["ssi"] + "ac", "574e5202" + v["ssi"][8:]}} {
		old := v[key]
		for _, value := range values {
			v[key] = value
			if retiredLink("1", v, active) != nil {
				t.Fatal("invalid " + key + " matched")
			}
		}
		v[key] = old
	}
	active["duplicate"] = &radioLink{peer: l.peer, proofs: b}
	if retiredLink("1", v, active) != nil {
		t.Fatal("ambiguous retirement matched")
	}
	delete(active, "duplicate")
	l.draining = true
	if retiredLink("1", v, active) != nil {
		t.Fatal("duplicate retirement")
	}
	l.draining = false
	_, l.proofs = connect()
	if retiredLink("1", v, active) != nil {
		t.Fatal("old proof accepted after reconnect")
	}
}

func TestAnnounceOnlyExactLocalRetirement(t *testing.T) {
	const nmi, ndi, local = "02:00:00:00:00:02", "02:00:00:00:00:03", "02:00:00:00:00:01"
	device := testDevice(t, 2)
	now := time.Now()
	l := &radioLink{peer: radioPeer{NMI: nmi, NDI: ndi, ID: "7", Device: device}, proofs: retirementProofs{local: retirementToken{3}}}
	c := radioCandidate{device: device, handle: "8", seen: now}
	active := map[string]*radioLink{nmi: l}
	candidates := map[string]radioCandidate{nmi: c}
	v := map[string]string{"locally_generated": "1,", "failure": "0", "peer": nmi, "peer_ndi": ndi, "local_ndi": local, "ndp_id": "7"}
	calls := 0
	control := radioCommandFunc(func(cmd string) (string, error) {
		calls++
		if !strings.HasPrefix(cmd, "NAN_TRANSMIT handle=1 req_instance_id=8 address="+nmi+" ssi="+retirementPrefix) {
			t.Fatal("incorrect recipient")
		}
		return "OK", nil
	})
	if !announceRetirement(v, local, "1", active, candidates, control, now) {
		t.Fatal("did not notify peer")
	}
	for key, val := range map[string]string{"locally_generated": "0", "failure": "1", "peer": ndi, "peer_ndi": local, "local_ndi": ndi, "ndp_id": "9"} {
		old := v[key]
		v[key] = val
		if announceRetirement(v, local, "1", active, candidates, control, now) {
			t.Fatal("accepted mismatched " + key)
		}
		v[key] = old
	}
	if announceRetirement(v, local, "1", active, candidates, control, now.Add(2*time.Minute)) {
		t.Fatal("announced to stale handle")
	}
	c.device = testDevice(t, 3)
	candidates[nmi] = c
	if announceRetirement(v, local, "1", active, candidates, control, now) || calls != 1 {
		t.Fatal("announced to wrong principal")
	}
}

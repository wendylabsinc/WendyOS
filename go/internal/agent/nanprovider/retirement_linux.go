//go:build linux

package nanprovider

import (
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// Each endpoint can announce the loss of one authenticated NDP even when its
// peer did not receive a usable Termination. Disclose our directional token
// only after supplicant confirms local teardown. Subsequent sessions have
// independent TLS exporters, including when TLS resumes a previous session.
const retirementLabel = "EXPORTER-Wendy-Net-NAN-Retirement-v1"
const retirementPrefix = "574e5201" // "WNR", version 1

type retirementToken [24]byte
type retirementProofs struct{ local, remote retirementToken }

func retirementForSession(state tls.ConnectionState, self, peer meshid.Device) retirementProofs {
	derive := func(sender meshid.Device) (token retirementToken) {
		b, err := state.ExportKeyingMaterial(retirementLabel, []byte(sender.Principal()), len(token))
		if err == nil {
			copy(token[:], b)
		}
		return
	}
	return retirementProofs{local: derive(self), remote: derive(peer)}
}

func retiredLink(pub string, v map[string]string, active map[string]*radioLink) *radioLink {
	if v["id"] != pub || !validHandle(pub) || !validHandle(v["peer_instance_id"]) {
		return nil
	}
	source := v["address"]
	if source != "00:00:00:00:00:00" && !validMAC(source) {
		return nil
	}
	ssi := v["ssi"]
	if len(ssi) != len(retirementPrefix)+2*len(retirementToken{}) || !strings.HasPrefix(ssi, retirementPrefix) {
		return nil
	}
	var token retirementToken
	if _, err := hex.Decode(token[:], []byte(ssi[len(retirementPrefix):])); err != nil || token == (retirementToken{}) {
		return nil
	}
	var match *radioLink
	for _, link := range active {
		if link.draining || (source != "00:00:00:00:00:00" && !strings.EqualFold(link.peer.NMI, source)) ||
			subtle.ConstantTimeCompare(token[:], link.proofs.remote[:]) != 1 {
			continue
		}
		if match != nil {
			return nil
		}
		match = link
	}
	return match
}

func announceRetirement(v map[string]string, local, sub string, active map[string]*radioLink, candidates map[string]radioCandidate, control radioCommander, now time.Time) bool {
	if strings.TrimSuffix(v["locally_generated"], ",") != "1" || strings.TrimSuffix(v["failure"], ",") != "0" || v["local_ndi"] != local {
		return false
	}
	_, link := radioEventLink(v["peer"], v["ndp_id"], active)
	if link == nil || !validNDPID(link.peer.ID) || link.peer.ID != v["ndp_id"] ||
		link.peer.NDI != v["peer_ndi"] || link.proofs.local == (retirementToken{}) {
		return false
	}
	c, ok := candidates[link.peer.NMI]
	if !ok || c.device != link.peer.Device || !validHandle(c.handle) || !validHandle(sub) || now.Sub(c.seen) > time.Minute {
		return false
	}
	_, err := control.command(fmt.Sprintf("NAN_TRANSMIT handle=%s req_instance_id=%s address=%s ssi=%s%x", sub, c.handle, link.peer.NMI, retirementPrefix, link.proofs.local))
	return err == nil
}

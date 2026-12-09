package localmesh

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

// The certificate clock is the node's injected local policy and the test is
// the actor, so nothing here waits for wall time or a maintenance ticker.
func TestDeviceLinkEndsAtEarlierCertificateExpiry(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	var wall atomic.Int64
	wall.Store(now.UnixNano())
	policy := certs.CertificateTimePolicy{Now: func() time.Time { return time.Unix(0, wall.Load()) }}
	issued, peerEnd, ownEnd := now.Add(-time.Hour), now.Add(time.Hour), now.Add(2*time.Hour)
	ownPEM, ownKey := issuePolicyLeaf(t, testPrincipal(testTenantUUID, testDeviceAID), issued, ownEnd)
	self, err := NewCredentialsWithTimePolicy(ownPEM, testPKI().chainPEM, ownKey, policy)
	if err != nil {
		t.Fatal(err)
	}
	n, err := NewNodeWithNetwork(context.Background(), t.TempDir(), self, "certificate-expiry", 50052, &staleClockPacketBackend{})
	if err != nil {
		t.Fatal(err)
	}
	defer n.cancel()
	defer n.kernel.Close()

	// Admission uses the production verifier and attachment; only the carrier
	// and the packet backend are fixtures.
	attach := func(deviceID string, end time.Time) (*nodePeer, *capacityCauseLink, <-chan error) {
		t.Helper()
		principal := testPrincipal(testTenantUUID, deviceID)
		leafPEM, _ := issuePolicyLeaf(t, principal, issued, end)
		block, _ := pem.Decode([]byte(leafPEM))
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		device := testDevice(t, principal)
		certificateLifetime, err := n.verifyPeerCertificates(device, []*x509.Certificate{leaf})
		if err != nil {
			t.Fatal(err)
		}
		link := &capacityCauseLink{done: make(chan struct{}), started: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- n.attachLink(context.Background(), device, 256, certificateLifetime, link) }()
		var add nodeEvent
		select {
		case add = <-n.events:
		case <-time.After(time.Second):
			t.Fatal("missing actor registration")
		}
		err = n.handle(add)
		add.result <- err
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-link.started:
		case <-time.After(time.Second):
			t.Fatal("attachment workers did not start")
		}
		return add.add, link, done
	}
	expiring, _, expiringDone := attach(testDeviceBID, peerEnd)
	valid, validLink, _ := attach(testDeviceCID, now.Add(3*time.Hour))
	if !expiring.certificateLifetime.notAfter.Equal(peerEnd) || !valid.certificateLifetime.notAfter.Equal(ownEnd) {
		t.Fatalf("link ends: peer-bound=%s own-bound=%s", expiring.certificateLifetime.notAfter, valid.certificateLifetime.notAfter)
	}
	maintain := func(at time.Time) {
		wall.Store(at.UnixNano())
		n.retireExpiredCertificatePeers()
	}

	maintain(peerEnd.Add(-time.Second))
	if expiring.retiring() || valid.retiring() {
		t.Fatal("link retired inside its certificate window")
	}

	maintain(peerEnd)
	for detached := false; !detached; {
		select {
		case event := <-n.events:
			err := n.handle(event)
			if event.result != nil {
				event.result <- err
			}
		case <-expiringDone:
			detached = true
		case <-time.After(5 * time.Second):
			t.Fatal("link outlived its peer certificate")
		}
	}
	if n.peers[expiring.id] != nil {
		t.Fatal("expired link stayed attached")
	}
	select {
	case <-validLink.done:
		t.Fatal("link with a valid certificate window was closed")
	default:
	}
	if valid.retiring() || n.peers[valid.id] != valid {
		t.Fatal("link with a valid certificate window was retired")
	}

	// The longer peer certificate cannot keep a link past our own.
	maintain(ownEnd)
	select {
	case <-validLink.done:
	case <-time.After(5 * time.Second):
		t.Fatal("link outlived this device's own certificate")
	}
}

func TestDeviceLinkCertificateClockRollback(t *testing.T) {
	start := time.Now()
	wall := start.UTC()
	end := wall.Add(time.Hour)
	lifetime := linkCertificateLifetime{notAfter: end, deadline: start.Add(time.Hour)}

	// A forward correction leaves ten seconds on the certificate. A subsequent
	// rollback during those ten seconds must not restore the original hour.
	if lifetime.expired(start, end.Add(-10*time.Second)) {
		t.Fatal("forward correction retired a still-valid link")
	}
	if lifetime.expired(start.Add(9*time.Second), wall) {
		t.Fatal("link retired before its shortened deadline")
	}
	if !lifetime.expired(start.Add(10*time.Second), wall) {
		t.Fatal("clock rollback extended the link past its shortened deadline")
	}
}

func TestDeviceLinkExpiresBeforeRegistration(t *testing.T) {
	self, peer := testCredentials(t)
	leaf, err := x509.ParseCertificate(peer.Certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	wall := time.Now()
	self.timePolicy = &certs.CertificateTimePolicy{Now: func() time.Time { return wall }}
	n := &Node{Credentials: self}
	lifetime, err := n.verifyPeerCertificates(peer.Device, []*x509.Certificate{leaf})
	if err != nil {
		t.Fatal(err)
	}
	wall = lifetime.notAfter
	p := &nodePeer{device: peer.Device, certificateLifetime: lifetime}
	if err := n.handle(nodeEvent{add: p}); err == nil {
		t.Fatal("registered a link whose certificate expired after verification")
	}
	if n.nextLink != 0 || len(n.peers) != 0 {
		t.Fatal("expired link consumed a link ID or peer slot")
	}
}

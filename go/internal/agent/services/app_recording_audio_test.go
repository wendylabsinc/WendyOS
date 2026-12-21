package services

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	sharedenv "github.com/wendylabsinc/wendy/go/internal/shared/env"
)

func TestRecordingAudioSocket(t *testing.T) {
	const app = appconfig.RoomTranscriptsAppID
	const mic = "audio:sensor-link:alpha:microphone"
	scope := appconfig.Entitlement{Type: appconfig.EntitlementRecordingAudio, Campaign: "sample", Revision: strings.Repeat("a", 64), Allowlist: []string{mic}}
	grants := []appconfig.Entitlement{scope, {Type: appconfig.EntitlementEpisodeWrite}}
	m := newTestDataSocketManager(t)
	if _, err := m.Ensure(app, ""); err == nil {
		t.Fatal("unscoped socket granted")
	}
	if err := m.verifyPeer(app, nil); err == nil {
		t.Fatal("microphone request accepted without kernel credentials")
	}
	m.peerCred = func(net.Conn) (peerCredentials, error) { return peerCredentials{PID: 1234}, nil }
	peer := func(id string) func(int32) (string, error) {
		return func(int32) (string, error) {
			return fmt.Sprintf("0::/system.slice/%s-%s.scope\n", sharedenv.SystemdServiceName(), id), nil
		}
	}
	for _, id := range []string{"unrelated.app", app + "@other"} {
		m.cgroupOfPID = peer(id)
		if err := m.verifyPeer(app, nil); err == nil {
			t.Fatalf("accepted peer %q", id)
		}
	}
	m.cgroupOfPID = peer(app)
	dir, err := m.EnsureRecordingAudio(app, "", grants)
	if err != nil {
		t.Fatal(err)
	}
	defer m.ReleaseApp(app)
	if _, err := m.EnsureRecordingAudio(app, "", grants); err != nil {
		t.Fatal(err)
	}
	different := scope
	different.Allowlist = []string{"audio:other"}
	if _, err := m.EnsureRecordingAudio(app, "", []appconfig.Entitlement{different, grants[1]}); err == nil {
		t.Fatal("changed live permission")
	}
	connect := func() net.Conn {
		t.Helper()
		conn, err := net.Dial("unix", filepath.Join(dir, DataSocketFilename))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err = conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	if ack := exchangeRecord(t, connect(), "speech.transcript"); ack.State != "rejected" {
		t.Fatal("ordinary event permitted")
	}
	subscribe := func(id string) net.Conn {
		t.Helper()
		c := connect()
		req := map[string]any{"version": 1, "type": "recording_audio", "campaign": scope.Campaign, "campaign_revision": scope.Revision, "source_id": id}
		if err := writeDataFrame(c, req); err != nil {
			t.Fatal(err)
		}
		return c
	}
	raw, err := readDataFrame(subscribe("audio:other"))
	var ack dataAck
	if err != nil || json.Unmarshal(raw, &ack) != nil || ack.State != "rejected" {
		t.Fatalf("unapproved mic responded %s: %v", raw, err)
	}

	m.capture.SetSourceProvider(func(context.Context) []data.Source { return []data.Source{{Kind: "audio", ID: mic, Healthy: true}} })
	row, err := m.capture.Start(data.StartOptions{ContinuousCampaign: true, Sources: []string{"applications", mic}, Trigger: data.EpisodeTrigger{
		Reason: "continuous", CampaignName: scope.Campaign, CampaignRevision: scope.Revision}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.capture.Stop(scope.Campaign)
	session, ok := m.capture.ActiveSession(scope.Campaign)
	if !ok {
		t.Fatal("missing capture")
	}
	session.BootID = "synthetic" // Darwin has no Linux boot identity
	first := session.RequestBootNanos + int64(time.Second)
	chunk := []byte{1, 2, 3, 4, 0, 0, 5, 6}
	c := &audioCapture{source: data.Source{ID: mic}, mode: "continuous", session: session, dir: t.TempDir(),
		captureReceipt: func() (int64, int64, int64, error) {
			now := first + pcmDurationNanos(len(chunk)) + int64(audioPipelineDelayEstimate)
			return now, now, now, nil
		}}
	conn := subscribe(mic)
	reader := bufio.NewReader(conn)
	// The first successful subscription frame is PCM, not a separate ack.
	// Send synthetic chunks until the asynchronous accept has completed.
	var expected int64
	for i := 0; i < 100; i++ {
		expected = first + pcmDurationNanos(int(c.segBytes))
		if err := c.handleContinuousChunk(chunk); err != nil {
			t.Fatal(err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if _, err := reader.Peek(4); err == nil {
			break
		}
		if i == 99 {
			t.Fatal("no PCM from approved source")
		}
	}
	defer c.seg.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	header, err := readDataFrame(reader)
	if err != nil {
		t.Fatal(err)
	}
	var frame data.RecordedAudioFrame
	if err := json.Unmarshal(header, &frame); err != nil {
		t.Fatal(err)
	}
	if frame.State != "pcm" || frame.Version != 1 || frame.SourceID != mic || frame.EpisodeID != row.ID || frame.BootID != "synthetic" ||
		frame.ByteSize != len(chunk) || frame.StartBootNanos != expected || frame.EpisodeNanos != expected-session.RequestBootNanos ||
		frame.Channels != 1 || frame.SampleRate != 48000 || frame.Dropped != 0 || bytes.Contains(header, []byte("PCM")) {
		t.Fatalf("unexpected JSON metadata %s", header)
	}
	pcm := make([]byte, frame.ByteSize)
	if _, err := io.ReadFull(reader, pcm); err != nil {
		t.Fatal(err)
	}
	wav, err := os.ReadFile(c.seg.Name())
	if err != nil || len(wav) < 44+len(pcm) || !bytes.Equal(wav[len(wav)-len(pcm):], pcm) || !bytes.Equal(pcm, chunk) {
		t.Fatalf("socket PCM does not match WAV samples: %v", err)
	}
	m.Release(app, "")
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("subscription did not end on revoke: %v", err)
	}
	if _, err := m.EnsureRecordingAudio(app, "", grants); err != nil {
		t.Fatalf("reinstall after release: %v", err)
	}
}

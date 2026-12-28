package containerd

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func studioRecordingStreams() map[string]appconfig.RecordingStream {
	seconds := int64(86400)
	return map[string]appconfig.RecordingStream{
		"events": {Mode: "durable", MediaType: "application/json", Event: "rig"},
		"sensor1": {Mode: "durable", MediaType: "application/protobuf", Schema: "wendy.agent.apps.v1.TimeSeriesBatch",
			TimeSeries: &appconfig.RecordingTimeSeries{Clock: "UNIX", Channels: []appconfig.RecordingChannel{{Name: "x", Type: "float32", Unit: "counts"}}},
			Storage:    &appconfig.RecordingStorage{MaxBytes: 1 << 24, RetentionSeconds: &seconds}},
	}
}

func TestRestoreRecordingDeclarationsAfterAgentRestart(t *testing.T) {
	streams := studioRecordingStreams()
	entitlements := []appconfig.Entitlement{{Type: appconfig.EntitlementEpisodeWrite, Streams: streams}}
	labels := wendyLabels("studio", "forecast", "1", nil, entitlements, "", nil)
	info := containers.Container{Labels: labels}
	option, err := recordingStreamsOption(entitlements)
	if err != nil {
		t.Fatal(err)
	}
	if err := option(t.Context(), nil, &info); err != nil {
		t.Fatal(err)
	}
	next := new(streamAwareDataProvider)
	if err := restoreDataSockets(next, info); err != nil {
		t.Fatal(err)
	}
	if next.app != "studio" || next.service != "forecast" || !reflect.DeepEqual(next.streams, streams) {
		t.Fatalf("restored %d streams, want %d", len(next.streams), len(streams))
	}
}

func TestRecordingStreamsSurviveReplacementBeyondLabelLimit(t *testing.T) {
	streams := studioRecordingStreams()
	for i := range 6 {
		streams[fmt.Sprintf("predictions%d", i)] = appconfig.RecordingStream{Mode: "lightweight", MediaType: "text/csv", Schema: strings.Repeat("a,b=c", 195)}
	}
	entitlements := []appconfig.Entitlement{{Type: appconfig.EntitlementEpisodeWrite, Streams: streams}}
	info := containers.Container{Labels: wendyLabels("demo", "", "1", nil, entitlements, "", nil)}
	apply := func(option containerd.NewContainerOpts) {
		t.Helper()
		if err := option(t.Context(), nil, &info); err != nil {
			t.Fatal(err)
		}
	}
	apply(containerd.WithContainerExtension("unrelated", wrapperspb.String("keep")))
	option, err := recordingStreamsOption(entitlements)
	if err != nil {
		t.Fatal(err)
	}
	apply(option)
	if info.Extensions["unrelated"] == nil || len(info.Extensions[recordingStreamsExtension].GetValue()) <= 4096 {
		t.Fatal("missing or truncated extension")
	}
	// The two in-place container replacements both copy these extensions.
	replaced := containers.Container{Labels: info.Labels}
	if err := copyContainerExtensions(info.Extensions)(t.Context(), nil, &replaced); err != nil {
		t.Fatal(err)
	}
	next := new(streamAwareDataProvider)
	if err := restoreDataSockets(next, replaced); err != nil {
		t.Fatal(err)
	}
	if next.app != "demo" || next.service != "" || !reflect.DeepEqual(next.streams, streams) {
		t.Fatal("changed streams on replacement")
	}
}

type countedDataProvider struct {
	streamAwareDataProvider
	plain int
}

func (p *countedDataProvider) Ensure(string, string) (string, error) { p.plain++; return "", nil }

func TestRecordingStreamsRequireGrantAndPreservePlainSocket(t *testing.T) {
	entitlements := []appconfig.Entitlement{{Type: appconfig.EntitlementEpisodeWrite}}
	info := containers.Container{Labels: wendyLabels("legacy", "", "1", nil, entitlements, "", nil)}
	option, err := recordingStreamsOption(entitlements)
	if err != nil {
		t.Fatal(err)
	}
	if err := option(t.Context(), nil, &info); err != nil {
		t.Fatal(err)
	}
	if len(info.Extensions) > 0 {
		t.Fatal("plain socket stored stream metadata")
	}
	next := new(countedDataProvider)
	if err := restoreDataSockets(next, info); err != nil || next.plain != 1 || next.streams != nil {
		t.Fatal("legacy socket not restored", err)
	}
	entitlements[0].Streams = studioRecordingStreams()
	option, err = recordingStreamsOption(entitlements)
	if err != nil {
		t.Fatal(err)
	}
	if err := option(t.Context(), nil, &info); err != nil {
		t.Fatal(err)
	}
	info.Labels = wendyLabels("legacy", "", "1", nil, nil, "", nil)
	if err := restoreDataSockets(next, info); err != nil || next.plain != 1 || next.streams != nil {
		t.Fatal("metadata must not grant access", err)
	}
}

func TestMalformedRecordingDeclarationsAreNotRestored(t *testing.T) {
	entitlements := []appconfig.Entitlement{{Type: appconfig.EntitlementEpisodeWrite}}
	for _, value := range []any{wrapperspb.String("unexpected type"), wrapperspb.Bytes([]byte("{")), wrapperspb.Bytes([]byte("null")), wrapperspb.Bytes([]byte(`{"data":{"mode":"durable","mediaType":"text/plain"}}`))} {
		info := containers.Container{Labels: wendyLabels("demo", "", "1", nil, entitlements, "", nil)}
		if err := containerd.WithContainerExtension(recordingStreamsExtension, value)(t.Context(), nil, &info); err != nil {
			t.Fatal(err)
		}
		next := new(countedDataProvider)
		if err := restoreDataSockets(next, info); err == nil || next.plain != 0 || next.streams != nil {
			t.Fatal("invalid extension not rejected", err)
		}
	}
}

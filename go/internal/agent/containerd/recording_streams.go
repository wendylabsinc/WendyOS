package containerd

import (
	"context"
	"encoding/json"
	"fmt"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const recordingStreamsExtension = "sh.wendy.recording-streams.v1"

// The episode-write label records the grant, but its comma-separated codec
// cannot represent nested channel schemas. Store the validated declarations
// on this service's container, outside containerd's 4 KiB label limit.
func recordingStreamsOption(entitlements []appconfig.Entitlement) (containerd.NewContainerOpts, error) {
	streams := appconfig.RecordingStreams(entitlements)
	if len(streams) == 0 {
		return func(context.Context, *containerd.Client, *containers.Container) error { return nil }, nil
	}
	if err := appconfig.ValidateRecordingStreams(streams); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(streams)
	if err != nil {
		return nil, err
	}
	return containerd.WithContainerExtension(recordingStreamsExtension, wrapperspb.Bytes(encoded)), nil
}

// Only the persisted grant authorizes listeners. Older containers without an
// extension retain the declarations, if any, recovered from their labels.
func restoreDataSockets(provider AppDataSocketProvider, info containers.Container) error {
	entitlements := parseEntitlementsFromAnnotations(info.Labels)
	if !entitlementsContain(entitlements, appconfig.EntitlementEpisodeWrite) {
		return nil
	}
	if ext, found := info.Extensions[recordingStreamsExtension]; found {
		var encoded wrapperspb.BytesValue
		if ext == nil || typeurl.UnmarshalTo(ext, &encoded) != nil {
			return fmt.Errorf("invalid recording stream extension")
		}
		var streams map[string]appconfig.RecordingStream
		if err := json.Unmarshal(encoded.Value, &streams); err != nil {
			return fmt.Errorf("reading recording streams: %w", err)
		}
		if len(streams) == 0 {
			return fmt.Errorf("empty recording stream extension")
		}
		if err := appconfig.ValidateRecordingStreams(streams); err != nil {
			return err
		}
		entitlements = []appconfig.Entitlement{{Type: appconfig.EntitlementEpisodeWrite, Streams: streams}}
	}
	_, err := ensureDataSockets(provider, info.Labels[labelKeyAppID], info.Labels[labelKeyServiceName], entitlements)
	return err
}

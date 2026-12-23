package appconfig

import (
	"errors"
	"regexp"
	"slices"
)

const RoomTranscriptsAppID = "dev.wendy.room-transcripts"

var (
	recordingCampaign   = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9._-]{0,127}$`)
	recordingRevision   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	recordingMicrophone = regexp.MustCompile(`^audio:[a-zA-Z0-9._:-]{1,249}$`)
	transientMicrophone = regexp.MustCompile(`^audio:[0-9]+$`)
)

// RecordingAudioGrant is also used on restore, when the only authority is
// the set of entitlements persisted with this particular container.
func RecordingAudioGrant(app, service string, grants []Entitlement) (*Entitlement, error) {
	var grant *Entitlement
	var writes int
	for i, e := range grants {
		switch e.Type {
		case EntitlementRecordingAudio:
			if grant != nil {
				return nil, errors.New("duplicate recording-audio entitlement")
			}
			grant = &grants[i]
		case EntitlementEpisodeWrite:
			if len(e.Streams) == 0 {
				writes++
			}
		}
	}
	if grant == nil && app != RoomTranscriptsAppID {
		return nil, nil
	}
	if app != RoomTranscriptsAppID || service != "" || grant == nil || writes != 1 {
		return nil, errors.New("recording-audio requires the single-container room transcription app and episode-write")
	}
	for _, e := range grants {
		switch e.Type {
		case EntitlementRecordingAudio, EntitlementGPU:
		case EntitlementEpisodeWrite:
			if len(e.Streams) > 0 {
				return nil, errors.New("recording-audio cannot open additional streams")
			}
		default:
			return nil, errors.New("room transcription allows only recording-audio, episode-write and GPU access")
		}
	}
	if !recordingCampaign.MatchString(grant.Campaign) || !recordingRevision.MatchString(grant.Revision) {
		return nil, errors.New("recording-audio requires an exact campaign and revision")
	}
	if len(grant.Allowlist) < 1 || len(grant.Allowlist) > 3 {
		return nil, errors.New("recording-audio requires one to three microphones")
	}
	for i, id := range grant.Allowlist {
		if !recordingMicrophone.MatchString(id) || transientMicrophone.MatchString(id) || slices.Contains(grant.Allowlist[:i], id) {
			return nil, errors.New("recording-audio requires distinct stable audio source IDs")
		}
	}
	return grant, nil
}

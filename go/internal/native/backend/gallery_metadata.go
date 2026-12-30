package backend

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/gallery"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type GalleryMetadata = gallery.Metadata

func (b *Backend) GalleryMetadataAt(selector, episode string) (GalleryMetadata, error) {
	return b.GalleryMetadataFor(GalleryTarget{Selector: selector}, episode, false)
}

// GalleryMediaAt reads only the manifest; content filtering never needs event logs.
func (b *Backend) GalleryMediaAt(selector, episode string) (GalleryMetadata, error) {
	return b.GalleryMetadataFor(GalleryTarget{Selector: selector}, episode, true)
}

func (b *Backend) GalleryMetadataFor(target GalleryTarget, episode string, mediaOnly bool) (GalleryMetadata, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, release, err := b.galleryAcquire(ctx, target)
	if err != nil {
		return GalleryMetadata{}, err
	}
	// A malformed recording is not evidence of a broken transport.
	defer release(nil)
	result, err := conn.DataService.Inspect(ctx, &pb.DataInspectRequest{Episode: episode})
	if err != nil {
		return GalleryMetadata{}, err
	}
	if len(result.GetManifestJson()) > visualFileLimit {
		return GalleryMetadata{}, errors.New("recording metadata exceeds limit")
	}
	var manifest data.Manifest
	if err := json.Unmarshal(result.GetManifestJson(), &manifest); err != nil {
		return GalleryMetadata{}, err
	}
	if manifest.ID != episode {
		return GalleryMetadata{}, errors.New("recording identity mismatch")
	}
	if mediaOnly {
		return GalleryMetadata{Types: []string{}, Labels: []string{}, Complete: true,
			ContentKinds: galleryContentKinds(manifest), HasVisualMedia: galleryHasVisualMedia(manifest)}, nil
	}
	var events []byte
	complete := true
	for _, file := range manifest.Files {
		if file.Path != "events.jsonl" {
			continue
		}
		if file.Size > 2<<20 {
			complete = false
			break
		}
		events, err = visualDownload(ctx, conn.DataService, episode, file)
		if err != nil {
			complete = false
		}
		break
	}
	reason := manifest.Trigger.Reason
	if manifest.Trigger.Expression == "manual" {
		reason = "manual"
	}
	metadata := gallery.Analyze(reason, events, complete)
	metadata.Campaign = manifest.Trigger.CampaignName
	metadata.HasVisualMedia = galleryHasVisualMedia(manifest)
	metadata.ContentKinds = galleryContentKinds(manifest)
	return metadata, nil
}

// Inspect stored payloads rather than inferring media from the trigger or name.
func galleryHasVisualMedia(manifest data.Manifest) bool {
	for _, kind := range galleryContentKinds(manifest) {
		if kind == "Video" || kind == "Images" {
			return true
		}
	}
	return false
}

func galleryContentKinds(manifest data.Manifest) []string {
	found := map[string]bool{}
	for _, f := range manifest.Files {
		media := strings.ToLower(strings.TrimSpace(strings.SplitN(f.MediaType, ";", 2)[0]))
		if strings.HasPrefix(media, "video/") {
			found["Video"] = true
		}
		if strings.HasPrefix(media, "image/") {
			found["Images"] = true
		}
		if strings.HasPrefix(media, "audio/") {
			found["Audio"] = true
		}
		if f.Path == "telemetry.jsonl" {
			found["Device stats"] = true
		}
		if f.Path == "events.jsonl" {
			found["Events"] = true
		}
		if strings.HasPrefix(f.Path, "ros2/") {
			found["Robot data"] = true
		}
		if media == "" || media == "application/octet-stream" {
			p := strings.ToLower(f.Path)
			switch {
			case strings.HasSuffix(p, ".mp4"), strings.HasSuffix(p, ".h264"), strings.HasSuffix(p, ".h265"), strings.HasSuffix(p, ".hevc"), strings.HasSuffix(p, ".mov"), strings.HasSuffix(p, ".mjpeg"):
				found["Video"] = true
			case strings.HasSuffix(p, ".jpg"), strings.HasSuffix(p, ".jpeg"), strings.HasSuffix(p, ".png"):
				found["Images"] = true
			case strings.HasSuffix(p, ".wav"):
				found["Audio"] = true
			}
		}
	}
	out := []string{}
	for _, kind := range []string{"Video", "Images", "Audio", "Device stats", "Events", "Robot data"} {
		if found[kind] {
			out = append(out, kind)
		}
	}
	return out
}

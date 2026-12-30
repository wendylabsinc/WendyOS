package backend

import "github.com/wendylabsinc/wendy/go/internal/shared/gallery"

// Keep the original regression test on the same analyzer as the native gallery.
func galleryMetadata(reason string, events []byte, complete bool) gallery.Metadata {
	return gallery.Analyze(reason, events, complete)
}

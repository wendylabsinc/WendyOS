package backend

import (
	"context"
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/recordings"
)

// The archive contains every manifest file, without viewer decimation or
// format conversion. Bag directories and metadata.yaml remain together.
func (b *Backend) ExportVisualEpisode(session uint64, episode string) (string, error) {
	b.mu.Lock()
	if session == 0 || episode == "" {
		b.mu.Unlock()
		return "", errors.New("choose an episode on the connected device")
	}
	conn, err := b.connection(session)
	if err != nil {
		b.mu.Unlock()
		return "", err
	}
	life := b.life
	if life == nil {
		life = context.Background()
	}
	ctx, cancel := context.WithTimeout(life, 30*time.Minute)
	client := conn.DataService
	b.mu.Unlock()
	defer cancel()
	return recordings.Export(ctx, client, episode)
}

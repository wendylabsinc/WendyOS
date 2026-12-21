package services

import (
	"context"
	"sort"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

// Keep only a capture-time boundary, not a second upload queue. Sliding the
// boundary at every refresh would drop the same skipped episodes back into
// a potentially days-long backlog. Manifests remain authoritative on restart.
type hostedUploadOrder struct {
	anchored bool
	from     int64
	fromID   string
	turn     int
}

func (o *hostedUploadOrder) prepare(ctx context.Context, queue []data.Manifest, eligible func(data.Manifest) bool) hostedPending {
	if !o.anchored && len(queue) <= hostedRecentEpisodes {
		return hostedPending{recent: queue}
	}
	// EpisodesAwaitingUpload sorts by capture time. Give simultaneous
	// episodes a consistent position on either side of the boundary, even
	// once the episode that established it has finished uploading.
	sort.Slice(queue, func(i, j int) bool {
		if queue[i].StartedUnixNanos != queue[j].StartedUnixNanos {
			return queue[i].StartedUnixNanos < queue[j].StartedUnixNanos
		}
		return queue[i].ID < queue[j].ID
	})
	o.anchor(ctx, queue, eligible)
	return o.split(queue)
}

func (o *hostedUploadOrder) anchor(ctx context.Context, queue []data.Manifest, eligible func(data.Manifest) bool) {
	if o.anchored || len(queue) <= hostedRecentEpisodes {
		return
	}
	n := 0
	var boundary int
	for i := len(queue) - 1; i >= 0 && ctx.Err() == nil; i-- {
		if !eligible(queue[i]) {
			continue
		}
		if n == hostedRecentEpisodes {
			// Only switch policies once there is actual older work.
			o.anchored = true
			o.from, o.fromID = queue[boundary].StartedUnixNanos, queue[boundary].ID
			return
		}
		n++
		boundary = i
	}
}

type hostedPending struct {
	older, recent []data.Manifest
}

// EpisodesAwaitingUpload and its per-destination subsequences are in capture
// order. Split by the same boundary even after a refresh introduces new work.
func (o hostedUploadOrder) split(queue []data.Manifest) hostedPending {
	if !o.anchored {
		return hostedPending{recent: queue}
	}
	i := sort.Search(len(queue), func(i int) bool {
		return queue[i].StartedUnixNanos > o.from || (queue[i].StartedUnixNanos == o.from && queue[i].ID >= o.fromID)
	})
	return hostedPending{older: queue[:i], recent: queue[i:]}
}

// Assign turns to claims, not connections. Uneven transfer times should not
// determine which part of history receives service. Take the newest on one
// in four turns and the oldest backlog on one in twelve. All other turns
// close recent holes in order. Either side can use spare capacity.
func (q *hostedPending) pop(o hostedUploadOrder, slot int) (data.Manifest, bool) {
	if len(q.older) > 0 && (len(q.recent) == 0 || o.turn == 1) {
		mf := q.older[0]
		q.older = q.older[1:]
		return mf, true
	}
	if len(q.recent) == 0 {
		return data.Manifest{}, false
	}
	newest := slot%2 == 0
	if o.anchored {
		newest = o.turn%hostedStreams == 0
	}
	if newest {
		i := len(q.recent) - 1
		mf := q.recent[i]
		q.recent = q.recent[:i]
		return mf, true
	}
	mf := q.recent[0]
	q.recent = q.recent[1:]
	return mf, true
}

// Rejected candidates and failed dials never spend a turn.
func (o *hostedUploadOrder) claimed() {
	if o.anchored {
		o.turn = (o.turn + 1) % hostedBacklogInterval
	}
}

package rtps

import (
	"net"
	"slices"
	"time"
)

// Discovery is reliable even though our image subscriptions are best effort.
// A maximum sequence number is not an acknowledgement of earlier announcements:
// UDP delivery and late-join history replay can both arrive out of order.
type sequenceRange struct{ first, last SequenceNumber }

type discoverySequences struct {
	advertised  SequenceNumber // highest LastSN seen, even if heartbeats arrive out of order
	lastBase    SequenceNumber
	lastRequest time.Time
	retried     bool // last request was already a deferred retry of the same hole
	retry       *discoveryRetry
	rejectedAt  uint32          // first ACKNACK count that elicited an unusable reply for lastBase
	ranges      []sequenceRange // sorted, disjoint, non-adjacent settled ranges
}

// Coalesce heartbeats received during the ACKNACK cooldown. Only the fallback
// address is needed when no discovery locator has arrived by the deadline.
type discoveryRetry struct {
	timer *time.Timer
	src   *net.UDPAddr
}

func (s *discoverySequences) cancelRetry() {
	if s.retry != nil {
		s.retry.timer.Stop()
		s.retry = nil
	}
}

// Bound bookkeeping for a peer sending arbitrarily sparse sequence numbers.
// Forgetting the highest ranges is safe: they can be requested again, while
// recovery of the earliest hole still makes progress.
const maxDiscoveryRanges = 256

func (s *discoverySequences) add(first, last SequenceNumber) {
	if first < 1 || last < first {
		return
	}
	i := 0
	for i < len(s.ranges) && s.ranges[i].last < first-1 {
		i++
	}
	j := i
	for j < len(s.ranges) && s.ranges[j].first-1 <= last {
		first = min(first, s.ranges[j].first)
		last = max(last, s.ranges[j].last)
		j++
	}
	s.ranges = slices.Replace(s.ranges, i, j, sequenceRange{first, last})
	if s.retry != nil && first <= s.lastBase && last >= s.advertised {
		s.cancelRetry()
	}
	if len(s.ranges) > maxDiscoveryRanges {
		s.ranges = s.ranges[:maxDiscoveryRanges]
	}
}

func (s *discoverySequences) firstMissing(first, last SequenceNumber) (SequenceNumber, bool) {
	for _, r := range s.ranges {
		if r.first > first {
			break
		}
		if r.last >= first {
			if r.last >= last {
				return 0, false
			}
			first = r.last + 1
		}
	}
	return first, first <= last
}

// missing reports holes in a single ACKNACK window. Walk the sorted ranges
// once, even when received and missing sequence numbers alternate.
func (s *discoverySequences) missing(base, last SequenceNumber) []SequenceNumber {
	var missing []SequenceNumber
	ranges := s.ranges
	for offset := SequenceNumber(0); offset < acknackMaxBits && offset <= last-base; offset++ {
		sn := base + offset
		for len(ranges) > 0 && ranges[0].last < sn {
			ranges = ranges[1:]
		}
		if len(ranges) == 0 || sn < ranges[0].first {
			missing = append(missing, sn)
		}
	}
	return missing
}

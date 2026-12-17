package rtps

import "slices"

func historySequenceNumbers(history map[SequenceNumber][]byte) []SequenceNumber {
	available := make([]SequenceNumber, 0, len(history))
	for sn := range history {
		available = append(available, sn)
	}
	slices.Sort(available)
	return available
}

// discoveryHeartbeatLocked synchronizes either SEDP writer. Its first sequence
// number retires unavailable leading history; GAPs retire holes between retained
// announcements. Never reset a writer's sequence counter for a new peer.
// available must be ascending. In ACKNACK replies, name the requesting reader
// in each GAP since some readers ignore undirected GAPs. Keep the final
// heartbeat undirected so readers only answer when they need a replay.
func (p *Participant) discoveryHeartbeatLocked(gapReader, writer uint32, available []SequenceNumber) [][]byte {
	last := p.seqByWriter[writer]
	first := last + 1
	if len(available) > 0 {
		first = available[0]
	}
	var subs [][]byte
	next := first
	for _, sn := range available {
		if sn > next {
			subs = append(subs, buildGap(gapReader, writer, next, sn-1))
		}
		next = sn + 1
	}
	if next <= last {
		subs = append(subs, buildGap(gapReader, writer, next, last))
	}
	p.hbCount[writer]++
	return append(subs, buildHeartbeat(entityUnknown, writer, first, last, p.hbCount[writer], true))
}

func (p *Participant) subscriptionHeartbeatLocked() [][]byte {
	return p.discoveryHeartbeatLocked(entityUnknown, entitySEDPSubWriter, historySequenceNumbers(p.subHistory))
}

// Replay current announcements and offer all retained withdrawals. A peer
// we just discovered may still remember a reader from before its lease expired.
func (p *Participant) subscriptionSyncLocked() [][]byte {
	if len(p.subHistory) == 0 {
		return nil
	}
	current := make([]SequenceNumber, 0, len(p.subAnnounce))
	for _, sn := range p.subAnnounce {
		current = append(current, sn)
	}
	slices.Sort(current)
	out := make([][]byte, 0, len(current)+1)
	for _, sn := range current {
		out = append(out, p.subHistory[sn])
	}
	return append(out, buildMessage(p.prefix, p.subscriptionHeartbeatLocked()...))
}

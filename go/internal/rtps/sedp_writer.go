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
// available must be ascending. The final heartbeat is undirected so a reader
// answers only when it needs a replay, avoiding discovery feedback loops.
func (p *Participant) discoveryHeartbeatLocked(writer uint32, available []SequenceNumber) [][]byte {
	last := p.seqByWriter[writer]
	first := last + 1
	if len(available) > 0 {
		first = available[0]
	}
	var subs [][]byte
	next := first
	for _, sn := range available {
		if sn > next {
			subs = append(subs, buildGap(entityUnknown, writer, next, sn-1))
		}
		next = sn + 1
	}
	if next <= last {
		subs = append(subs, buildGap(entityUnknown, writer, next, last))
	}
	p.hbCount[writer]++
	return append(subs, buildHeartbeat(entityUnknown, writer, first, last, p.hbCount[writer], true))
}

// subscriptionSyncLocked replays active readers and offers retained history.
// A new peer never saw retired readers, so it only needs current announcements;
// existing peers can request recent withdrawals if they missed the disposal.
func (p *Participant) subscriptionSyncLocked(newPeer bool) [][]byte {
	if p.seqByWriter[entitySEDPSubWriter] == 0 {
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
	available := current
	if !newPeer {
		available = historySequenceNumbers(p.subHistory)
	}
	return append(out, buildMessage(p.prefix, p.discoveryHeartbeatLocked(entitySEDPSubWriter, available)...))
}

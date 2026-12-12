package rtps

import (
	"sort"
)

// Active reader announcements stay available for the life of the reader.
// Retain a bounded tail of disposals for peers that missed an unsubscribe;
// older sequence numbers are explicitly retired through HEARTBEAT/GAP.
const maxSubscriptionDisposals = 64

func (p *Participant) retainSubscriptionDisposalLocked(sn SequenceNumber, packet []byte) {
	p.subHistory[sn] = packet
	p.subDisposals = append(p.subDisposals, sn)
	if len(p.subDisposals) > maxSubscriptionDisposals {
		delete(p.subHistory, p.subDisposals[0])
		p.subDisposals = p.subDisposals[1:]
	}
}

func (p *Participant) subscriptionHeartbeatLocked() []byte {
	last := p.seqByWriter[entitySEDPSubWriter]
	first := last
	for sn := range p.subHistory {
		if sn < first {
			first = sn
		}
	}
	p.subHeartbeat++
	return buildMessage(p.prefix, buildHeartbeat(entitySEDPSubReader, entitySEDPSubWriter, first, last, p.subHeartbeat, false))
}

// Replay in sequence order, including explicit gaps for superseded instances.
// Merely resending active DATA leaves a new reliable reader waiting forever
// for the subscriptions from before its publisher restarted.
func (p *Participant) subscriptionReplayLocked() [][]byte {
	if len(p.subHistory) == 0 {
		return nil
	}
	seqs := make([]SequenceNumber, 0, len(p.subHistory))
	for sn := range p.subHistory {
		seqs = append(seqs, sn)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	packets := make([][]byte, 0, len(seqs)+2)
	next := SequenceNumber(1)
	for _, sn := range seqs {
		if sn > next {
			packets = append(packets, buildMessage(p.prefix, buildGap(entitySEDPSubReader, entitySEDPSubWriter, next, sn-1)))
		}
		packets = append(packets, p.subHistory[sn])
		next = sn + 1
	}
	packets = append(packets, p.subscriptionHeartbeatLocked())
	return packets
}

// Only known discovery peers may request our subscription history. A request
// is bounded to the RTPS 256-bit window, directed to our builtin writer, and
// answered at the peer's advertised listening locator (never its output port).
func (p *Participant) handleSubscriptionAck(prefix GUIDPrefix, ack *AcknackSubmessage) {
	if ack.ReaderID != entitySEDPSubReader {
		return
	}
	count := ack.Count
	p.mu.Lock()
	defer p.mu.Unlock()
	locators, known := p.peers[prefix]
	if !known {
		return
	}
	if previous, seen := p.subAckCount[prefix]; seen && int32(count-previous) <= 0 {
		return
	}
	p.subAckCount[prefix] = count
	last := p.seqByWriter[entitySEDPSubWriter]
	var packets [][]byte
	for _, sn := range ack.Missing {
		if sn > last {
			continue
		}
		if packet, ok := p.subHistory[sn]; ok {
			packets = append(packets, packet)
		} else {
			packets = append(packets, buildMessage(p.prefix, buildInfoDst(prefix), buildGap(entitySEDPSubReader, entitySEDPSubWriter, sn, sn)))
		}
	}
	// An empty acknowledgement must not start an ACK/HEARTBEAT reply loop.
	if len(packets) == 0 {
		return
	}
	packets = append(packets, p.subscriptionHeartbeatLocked())
	for _, packet := range packets {
		for _, locator := range locators {
			if addr, ok := locator.UDPAddr(); ok {
				p.sendTo(addr, packet)
			}
		}
	}
}

package rtps

import (
	"cmp"
	"slices"
)

// A participant has two discovery writers. One announces its subscriptions,
// and every participant has it; the other announces its publications, and
// only a publishing participant has it. Peers read both reliably and in
// order, starting at sequence number 1. A peer that turns up after the first
// announcement, or that loses one, therefore acts on nothing later until it
// is told what became of every number before it. A HEARTBEAT names the range
// it can ask for, and its ACKNACK asks for what it lacks of that range.
//
// This file is the writer side of that exchange for subscription
// announcements, and the part of it that both writers share.

// subscription is one of our readers as peers have been told of it.
type subscription struct {
	// payload is the SubscriptionBuiltinTopicData describing the reader.
	payload []byte
	// sn is the sequence number of the announcement in force.
	sn SequenceNumber
}

// resendable lists, in order, the sequence numbers a discovery writer can
// still resend.
func resendable(history map[SequenceNumber][]byte) []SequenceNumber {
	out := make([]SequenceNumber, 0, len(history))
	for sn := range history {
		out = append(out, sn)
	}
	slices.Sort(out)
	return out
}

// announcerHeartbeatLocked builds the submessages that tell a reader of one
// of our discovery writers which announcements it can ask for: a HEARTBEAT
// from the first available sequence number to the newest one used, after a
// GAP for each run in between that is not available. available must be
// ascending. The heartbeat is addressed to no reader in particular and marked
// final, so only a reader that is missing something answers it.
//
// reader is the reader the GAPs name: entityUnknown for every reader, or the
// one whose ACKNACK is being answered, which needs an INFO_DST for its
// participant before them. CycloneDDS drops a GAP that does not name one of
// its readers, so only the answer to its ACKNACK gets it past a number that
// can no longer be sent.
func (p *Participant) announcerHeartbeatLocked(writer, reader uint32, available []SequenceNumber) [][]byte {
	last := p.seqByWriter[writer]
	first := last + 1
	if len(available) > 0 {
		first = available[0]
	}
	var subs [][]byte
	next := first
	for _, sn := range available {
		if sn > next {
			subs = append(subs, buildGap(reader, writer, next, sn-1))
		}
		next = sn + 1
	}
	if next <= last {
		subs = append(subs, buildGap(reader, writer, next, last))
	}
	p.hbCount[writer]++
	return append(subs, buildHeartbeat(entityUnknown, writer, first, last, p.hbCount[writer], true))
}

// announceSubscriptionLocked gives a subscription the next sequence number
// and returns its announcement, which stays resendable under that number.
func (p *Participant) announceSubscriptionLocked(sub *subscription) []byte {
	p.seqByWriter[entitySEDPSubWriter]++
	sub.sn = p.seqByWriter[entitySEDPSubWriter]
	dgram := buildMessage(p.prefix, buildData(entityUnknown, entitySEDPSubWriter, sub.sn, sub.payload))
	p.subHistory[sub.sn] = dgram
	return dgram
}

// subscriptionsLocked returns the subscriptions in force in the order they
// were last announced.
func (p *Participant) subscriptionsLocked() []*subscription {
	out := make([]*subscription, 0, len(p.subAnnounce))
	for _, sub := range p.subAnnounce {
		out = append(out, sub)
	}
	slices.SortFunc(out, func(a, b *subscription) int { return cmp.Compare(a.sn, b.sn) })
	return out
}

// subscriptionHeartbeatLocked is the datagram that tells peers which
// subscription announcements they can ask for. That is always one run of
// sequence numbers with none missing, so it carries no GAP: see Unsubscribe.
func (p *Participant) subscriptionHeartbeatLocked() []byte {
	return buildMessage(p.prefix, p.announcerHeartbeatLocked(entitySEDPSubWriter, entityUnknown, resendable(p.subHistory))...)
}

// subscriptionSyncLocked returns the datagrams that bring peers' view of our
// readers up to date, or nothing when this participant has never subscribed:
// the announcement of every subscription in force, then the heartbeat. A
// single announcement is one UDP datagram, so one that was lost is repeated
// here, and the heartbeat lets a reader ask for whatever else it lacks.
func (p *Participant) subscriptionSyncLocked() [][]byte {
	if p.seqByWriter[entitySEDPSubWriter] == 0 {
		return nil
	}
	inForce := p.subscriptionsLocked()
	out := make([][]byte, 0, len(inForce)+1)
	for _, sub := range inForce {
		out = append(out, p.subHistory[sub.sn])
	}
	return append(out, p.subscriptionHeartbeatLocked())
}

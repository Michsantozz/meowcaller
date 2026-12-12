package rtp

import (
	"bytes"
	"encoding/binary"
	"sort"
)

// Inbound video FEC: the receiving half of fec.go.
//
// A WhatsApp peer protects its video with repair packets (payload type RtpPayloadTypeVideoFEC)
// that follow the packets they protect. Reassembly reads packets strictly in arrival order and
// gives up on a picture the moment one of its packets is missing, before the repair that could
// rebuild it arrives. So the packets behind a sequence gap are held here, briefly, until the gap
// is filled -- by a late packet or one rebuilt from a repair packet -- or the hold runs out and
// the gap is skipped. Without a gap nothing is held and nothing is delayed.
//
// Everything here works on plaintext RTP packets: the header as it arrived (CSRCs and extension
// included) followed by the decrypted payload, which is what a repair packet's parity covers.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs

const (
	// FECHoldMs is the longest a packet waits behind a gap, in milliseconds, counted from its own
	// arrival. It is a local latency policy, not a verified WhatsApp Web timeout. It lets
	// reordered originals fill a gap even before any repair packet has been seen; repair spans
	// can also cross picture boundaries.
	FECHoldMs uint64 = 100
	// fecHoldMax is the most packets held behind gaps, so a burst cannot grow the hold without
	// bound.
	fecHoldMax = 128
	// fecRecentMax is the packets kept for rebuilding: well past the widest span a repair
	// packet's mask names.
	fecRecentMax = 256
	// fecPendingMax is the repair packets kept while two or more of their packets are still
	// missing, waiting for a late one to arrive so a single parity can rebuild the other.
	fecPendingMax = 32
	// fecRestartJump is a forward jump that marks a restarted stream, not a gap worth waiting on.
	fecRestartJump int16 = 1000
)

// InboundFECStats is what InboundFEC did since the last TakeStats. Counts only.
type InboundFECStats struct {
	// RepairsReceived counts repair packets received for the stream being reassembled.
	RepairsReceived uint32
	// PacketsRecovered counts lost packets rebuilt from a repair packet and handed on.
	PacketsRecovered uint32
	// ParityMatched counts repair packets that arrived with their whole group present and whose
	// parity matched it: evidence that packets are kept in the form the sender protected.
	ParityMatched uint32
	// ParityMismatched is the same, with parity that did not match. Recovery cannot work while
	// these dominate.
	ParityMismatched uint32
	// RepairsInsufficient counts repair packets given up on with two or more of their group still
	// missing, which one parity cannot rebuild.
	RepairsInsufficient uint32
	// RepairsLate counts repair packets whose one missing packet was no longer wanted: already
	// skipped.
	RepairsLate uint32
	// RecoveredRejected counts rebuilt packets that did not look like the video packet they
	// replace, and were dropped.
	RecoveredRejected uint32
	// GapsSkipped counts gaps given up on: the hold ran out with the packet still missing, or the
	// stream jumped past it.
	GapsSkipped uint32
	// PacketsSkipped counts the packets in those gaps.
	PacketsSkipped uint32
	// PacketsLate counts packets that arrived behind what was already handed on -- a repeat, an
	// original already rebuilt, or one whose gap was skipped -- and were dropped. Reassembly has
	// moved past them, and an old fragment fed to it cuts off the NAL it is rebuilding.
	PacketsLate uint32
	// PacketsHeld counts packets that waited behind a gap rather than going straight on.
	PacketsHeld uint32
	// PacketsFilledLate counts received originals that arrived while packets after them were
	// held, and so filled a gap without a repair packet.
	PacketsFilledLate uint32
}

// Add folds other into s, saturating each counter.
func (s *InboundFECStats) Add(other InboundFECStats) {
	saturatingAdd(&s.RepairsReceived, other.RepairsReceived)
	saturatingAdd(&s.PacketsRecovered, other.PacketsRecovered)
	saturatingAdd(&s.ParityMatched, other.ParityMatched)
	saturatingAdd(&s.ParityMismatched, other.ParityMismatched)
	saturatingAdd(&s.RepairsInsufficient, other.RepairsInsufficient)
	saturatingAdd(&s.RepairsLate, other.RepairsLate)
	saturatingAdd(&s.RecoveredRejected, other.RecoveredRejected)
	saturatingAdd(&s.GapsSkipped, other.GapsSkipped)
	saturatingAdd(&s.PacketsSkipped, other.PacketsSkipped)
	saturatingAdd(&s.PacketsLate, other.PacketsLate)
	saturatingAdd(&s.PacketsHeld, other.PacketsHeld)
	saturatingAdd(&s.PacketsFilledLate, other.PacketsFilledLate)
}

func saturatingAdd(counter *uint32, n uint32) {
	if *counter > ^uint32(0)-n {
		*counter = ^uint32(0)
		return
	}
	*counter += n
}

// ReleasedPacket is a packet handed on to reassembly.
type ReleasedPacket struct {
	// Packet is plaintext: the header as it arrived, then the whole decrypted payload. It shares
	// storage with what the hold keeps for rebuilding, so it must not be modified.
	Packet []byte
	// Rebuilt reports a packet rebuilt from a repair packet rather than received.
	Rebuilt bool
}

type fecHeldPacket struct {
	sequence uint16
	packet   []byte
	rebuilt  bool
	// since is when it started waiting.
	since uint64
}

type fecKeptPacket struct {
	sequence uint16
	packet   []byte
}

type fecPendingRepair struct {
	since   uint64
	payload []byte
}

// InboundFEC holds one stream's inbound video packets behind a sequence gap and rebuilds lost
// ones from repair packets. Times are milliseconds on any monotonic clock the caller keeps.
// The zero value is ready to use. Not safe for concurrent use.
type InboundFEC struct {
	// expected is the next sequence number reassembly expects, once a packet has arrived.
	expected    uint16
	hasExpected bool
	// held is the packets after a gap, ordered by sequence number.
	held []fecHeldPacket
	// recent is the stream's recent packets, newest last, for rebuilding.
	recent []fecKeptPacket
	// pending is the repair packets still short of a packet, with when each arrived.
	pending []fecPendingRepair
	stats   InboundFECStats
}

// fecDistance is the signed distance from from to to, across the sequence number wrap.
func fecDistance(from, to uint16) int16 {
	return int16(to - from)
}

// Reset forgets the stream, keeping the counters: the next packet starts a new one.
func (f *InboundFEC) Reset() {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L109-L114
	*f = InboundFEC{stats: f.stats}
}

// TakeStats returns the counters since the last call and starts them again from zero.
func (f *InboundFEC) TakeStats() InboundFECStats {
	stats := f.stats
	f.stats = InboundFECStats{}
	return stats
}

// Deadline is when the oldest held packet's hold runs out, if a packet is held: Poll is due then.
func (f *InboundFEC) Deadline() (uint64, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L120-L128
	if len(f.held) == 0 {
		return 0, false
	}
	oldest := f.held[0].since
	for _, held := range f.held[1:] {
		oldest = min(oldest, held.since)
	}
	if oldest > ^uint64(0)-FECHoldMs {
		return ^uint64(0), true
	}
	return oldest + FECHoldMs, true
}

// Poll gives up on gaps whose hold ran out though nothing arrived since. It returns the packets
// reassembly may take now, in order.
func (f *InboundFEC) Poll(now uint64) []ReleasedPacket {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L130-L136
	return f.expire(now, nil)
}

// Arrive takes one received video packet, plaintext, and keeps it: the caller must not modify
// it afterwards. It returns the packets reassembly may take now, in order.
func (f *InboundFEC) Arrive(now uint64, sequence uint16, packet []byte) []ReleasedPacket {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L138-L145
	ready := f.place(now, sequence, packet, false, nil)
	ready = f.retryPending(now, ready)
	return f.expire(now, ready)
}

// Repair takes one repair packet's payload, already decrypted, for the video stream ssrc. It
// returns the packets reassembly may take now, the rebuilt one among them.
func (f *InboundFEC) Repair(now uint64, ssrc uint32, payload []byte) []ReleasedPacket {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L147-L167
	var ready []ReleasedPacket
	if header, _, ok := ParseFECHeader(payload); ok && header.ProtectedSSRC == ssrc {
		saturatingAdd(&f.stats.RepairsReceived, 1)
		var short bool
		ready, short = f.attempt(now, payload, true, ready)
		if short {
			if len(f.pending) == fecPendingMax {
				f.pending[0] = fecPendingRepair{}
				f.pending = f.pending[1:]
				saturatingAdd(&f.stats.RepairsInsufficient, 1)
			}
			f.pending = append(f.pending, fecPendingRepair{since: now, payload: bytes.Clone(payload)})
		}
		ready = f.retryPending(now, ready)
	}
	return f.expire(now, ready)
}

// place hands a received or rebuilt packet on if it is next, holds it behind a gap, or drops it
// if reassembly is already past it.
func (f *InboundFEC) place(now uint64, sequence uint16, packet []byte, rebuilt bool, ready []ReleasedPacket) []ReleasedPacket {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L169-L229
	f.remember(sequence, packet)
	if !f.hasExpected {
		f.expected, f.hasExpected = sequence+1, true
		return append(ready, ReleasedPacket{Packet: packet, Rebuilt: rebuilt})
	}
	ahead := fecDistance(f.expected, sequence)
	switch {
	case ahead == 0:
		if !rebuilt && len(f.held) > 0 {
			saturatingAdd(&f.stats.PacketsFilledLate, 1)
		}
		ready = append(ready, ReleasedPacket{Packet: packet, Rebuilt: rebuilt})
		f.expected = sequence + 1
		return f.drain(ready)
	case ahead < 0:
		// Kept above for parity checks; reassembly has moved past it.
		saturatingAdd(&f.stats.PacketsLate, 1)
		return ready
	case ahead >= fecRestartJump:
		// The stream restarted rather than paused: nothing is worth waiting for, but the packets
		// it skipped are as lost as an expired gap's, and are counted as one.
		saturatingAdd(&f.stats.GapsSkipped, 1)
		if skipped := uint32(ahead); skipped > uint32(len(f.held)) {
			saturatingAdd(&f.stats.PacketsSkipped, skipped-uint32(len(f.held)))
		}
		for _, held := range f.held {
			ready = append(ready, ReleasedPacket{Packet: held.packet, Rebuilt: held.rebuilt})
		}
		clear(f.held)
		f.held = f.held[:0]
		f.expected = sequence + 1
		return append(ready, ReleasedPacket{Packet: packet, Rebuilt: rebuilt})
	default:
		expected := f.expected
		at := sort.Search(len(f.held), func(i int) bool {
			return fecDistance(expected, f.held[i].sequence) >= ahead
		})
		if at < len(f.held) && f.held[at].sequence == sequence {
			saturatingAdd(&f.stats.PacketsLate, 1)
			return ready
		}
		f.held = append(f.held, fecHeldPacket{})
		copy(f.held[at+1:], f.held[at:])
		f.held[at] = fecHeldPacket{sequence: sequence, packet: packet, rebuilt: rebuilt, since: now}
		saturatingAdd(&f.stats.PacketsHeld, 1)
		return ready
	}
}

// attempt rebuilds from a repair packet if exactly one of its group is missing. first is its
// arrival; later attempts are retries of one already counted. short reports a repair still two
// or more packets short, worth another try when a packet arrives.
func (f *InboundFEC) attempt(now uint64, payload []byte, first bool, ready []ReleasedPacket) (_ []ReleasedPacket, short bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L231-L297
	header, _, ok := ParseFECHeader(payload)
	if !ok {
		return ready, false
	}
	var group [][]byte
	var missing []uint16
	for _, sequence := range header.Protected() {
		if packet := f.kept(sequence); packet != nil {
			group = append(group, packet)
		} else {
			missing = append(missing, sequence)
		}
	}
	wanted := func(sequence uint16) bool {
		return f.hasExpected && fecDistance(f.expected, sequence) >= 0
	}
	switch len(missing) {
	case 0:
		if first && len(group) > 0 {
			// Nothing to rebuild: check the parity instead, by rebuilding one we have.
			rebuilt, ok := RecoverFECPacket(payload, group[1:])
			if ok && bytes.Equal(rebuilt, group[0]) {
				saturatingAdd(&f.stats.ParityMatched, 1)
			} else {
				saturatingAdd(&f.stats.ParityMismatched, 1)
			}
		} else if first {
			saturatingAdd(&f.stats.ParityMismatched, 1)
		}
		return ready, false
	case 1:
		lost := missing[0]
		if !wanted(lost) {
			saturatingAdd(&f.stats.RepairsLate, 1)
			return ready, false
		}
		rebuilt, ok := RecoverFECPacket(payload, group)
		if ok && fecPlausible(rebuilt, lost, header.ProtectedSSRC) {
			saturatingAdd(&f.stats.PacketsRecovered, 1)
			return f.place(now, lost, rebuilt, true, ready), false
		}
		saturatingAdd(&f.stats.RecoveredRejected, 1)
		return ready, false
	default:
		for _, sequence := range missing {
			if wanted(sequence) {
				return ready, true
			}
		}
		saturatingAdd(&f.stats.RepairsLate, 1)
		return ready, false
	}
}

// retryPending tries the waiting repair packets again, until none rebuilds anything more.
func (f *InboundFEC) retryPending(now uint64, ready []ReleasedPacket) []ReleasedPacket {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L299-L317
	for {
		recovered := f.stats.PacketsRecovered
		for i := 0; i < len(f.pending); {
			var short bool
			ready, short = f.attempt(now, f.pending[i].payload, false, ready)
			if short {
				i++
				continue
			}
			f.pending = append(f.pending[:i], f.pending[i+1:]...)
		}
		if f.stats.PacketsRecovered == recovered {
			return ready
		}
	}
}

// kept is the packet kept for rebuilding with that sequence number, or nil.
func (f *InboundFEC) kept(sequence uint16) []byte {
	for _, kept := range f.recent {
		if kept.sequence == sequence {
			return kept.packet
		}
	}
	return nil
}

func (f *InboundFEC) remember(sequence uint16, packet []byte) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L319-L327
	if f.kept(sequence) != nil {
		return
	}
	if len(f.recent) == fecRecentMax {
		f.recent[0] = fecKeptPacket{}
		f.recent = f.recent[1:]
	}
	f.recent = append(f.recent, fecKeptPacket{sequence: sequence, packet: packet})
}

// drain hands on the held packets that now follow without a gap.
func (f *InboundFEC) drain(ready []ReleasedPacket) []ReleasedPacket {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L329-L344
	for f.hasExpected && len(f.held) > 0 && f.held[0].sequence == f.expected {
		held := f.held[0]
		f.held[0] = fecHeldPacket{}
		f.held = f.held[1:]
		ready = append(ready, ReleasedPacket{Packet: held.packet, Rebuilt: held.rebuilt})
		f.expected++
	}
	return ready
}

// expire gives up on gaps once the oldest packet behind them has waited its hold, or too much is
// held; and on repair packets that waited as long. Each packet waits from its own arrival, so
// several gaps in a row do not add their holds up.
func (f *InboundFEC) expire(now uint64, ready []ReleasedPacket) []ReleasedPacket {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L346-L371
	for f.hasExpected && len(f.held) > 0 {
		deadline, _ := f.Deadline()
		if now < deadline && len(f.held) <= fecHoldMax {
			break
		}
		first := f.held[0].sequence
		skipped := max(fecDistance(f.expected, first), 0)
		saturatingAdd(&f.stats.GapsSkipped, 1)
		saturatingAdd(&f.stats.PacketsSkipped, uint32(skipped))
		f.expected = first
		ready = f.drain(ready)
	}
	for len(f.pending) > 0 && now >= f.pending[0].since && now-f.pending[0].since >= FECHoldMs {
		f.pending[0] = fecPendingRepair{}
		f.pending = f.pending[1:]
		saturatingAdd(&f.stats.RepairsInsufficient, 1)
	}
	return ready
}

// fecPlausible reports whether a rebuilt packet is the video packet it replaces: the right stream
// and sequence number, the H.264 payload type, and a header that leaves a payload.
func fecPlausible(packet []byte, sequence uint16, ssrc uint32) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L374-L383
	if len(packet) <= rtpFixedLen || packet[0]>>6 != rtpVersion || packet[1]&0x7f != RtpPayloadTypeH264 ||
		binary.BigEndian.Uint16(packet[2:4]) != sequence || binary.BigEndian.Uint32(packet[8:12]) != ssrc {
		return false
	}
	headerLen, ok := RtpHeaderByteLength(packet)
	return ok && headerLen < len(packet)
}

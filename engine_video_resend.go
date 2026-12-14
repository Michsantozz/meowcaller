package meowcaller

import (
	"encoding/binary"
	"time"

	"github.com/purpshell/meowcaller/rtp"
)

const (
	// sentVideoHistorySize is how many of our latest video packets are kept for retransmission:
	// a second or more of video at the rates a call sends, longer than a NACK takes to come back.
	sentVideoHistorySize = 512
	// maxVideoResends bounds how often one packet is sent again, so a peer that keeps asking
	// cannot turn one packet into a stream of them.
	maxVideoResends = 2
)

type sentVideoPacket struct {
	sequence uint16
	packet   []byte
	resends  uint8
}

// sentVideoHistory is our latest video packets, protected, in the order they were sent.
//
// Kept protected rather than re-protected on demand: a retransmission is the same packet
// again, with the same sequence number and SRTP index, which a receiver that never got the
// first one accepts as an ordinary late arrival.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/358e0ad3/wacore/src/voip/engine.rs (SentVideoHistory)
type sentVideoHistory struct {
	packets []sentVideoPacket // ring, oldest at head
	head    int
}

func (h *sentVideoHistory) record(packet []byte) {
	if len(packet) < 4 {
		return
	}
	entry := sentVideoPacket{sequence: binary.BigEndian.Uint16(packet[2:4]), packet: packet}
	if len(h.packets) < sentVideoHistorySize {
		h.packets = append(h.packets, entry)
		return
	}
	h.packets[h.head] = entry
	h.head = (h.head + 1) % sentVideoHistorySize
}

func (h *sentVideoHistory) reset() {
	h.packets = h.packets[:0]
	h.head = 0
}

// resend returns the packet with sequence if it is still held and has not been sent again
// too often.
func (h *sentVideoHistory) resend(sequence uint16) []byte {
	if len(h.packets) == 0 {
		return nil
	}
	first := h.packets[h.head%len(h.packets)].sequence
	index := int(sequence - first)
	if index >= len(h.packets) {
		return nil
	}
	entry := &h.packets[(h.head+index)%len(h.packets)]
	if entry.sequence != sequence || entry.resends >= maxVideoResends {
		return nil
	}
	entry.resends++
	return entry.packet
}

// recordSentLocked keeps a video packet that reached the wire for the peer's NACKs. A repair
// packet is never asked for again, and a group call's packets belong to an SRTP epoch a rekey
// retires, so neither is kept. The caller holds mu.
func (vs *videoSender) recordSentLocked(packet []byte) {
	if vs.inGroup != nil && vs.inGroup() {
		return
	}
	if len(packet) < 2 || packet[1]&0x7f == rtp.RtpPayloadTypeVideoFEC {
		return
	}
	vs.sent.record(packet)
}

// resend answers the peer's NACKs: the packets it names go out again, paced like any other
// video. Nothing is sent while video is off the wire.
func (vs *videoSender) resend(sequences []uint16) {
	if vs == nil || len(sequences) == 0 {
		return
	}
	vs.paceMu.Lock()
	defer vs.paceMu.Unlock()
	vs.mu.Lock()
	ch := vs.ch
	var packets [][]byte
	if ch != nil && vs.active && !vs.sendGated {
		for _, sequence := range sequences {
			if packet := vs.sent.resend(sequence); packet != nil {
				packets = append(packets, packet)
			}
		}
	}
	vs.nacked += uint64(len(sequences))
	first := vs.resent == 0 && len(packets) > 0
	vs.resent += uint64(len(packets))
	vs.mu.Unlock()
	if first {
		vs.log.Info().Int("asked", len(sequences)).Int("resent", len(packets)).
			Msg("peer asked for lost video packets again, first retransmission")
	}
	for _, packet := range packets {
		now := time.Since(vs.epoch)
		if wait := vs.pacer.wait(now); wait > 0 {
			time.Sleep(wait)
			now = time.Since(vs.epoch)
		}
		if _, err := ch.Send(packet); err != nil {
			return
		}
		vs.pacer.record(now, len(packet))
	}
}

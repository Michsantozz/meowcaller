package rtp

// H.264 RTP packetization/depacketization (RFC 6184) for WhatsApp video calls.
//
// Ported from WaCalls (jotadev66, MIT) feat/video-calls — the upstream sibling
// pure-Go WhatsApp VoIP stack whose video support this is based on. See CREDITS in
// README. Each function carries a // Source of truth: permalink to the WaCalls origin, except
// the access unit timestamp (h264PictureKey), which follows whatsapp-rust's depacketizer.

import "math"

const (
	h264StapAType = 24 // STAP-A aggregation packet NAL type (RFC 6184 §5.7.1)
	h264FuaType   = 28 // FU-A fragmentation unit NAL type (RFC 6184 §5.8)
	mtuPayloadMax = 800

	maxFuReassemblyBytes = 4 << 20
	maxAccessUnitBytes   = 8 << 20
)

// AUHasIDR reports whether an Annex-B access unit contains an IDR NAL unit.
func AUHasIDR(au []byte) bool {
	for _, nalu := range SplitAnnexB(au) {
		if len(nalu) > 0 && nalu[0]&0x1f == 5 {
			return true
		}
	}
	return false
}

// PackageH264NALU splits one NAL unit into RTP payloads: a single payload when it fits
// the MTU budget, else FU-A fragments.
func PackageH264NALU(nalu []byte) [][]byte {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L11-L55
	if len(nalu) == 0 {
		return nil
	}

	if len(nalu) <= mtuPayloadMax {
		out := make([]byte, len(nalu))
		copy(out, nalu)
		return [][]byte{out}
	}
	naluHeader := nalu[0]
	fbitAndNri := naluHeader & 0xE0
	originalType := naluHeader & 0x1F
	fuIndicator := fbitAndNri | h264FuaType

	body := nalu[1:]
	fragSize := mtuPayloadMax - 2

	var out [][]byte
	offset := 0
	for offset < len(body) {
		end := offset + fragSize
		if end > len(body) {
			end = len(body)
		}
		chunk := body[offset:end]

		fuHeader := originalType
		if offset == 0 {
			fuHeader |= 0x80
		}
		if end == len(body) {
			fuHeader |= 0x40
		}

		pkt := make([]byte, 2+len(chunk))
		pkt[0] = fuIndicator
		pkt[1] = fuHeader
		copy(pkt[2:], chunk)
		out = append(out, pkt)

		offset = end
	}
	return out
}

// PackageH264STAPA aggregates several small NAL units into one STAP-A payload, or nil
// when there are fewer than two or the aggregate would exceed the MTU budget.
func PackageH264STAPA(nalus [][]byte) []byte {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L57-L88
	if len(nalus) < 2 {
		return nil
	}
	total := 1
	var maxNri byte
	for _, n := range nalus {
		if len(n) == 0 || len(n) > 0xFFFF {
			return nil
		}
		total += 2 + len(n)
		if total > mtuPayloadMax {
			return nil
		}
		nri := n[0] & 0x60
		if nri > maxNri {
			maxNri = nri
		}
	}

	out := make([]byte, total)
	out[0] = maxNri | h264StapAType
	offset := 1
	for _, n := range nalus {
		out[offset] = byte(len(n) >> 8)
		out[offset+1] = byte(len(n))
		offset += 2
		copy(out[offset:], n)
		offset += len(n)
	}
	return out
}

// SplitAnnexB splits an Annex-B byte stream (00 00 01 / 00 00 00 01 start codes) into
// its constituent NAL units, trimming trailing zero bytes before each start code.
func SplitAnnexB(data []byte) [][]byte {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L90-L116
	var nalus [][]byte
	start := -1
	i := 0
	for i < len(data) {
		sc := annexBStartCodeLen(data, i)
		if sc > 0 {
			if start >= 0 {
				end := i
				for end > start && data[end-1] == 0 {
					end--
				}
				if end > start {
					nalus = append(nalus, data[start:end])
				}
			}
			i += sc
			start = i
			continue
		}
		i++
	}
	if start >= 0 && start < len(data) {
		nalus = append(nalus, data[start:])
	}
	return nalus
}

// annexBStartCodeLen returns the length (3 or 4) of an Annex-B start code at offset, or 0.
func annexBStartCodeLen(data []byte, offset int) int {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L118-L129
	if offset+3 < len(data) &&
		data[offset] == 0 && data[offset+1] == 0 &&
		data[offset+2] == 0 && data[offset+3] == 1 {
		return 4
	}
	if offset+2 < len(data) &&
		data[offset] == 0 && data[offset+1] == 0 && data[offset+2] == 1 {
		return 3
	}
	return 0
}

// H264Depacketizer reassembles H.264 NAL units from RFC 6184 RTP payloads (single NAL,
// STAP-A, FU-A), carrying FU-A fragment state across packets.
type H264Depacketizer struct {
	fuBuf    []byte
	fuType   byte
	fuNriF   byte
	fuActive bool
	overflow bool
}

// h264TicksPerMs is H.264's RTP clock in ticks per millisecond (RFC 6184 §5.1: 90 kHz).
const h264TicksPerMs = 90

// h264PictureKey is the picture an access unit holds: its RTP timestamp and, where the sender
// sends one, its media time offset, from which the access unit's own timestamp is derived.
//
// The RTP timestamp alone does not always name a picture: an iPhone sender was observed sending
// a new picture on the previous picture's RTP timestamp, its offset one frame interval later
// (+65 to +70 ms at 15 fps). Pictures here end on their marker, so such a picture is still its
// own access unit; the key gives it a timestamp of its own, its RTP timestamp moved by its
// offset's advance over the first picture on that timestamp, so two pictures on one RTP
// timestamp still reach playout a frame interval apart.
type h264PictureKey struct {
	timestamp uint32
	// offset is the media time offset of the picture's first packet.
	offset    int16
	hasOffset bool
	// baseOffset is the offset of the first picture on this RTP timestamp, which the output
	// timestamp is measured from.
	baseOffset    int16
	hasBaseOffset bool
	// minAdvance is the least the output timestamp is moved past the RTP timestamp: one tick past
	// the picture before it on the same RTP timestamp, so pictures whose offsets say otherwise, or
	// that carry none, still come out in order and on timestamps of their own.
	minAdvance int32
}

func newH264PictureKey(timestamp uint32, offset int16, hasOffset bool) h264PictureKey {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/h264.rs#L526-L535
	return h264PictureKey{timestamp: timestamp, offset: offset, hasOffset: hasOffset, baseOffset: offset, hasBaseOffset: hasOffset}
}

// nextOnTimestamp is the next picture on this one's RTP timestamp.
func (k h264PictureKey) nextOnTimestamp(offset int16, hasOffset bool) h264PictureKey {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/h264.rs#L537-L545
	next := k
	next.offset, next.hasOffset = offset, hasOffset
	next.minAdvance = k.advance()
	if next.minAdvance < math.MaxInt32 {
		next.minAdvance++
	}
	return next
}

// advance is how far, in RTP ticks, the output timestamp lies past the RTP timestamp.
func (k h264PictureKey) advance() int32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/h264.rs#L547-L554
	var byOffset int32
	if k.hasOffset && k.hasBaseOffset {
		byOffset = (int32(k.offset) - int32(k.baseOffset)) * h264TicksPerMs
	}
	return max(byOffset, k.minAdvance)
}

// outputTimestamp is the access unit's own timestamp on the 90 kHz clock.
func (k h264PictureKey) outputTimestamp() uint32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/h264.rs#L556-L561
	return k.timestamp + uint32(k.advance())
}

// H264AccessUnitAssembler reconstructs complete Annex-B access units while
// withholding damaged interframes until an IDR restores decoder state.
type H264AccessUnitAssembler struct {
	depacketizer   H264Depacketizer
	accessUnit     []byte
	expectedSeq    uint16
	hasSequence    bool
	keyframeNeeded bool
	// picture is the access unit being assembled, keyed from its first packet; last is the one
	// the latest marker closed, which a picture on the same RTP timestamp is told apart from.
	picture    h264PictureKey
	hasPicture bool
	last       h264PictureKey
	hasLast    bool
}

// Push consumes one ordered RTP payload and returns a complete, decodable access
// unit when the marker closes the frame.
func (a *H264AccessUnitAssembler) Push(sequence uint16, marker bool, payload []byte) ([]byte, bool, bool) {
	accessUnit, _, complete, recoveryNeeded := a.PushWithTimeOffset(sequence, 0, 0, false, marker, payload)
	return accessUnit, complete, recoveryNeeded
}

// PushWithTimeOffset is Push for a packet with its RTP timestamp and, when hasOffset, the
// sender's media time offset (WhatsApp's video RTP extension element 6, see
// ParseWhatsappMediaTimeOffset). A complete access unit comes with its own timestamp on the
// 90 kHz clock: its RTP timestamp, moved past the access unit before it when the two share one
// (see h264PictureKey).
func (a *H264AccessUnitAssembler) PushWithTimeOffset(sequence uint16, timestamp uint32, offset int16, hasOffset bool, marker bool, payload []byte) (accessUnit []byte, outputTimestamp uint32, complete bool, recoveryNeeded bool) {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L138-L210
	if a.hasSequence && sequence != a.expectedSeq {
		recoveryNeeded = !a.keyframeNeeded
		a.depacketizer = H264Depacketizer{}
		a.accessUnit = nil
		a.keyframeNeeded = true
		// The packet after a gap begins whatever it is part of afresh.
		a.hasPicture = false
	}
	a.hasSequence = true
	a.expectedSeq = sequence + 1
	if !a.hasPicture {
		// An access unit that begins on the RTP timestamp of the one the last marker closed is
		// the next picture on that timestamp: packets reach here in order, so it was sent after
		// that picture's marker.
		// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/h264.rs#L823-L858
		if a.hasLast && a.last.timestamp == timestamp {
			a.picture = a.last.nextOnTimestamp(offset, hasOffset)
		} else {
			a.picture = newH264PictureKey(timestamp, offset, hasOffset)
		}
		a.hasPicture = true
	}

	for _, nalu := range a.depacketizer.Depacketize(payload) {
		if len(a.accessUnit)+4+len(nalu) > maxAccessUnitBytes {
			recoveryNeeded = recoveryNeeded || !a.keyframeNeeded
			a.depacketizer = H264Depacketizer{}
			a.accessUnit = nil
			a.keyframeNeeded = true
			break
		}
		a.accessUnit = append(a.accessUnit, 0x00, 0x00, 0x00, 0x01)
		a.accessUnit = append(a.accessUnit, nalu...)
	}
	if a.depacketizer.overflow {
		recoveryNeeded = recoveryNeeded || !a.keyframeNeeded
		a.depacketizer = H264Depacketizer{}
		a.accessUnit = nil
		a.keyframeNeeded = true
	}
	if !marker {
		return nil, 0, false, recoveryNeeded
	}

	accessUnit = a.accessUnit
	a.accessUnit = nil
	a.depacketizer = H264Depacketizer{}
	picture := a.picture
	a.last, a.hasLast, a.hasPicture = picture, true, false
	if len(accessUnit) == 0 {
		return nil, 0, false, recoveryNeeded
	}
	if a.keyframeNeeded {
		if !AUHasIDR(accessUnit) {
			return nil, 0, false, recoveryNeeded
		}
		a.keyframeNeeded = false
	}
	return accessUnit, picture.outputTimestamp(), true, recoveryNeeded
}

// Depacketize consumes one RTP payload and returns the NAL units it produced (zero for a
// mid-fragment, one for single/FU-A completion, many for STAP-A).
func (d *H264Depacketizer) Depacketize(payload []byte) [][]byte {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L138-L210
	if len(payload) < 1 {
		return nil
	}
	naluType := payload[0] & 0x1F
	fbitAndNri := payload[0] & 0xE0

	switch {
	case naluType >= 1 && naluType <= 23:
		d.fuActive = false
		out := make([]byte, len(payload))
		copy(out, payload)
		return [][]byte{out}

	case naluType == h264StapAType:
		d.fuActive = false
		body := payload[1:]
		var out [][]byte
		for len(body) >= 2 {
			size := int(body[0])<<8 | int(body[1])
			body = body[2:]
			if size <= 0 || size > len(body) {
				return out
			}
			nalu := make([]byte, size)
			copy(nalu, body[:size])
			out = append(out, nalu)
			body = body[size:]
		}
		return out

	case naluType == h264FuaType:
		if len(payload) < 2 {
			d.fuActive = false
			return nil
		}
		fuHeader := payload[1]
		startBit := fuHeader & 0x80
		endBit := fuHeader & 0x40
		origType := fuHeader & 0x1F
		body := payload[2:]

		if startBit != 0 {
			if 1+len(body) > maxFuReassemblyBytes {
				d.fuActive = false
				d.fuBuf = d.fuBuf[:0]
				d.overflow = true
				return nil
			}
			d.fuActive = true
			d.fuType = origType
			d.fuNriF = fbitAndNri
			d.fuBuf = append(d.fuBuf[:0], fbitAndNri|origType)
			d.fuBuf = append(d.fuBuf, body...)
		} else if d.fuActive {
			if len(d.fuBuf)+len(body) > maxFuReassemblyBytes {
				d.fuActive = false
				d.fuBuf = d.fuBuf[:0]
				d.overflow = true
				return nil
			}
			d.fuBuf = append(d.fuBuf, body...)
		} else {
			return nil
		}

		if endBit != 0 && d.fuActive {
			d.fuActive = false
			out := make([]byte, len(d.fuBuf))
			copy(out, d.fuBuf)
			d.fuBuf = d.fuBuf[:0]
			return [][]byte{out}
		}
		return nil

	default:
		d.fuActive = false
		return nil
	}
}

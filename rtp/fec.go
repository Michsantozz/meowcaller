package rtp

import "encoding/binary"

// Video forward error correction, as WhatsApp's clients send it in a 1:1 call.
//
// The format is FlexFEC (draft-ietf-payload-flexible-fec-scheme-03, WebRTC's flexfec-03) in
// WhatsApp's layout: one protected stream, its SSRC, base sequence number and a flexible mask. A
// repair packet is the XOR parity of a group of video packets, so a receiver missing any ONE
// packet of the group rebuilds it from the others and the repair packet, without a
// retransmission or a keyframe. An iPhone never asks for a retransmission and depends on it.
//
// The sender writes only the two-byte mask (a group spans at most 15 sequence numbers). The
// receiving half, FECHeader and RecoverFECPacket, reads every mask length a peer may send;
// fec_receive.go holds a receiver's packets behind a gap until one of them rebuilds the lost one.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/15d30b5/wacore/src/voip/fec.rs

const (
	// RtpPayloadTypeVideoFEC is the RTP payload type of WhatsApp's video FEC stream.
	RtpPayloadTypeVideoFEC uint8 = 103
	// VideoFECSlotWord is the relay stream slot of the video stream's FEC.
	VideoFECSlotWord uint32 = 3

	// fecMaxGroup is the most sequence numbers one repair packet's two-byte mask names.
	fecMaxGroup = 15
	// fecHeaderLen is the repair header for one protected stream and a two-byte mask.
	fecHeaderLen = 20
	// rtpFixedLen is the RTP fixed header the parity does not cover past its first eight bytes
	// (the sequence number comes from the mask, the SSRC from the repair header).
	rtpFixedLen = 12
	// fecFixedLen is the repair header from R/F through the reserved word, before the stream
	// block; fecStreamLen is one protected stream's SSRC and base sequence number.
	fecFixedLen  = 12
	fecStreamLen = 6
)

// fecMaskBlockBits is each mask block's width in mask bits after its k bit, and fecMaskLens the
// mask's length in bytes with one, two and three blocks.
var (
	fecMaskBlockBits = [3]int{15, 31, 63}
	fecMaskLens      = [3]int{2, 6, 14}
)

// VideoFECConfig says how much forward error correction a 1:1 call sends with its video.
//
// A group is CleanGroup video packets while the peer reports at most LossThreshold of our video
// lost, and LossyGroup once it reports more; both are clamped to 2..8. Groups are interleaved
// CleanInterleave or LossyInterleave deep (clamped to 1..8): a span of depth times the group size
// consecutive packets is dealt round-robin to depth groups, so a burst of up to depth consecutive
// losses costs each group at most one packet, which its repair packet rebuilds.
type VideoFECConfig struct {
	Enabled bool
	// Video packets per FEC packet on a clean path, and while the peer reports loss.
	CleanGroup, LossyGroup uint8
	// The RTCP fraction lost (in 256ths) above which the lossy values apply. 5 is about 2%.
	LossThreshold uint8
	// Groups interleaved in one span on a clean path, and while the peer reports loss.
	CleanInterleave, LossyInterleave uint8
}

// DefaultVideoFECConfig is what WhatsApp's own clients were measured sending.
func DefaultVideoFECConfig() VideoFECConfig {
	return VideoFECConfig{Enabled: true, CleanGroup: 8, LossyGroup: 4, LossThreshold: 5, CleanInterleave: 2, LossyInterleave: 3}
}

func rtpIdentity(packet []byte) (sequence uint16, ssrc uint32, ok bool) {
	if len(packet) < rtpFixedLen {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(packet[2:4]), binary.BigEndian.Uint32(packet[8:12]), true
}

// fecParity is the running XOR parity of one group of packets of one stream.
type fecParity struct {
	head         [8]byte
	length       uint16
	body         []byte
	count        int
	sequenceBase uint16
	ssrc         uint32
	// Bit i: sequenceBase + i is folded in.
	mask uint16
}

// add folds in one plaintext RTP packet, header and extension included. False, and nothing
// folded in, for a packet too short to be RTP, too long for the 16-bit length, or past what the
// mask names from the group's first packet.
func (p *fecParity) add(packet []byte) bool {
	sequence, ssrc, ok := rtpIdentity(packet)
	if !ok {
		return false
	}
	body := packet[rtpFixedLen:]
	if len(body) > 0xffff {
		return false
	}
	if p.count == 0 {
		p.sequenceBase, p.ssrc = sequence, ssrc
	}
	bit := sequence - p.sequenceBase
	if bit >= fecMaxGroup {
		return false
	}
	for i := range p.head {
		p.head[i] ^= packet[i]
	}
	p.length ^= uint16(len(body))
	if len(p.body) < len(body) {
		p.body = append(p.body, make([]byte, len(body)-len(p.body))...)
	}
	for i, b := range body {
		p.body[i] ^= b
	}
	p.mask |= 1 << bit
	p.count++
	return true
}

func (p *fecParity) reset() {
	p.head = [8]byte{}
	p.length, p.count, p.mask = 0, 0, 0
	p.body = p.body[:0]
}

// take returns the repair payload (header and parity) for the packets folded in so far and
// starts a fresh group; nil for an empty group.
func (p *fecParity) take() []byte {
	if p.count == 0 {
		return nil
	}
	out := make([]byte, fecHeaderLen, fecHeaderLen+len(p.body))
	// R=0, F=0, then the recovery of P, X and CC; M and PT; the length and the timestamp.
	out[0] = p.head[0] & 0x3f
	out[1] = p.head[1]
	binary.BigEndian.PutUint16(out[2:4], p.length)
	copy(out[4:8], p.head[4:8])
	out[8] = 1 // one protected stream, then 24 reserved bits
	binary.BigEndian.PutUint32(out[12:16], p.ssrc)
	binary.BigEndian.PutUint16(out[16:18], p.sequenceBase)
	// The k bit (1: the mask ends here), then mask bit 0 first.
	bits := uint16(0x8000)
	for i := 0; i < fecMaxGroup; i++ {
		if p.mask&(1<<i) != 0 {
			bits |= 1 << (14 - i)
		}
	}
	binary.BigEndian.PutUint16(out[18:20], bits)
	out = append(out, p.body...)
	p.reset()
	return out
}

// EncodeFECPayload is the repair payload protecting packets: plaintext RTP packets of one stream
// with consecutive sequence numbers, lowest first. Nil for an empty group, a gap, more packets
// than one mask names, or a packet that is not RTP.
func EncodeFECPayload(packets [][]byte) []byte {
	var parity fecParity
	for _, packet := range packets {
		sequence, ssrc, ok := rtpIdentity(packet)
		if !ok {
			return nil
		}
		if parity.count != 0 && (ssrc != parity.ssrc || sequence != parity.sequenceBase+uint16(parity.count)) {
			return nil
		}
		if !parity.add(packet) {
			return nil
		}
	}
	return parity.take()
}

// fecMaxSpan is the longest span depth interleaved groups can cover while every group's mask
// stays two bytes long: group 0's last member, depth*(members-1) past its first, is the farthest.
func fecMaxSpan(depth int) int {
	return depth * ((fecMaxGroup-1)/depth + 1)
}

// VideoFECSender groups one stream's outbound video packets and produces repair payloads.
//
// Packets are taken in spans of spanSize consecutive packets, dealt round-robin to depth groups.
// A span always closes on a packet of the access unit being sent, and its repair packets go out
// right behind that packet, so a receiver waiting on a picture's packets does not also wait on
// the next picture. A small access unit's packets carry over into the next until there are
// enough for a span; a large one is cut into several spans of about the same size, or, where
// those would take a mask past two bytes, into whole spans with the rest carried over.
//
// Not safe for concurrent use.
type VideoFECSender struct {
	config       VideoFECConfig
	fractionLost uint8
	// One parity per interleaved group of the current span; its length is the span's depth.
	groups    []fecParity
	spanCount int
	spanBase  uint16
	spanSSRC  uint32
	// The size of each span the current access unit closes, counting packets carried over.
	plan []int
}

func NewVideoFECSender(config VideoFECConfig) *VideoFECSender {
	return &VideoFECSender{config: config}
}

// ObserveLoss takes the fraction (in 256ths) of our video the peer's latest RTCP report lost.
func (s *VideoFECSender) ObserveLoss(fractionLost uint8) { s.fractionLost = fractionLost }

func (s *VideoFECSender) lossy() bool { return s.fractionLost > s.config.LossThreshold }

func (s *VideoFECSender) depth() int {
	wanted := s.config.CleanInterleave
	if s.lossy() {
		wanted = s.config.LossyInterleave
	}
	return int(min(max(wanted, 1), 8))
}

func (s *VideoFECSender) spanSize() int {
	wanted := s.config.CleanGroup
	if s.lossy() {
		wanted = s.config.LossyGroup
	}
	depth := s.depth()
	return min(depth*int(min(max(wanted, 2), 8)), fecMaxSpan(depth))
}

// GroupSize is the video packets per repair packet at the moment.
func (s *VideoFECSender) GroupSize() int { return s.spanSize() / s.depth() }

// BeginAccessUnit plans the spans for an access unit of packets packets, before its first is pushed.
func (s *VideoFECSender) BeginAccessUnit(packets int) {
	s.plan = s.plan[:0]
	if !s.config.Enabled {
		return
	}
	span, depth := s.spanSize(), s.depth()
	// A new loss reading can shrink the target below the carried span, or change its depth.
	if s.spanCount >= span || (s.spanCount != 0 && len(s.groups) != depth) {
		s.resetSpan()
	}
	total := s.spanCount + packets
	if total < span {
		return
	}
	spans := total / span
	if (total+spans-1)/spans <= fecMaxSpan(depth) {
		// Even spans, the last ending with the access unit.
		each, extra := total/spans, total%spans
		for i := 0; i < spans; i++ {
			size := each
			if i < extra {
				size++
			}
			s.plan = append(s.plan, size)
		}
		return
	}
	// Even spans would take a mask past two bytes: whole spans instead, the rest carried over.
	for i := 0; i < spans; i++ {
		s.plan = append(s.plan, span)
	}
}

func (s *VideoFECSender) resetSpan() {
	for i := range s.groups {
		s.groups[i].reset()
	}
	s.spanCount = 0
}

// Reset drops the span and the plan in progress (a renumbered stream, a gated sender).
func (s *VideoFECSender) Reset() {
	s.resetSpan()
	s.plan = s.plan[:0]
}

// Push adds one plaintext RTP packet of the planned access unit. When it closes a span it
// returns the span's repair payloads, which go on the wire right after it in this order.
func (s *VideoFECSender) Push(packet []byte) [][]byte {
	if !s.config.Enabled {
		return nil
	}
	sequence, ssrc, ok := rtpIdentity(packet)
	if !ok {
		s.Reset()
		return nil
	}
	if s.spanCount != 0 && (ssrc != s.spanSSRC || sequence != s.spanBase+uint16(s.spanCount)) {
		// A renumbered stream, or packets that never reached us: the span cannot be completed.
		s.Reset()
	}
	if s.spanCount == 0 {
		s.spanBase, s.spanSSRC = sequence, ssrc
		depth := s.depth()
		for len(s.groups) < depth {
			s.groups = append(s.groups, fecParity{})
		}
		s.groups = s.groups[:depth]
	}
	depth := len(s.groups)
	if !s.groups[s.spanCount%depth].add(packet) {
		s.Reset()
		return nil
	}
	s.spanCount++
	if len(s.plan) == 0 && s.spanCount >= s.spanSize() {
		s.resetSpan()
		return nil
	}
	if len(s.plan) == 0 || s.plan[0] != s.spanCount {
		return nil
	}
	s.plan = s.plan[1:]
	// Keep a full interleave depth between the last media packet of each group and its repair,
	// including when the span ends partway through a round.
	first := s.spanCount % depth
	s.spanCount = 0
	repairs := make([][]byte, 0, depth)
	for i := 0; i < depth; i++ {
		if repair := s.groups[(first+i)%depth].take(); repair != nil {
			repairs = append(repairs, repair)
		}
	}
	return repairs
}

// EncodeVideoFECHeader is the RTP header of one repair packet for a span that last (a video
// packet's header) closed: the timestamp of that packet, always the marker, and the same header
// extension minus its frame information, which describes a picture and this packet is not one.
func EncodeVideoFECHeader(last *RtpHeader, ssrc uint32, sequence uint16) []byte {
	out := make([]byte, rtpFixedLen, rtpFixedLen+16)
	out[0] = rtpVersion << 6
	out[1] = 0x80 | RtpPayloadTypeVideoFEC
	binary.BigEndian.PutUint16(out[2:4], sequence)
	binary.BigEndian.PutUint32(out[4:8], last.Timestamp)
	binary.BigEndian.PutUint32(out[8:12], ssrc)
	if ext := last.VideoExtension; ext != nil {
		out[0] |= 0x10
		out = binary.BigEndian.AppendUint16(out, WhatsappRtpExtensionProfile)
		out = binary.BigEndian.AppendUint16(out, 3)
		out = append(out, 0x51)
		out = binary.BigEndian.AppendUint16(out, ext.InitialBandwidth)
		out = append(out, 0x61)
		out = binary.BigEndian.AppendUint16(out, uint16(ext.ShortOffset))
		out = append(out, 0x91)
		out = binary.BigEndian.AppendUint16(out, ext.TransportSequence)
		out = append(out, 0, 0, 0)
	}
	return out
}

// FECHeader is a parsed repair header for one protected stream.
type FECHeader struct {
	Padding   bool
	Extension bool
	CSRCCount uint8
	Marker    bool
	// PayloadType is the XOR of the protected packets' payload types.
	PayloadType uint8
	// Length is the XOR of the protected packets' lengths minus the 12-byte RTP fixed header.
	Length        uint16
	Timestamp     uint32
	ProtectedSSRC uint32
	SequenceBase  uint16
	// Mask bit i (word i/64, bit i%64) set: the packet with sequence number SequenceBase+i is
	// protected. The longest mask names 109 packets.
	Mask [2]uint64
}

// ParseFECHeader parses the repair header at the start of a repair payload and returns it with
// its length. ok is false for a retransmission (R=1), a fixed-offset mask (F=1), any number of
// protected streams but one, or a mask whose last k bit is missing.
func ParseFECHeader(data []byte) (header FECHeader, length int, ok bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec.rs#L140-L200
	offset := fecFixedLen + fecStreamLen
	if len(data) < offset || data[0]&0xc0 != 0 || data[8] != 1 {
		return FECHeader{}, 0, false
	}
	blocks := 0
	for {
		if blocks == len(fecMaskLens) {
			return FECHeader{}, 0, false
		}
		start := 0
		if blocks > 0 {
			start = fecMaskLens[blocks-1]
		}
		end := fecMaskLens[blocks]
		if len(data) < offset+end {
			return FECHeader{}, 0, false
		}
		blocks++
		// The k bit leads the block just read; 1 ends the mask.
		if data[offset+start]&0x80 != 0 {
			break
		}
	}
	// Walk the bit string, most significant bit first, k bits skipped: mask bit 0 first.
	position, index := 0, 0
	for _, width := range fecMaskBlockBits[:blocks] {
		position++ // the k bit
		for i := 0; i < width; i++ {
			if data[offset+position/8]&(0x80>>(position%8)) != 0 {
				header.Mask[index/64] |= 1 << (index % 64)
			}
			position++
			index++
		}
	}
	header.Padding = data[0]&0x20 != 0
	header.Extension = data[0]&0x10 != 0
	header.CSRCCount = data[0] & 0x0f
	header.Marker = data[1]&0x80 != 0
	header.PayloadType = data[1] & 0x7f
	header.Length = binary.BigEndian.Uint16(data[2:4])
	header.Timestamp = binary.BigEndian.Uint32(data[4:8])
	header.ProtectedSSRC = binary.BigEndian.Uint32(data[12:16])
	header.SequenceBase = binary.BigEndian.Uint16(data[16:18])
	return header, offset + fecMaskLens[blocks-1], true
}

// Protected lists the sequence numbers the header protects, lowest mask bit first.
func (h FECHeader) Protected() []uint16 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec.rs#L202-L207
	var out []uint16
	for bit := 0; bit < 128; bit++ {
		if h.Mask[bit/64]>>(bit%64)&1 != 0 {
			out = append(out, h.SequenceBase+uint16(bit))
		}
	}
	return out
}

// RecoverFECPacket rebuilds the one packet of a group that did not arrive, from the repair
// payload and the other packets of its group (plaintext RTP, any order, none modified). ok is
// false unless exactly one protected packet is missing from received.
func RecoverFECPacket(payload []byte, received [][]byte) ([]byte, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec.rs#L322-L378
	header, headerLen, ok := ParseFECHeader(payload)
	if !ok {
		return nil, false
	}
	protected := header.Protected()
	isProtected := func(sequence uint16) bool {
		for _, p := range protected {
			if p == sequence {
				return true
			}
		}
		return false
	}
	sequenceOf := func(packet []byte) (uint16, bool) {
		sequence, ssrc, ok := rtpIdentity(packet)
		return sequence, ok && ssrc == header.ProtectedSSRC
	}
	var lost uint16
	missing := 0
	for _, sequence := range protected {
		found := false
		for _, packet := range received {
			if got, ok := sequenceOf(packet); ok && got == sequence {
				found = true
				break
			}
		}
		if !found {
			lost = sequence
			missing++
		}
	}
	if missing != 1 {
		return nil, false
	}
	var head [8]byte
	head[0] = payload[0] & 0x3f
	head[1] = payload[1]
	copy(head[4:8], payload[4:8])
	length := header.Length
	body := append([]byte(nil), payload[headerLen:]...)
	for _, packet := range received {
		sequence, ok := sequenceOf(packet)
		if !ok || !isProtected(sequence) {
			continue
		}
		for i := range head {
			head[i] ^= packet[i]
		}
		tail := packet[rtpFixedLen:]
		if len(tail) > 0xffff || len(body) < len(tail) {
			return nil, false
		}
		length ^= uint16(len(tail))
		for i, b := range tail {
			body[i] ^= b
		}
	}
	if int(length) > len(body) {
		return nil, false
	}
	out := make([]byte, 0, rtpFixedLen+int(length))
	out = append(out, rtpVersion<<6|head[0]&0x3f, head[1])
	out = binary.BigEndian.AppendUint16(out, lost)
	out = append(out, head[4:8]...)
	out = binary.BigEndian.AppendUint32(out, header.ProtectedSSRC)
	return append(out, body[:length]...), true
}

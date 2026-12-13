package rtp

import (
	"bytes"
	"encoding/binary"

	"github.com/purpshell/meowcaller/srtp"
	"github.com/rs/zerolog"
)

// RTP WARP framing: WhatsApp's 16-byte speech / 20-byte DTX headers (extension
// profile 0xdebe), Opus payload classifiers, and the send-side sequencer.

const (
	RtpPayloadTypeOpus uint8 = 120
	// RtpPayloadTypeMlowRed is MLow's SplitRed redundancy payload type (`mlow-red-1`): its
	// payload is a RED wrapper the decoder must depack before the MLow frame.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/wacore/src/voip/rtp.rs#L13-L14
	RtpPayloadTypeMlowRed uint8 = 121
	// RtpPayloadTypeAppData carries protobuf call reactions and other RTC app data.
	RtpPayloadTypeAppData uint8 = 119
	// RtpPayloadTypeH264 is the WhatsApp video (H.264) RTP payload type, used to demux
	// video off the relay. Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/core/types.go#L44
	RtpPayloadTypeH264          uint8  = 97
	WhatsappRtpExtensionProfile uint16 = 0xdebe
	WhatsappRtpHeaderSize       int    = 16
	WhatsappRtpHeaderDtxSize    int    = 20
	WhatsappVideoRtpHeaderSize  int    = 28
	WhatsappRtpExtensionDtxWord uint32 = 0x30010000
	VideoMediaFrameInfoIDR      uint8  = 0x08
	VideoMediaFrameInfoDelta    uint8  = 0x20

	rtpVersion          = 2
	srtpAuthTagLen      = 10
	srtpAuthTagLenShort = 4
)

// OpusPrimingFrame1 is the Android first priming frame (18 bytes).
var OpusPrimingFrame1 = [18]byte{
	0x12, 0x36, 0x26, 0x2b, 0x4a, 0xc8, 0x2b, 0x09, 0xc9, 0x1f, 0x34, 0xc2, 0xd6, 0x7a, 0x01, 0x73,
	0x1b, 0x2e,
}

// OpusPrimingFrame1Wasm is the WASM/Web caller priming frame (24 bytes).
var OpusPrimingFrame1Wasm = [24]byte{
	0x32, 0x36, 0x26, 0x2b, 0x4a, 0xcb, 0x1b, 0x5f, 0xba, 0x91, 0x68, 0x7e, 0xb8, 0x50, 0x93, 0x58,
	0xe6, 0xd0, 0xa3, 0xa9, 0xd7, 0x1d, 0x81, 0x8c,
}

// OpusPrimingFrame2 is the second priming frame (5 bytes).
var OpusPrimingFrame2 = [5]byte{0x90, 0xb8, 0x14, 0x14, 0xc4}

// IsWhatsappOpusRtpPayload reports whether the payload type is WhatsApp Opus.
func IsWhatsappOpusRtpPayload(payloadType uint8) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L28-L30
	return payloadType == RtpPayloadTypeOpus || payloadType == RtpPayloadTypeMlowRed
}

// IsOpusDtxPayload reports DTX / comfort-noise frames (RFC 0x10, mlow 0x90, warmup).
func IsOpusDtxPayload(payload []byte) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L33-L46
	switch len(payload) {
	case 0:
		return false
	case 1:
		return payload[0] == 0x10 || payload[0] == 0x88 || payload[0] == 0x90
	default:
		if len(payload) > 15 {
			return false
		}
		b0 := payload[0]
		if (b0&0xf8) == 0x08 || b0 == 0x0a {
			return true
		}
		return (b0&0xf0) == 0x30 && len(payload) <= 6
	}
}

// IsNativeOpusDtxPayload reports a native Opus DTX / comfort-noise frame by libopus's rule: any
// payload of one or two bytes, or a short frame of the comfort-noise shapes. A call on native
// Opus classifies its outbound frames with this, not with IsOpusDtxPayload, which carries MLow's
// one-byte SID values and leaves a two-byte libopus DTX packet as speech.
func IsNativeOpusDtxPayload(payload []byte) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L135-L150
	switch n := len(payload); {
	case n == 0:
		return false
	case n <= 2:
		return true
	case n <= 15:
		b0 := payload[0]
		if (b0&0xf8) == 0x08 || b0 == 0x0a {
			return true
		}
		return (b0&0xf0) == 0x30 && n <= 6
	default:
		return false
	}
}

// AcceptsAudioPayloadType reports whether payloadType carries audio for a call whose audio runs
// on native Opus (nativeOpus) or on the MLow profile. Native Opus has PT 120 only; MLow's RED
// type 121 belongs to the MLow profile and is not audio a native Opus decoder can read.
func AcceptsAudioPayloadType(payloadType uint8, nativeOpus bool) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/audio_format.rs#L156-L161
	if nativeOpus {
		return payloadType == RtpPayloadTypeOpus
	}
	return IsWhatsappOpusRtpPayload(payloadType)
}

// IsOpusMlowSpeechPayload reports mlow speech frames (20ms 0x48..0x4f or 60ms 0x50..0x57).
func IsOpusMlowSpeechPayload(payload []byte) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L49-L55
	if len(payload) < 18 {
		return false
	}
	b0 := payload[0]
	return (b0&0xf8) == 0x48 || (b0&0xf8) == 0x50
}

// IsOpusPrimingPayload reports whether the payload equals a priming frame.
func IsOpusPrimingPayload(payload []byte) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L57-L59
	return bytes.Equal(payload, OpusPrimingFrame1[:]) || bytes.Equal(payload, OpusPrimingFrame2[:])
}

// EstimateSrtpRtpWireBytes estimates the on-wire SRTP size (header + opus + tag).
func EstimateSrtpRtpWireBytes(opusPayload []byte) int {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L62-L79
	dtx := IsOpusDtxPayload(opusPayload)
	headerSize := WhatsappRtpHeaderSize
	if dtx {
		headerSize = WhatsappRtpHeaderDtxSize
	}
	shortTag := (dtx && headerSize == WhatsappRtpHeaderDtxSize) ||
		(!dtx && headerSize == WhatsappRtpHeaderSize &&
			(IsOpusPrimingPayload(opusPayload) || len(opusPayload) <= 18))
	tagLen := srtpAuthTagLen
	if shortTag {
		tagLen = srtpAuthTagLenShort
	}
	return headerSize + len(opusPayload) + tagLen
}

// VideoRtpExtension is WhatsApp's video RTP metadata extension set.
type VideoRtpExtension struct {
	MediaFrameInfo    uint8
	FrameNumber       *uint16
	InitialBandwidth  uint16
	ShortOffset       int16
	TransportSequence uint16
}

// DisplayOrientation returns the CVO receiver rotation as clockwise quarter turns.
func (e *VideoRtpExtension) DisplayOrientation() int {
	// Source of truth: https://www.etsi.org/deliver/etsi_ts/126100_126199/126114/15.05.00_60/ts_126114v150500p.pdf
	return int(e.MediaFrameInfo & 0x03)
}

func (e *VideoRtpExtension) encode() []byte {
	frameInfoLength := 1
	if e.FrameNumber != nil {
		frameInfoLength = 3
	}
	ext := make([]byte, 0, 16)
	ext = append(ext, 0x30|byte(frameInfoLength-1), e.MediaFrameInfo)
	if e.FrameNumber != nil {
		ext = binary.BigEndian.AppendUint16(ext, *e.FrameNumber)
	}
	ext = append(ext, 0x51)
	ext = binary.BigEndian.AppendUint16(ext, e.InitialBandwidth)
	ext = append(ext, 0x61)
	ext = binary.BigEndian.AppendUint16(ext, uint16(e.ShortOffset))
	ext = append(ext, 0x91)
	ext = binary.BigEndian.AppendUint16(ext, e.TransportSequence)
	for len(ext)%4 != 0 {
		ext = append(ext, 0)
	}
	return ext
}

// RtpHeader is the fixed RTP header plus an optional 0xdebe extension.
type RtpHeader struct {
	Marker         bool
	PayloadType    uint8
	SequenceNumber uint16
	Timestamp      uint32
	Ssrc           uint32
	ExtensionWord  *uint32            // nil = no audio extension word
	VideoExtension *VideoRtpExtension // nil = no video extension block
}

// ByteSize is the on-wire header size.
func (h *RtpHeader) ByteSize() int {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L93-L99
	if h.VideoExtension != nil {
		return WhatsappRtpHeaderSize + len(h.VideoExtension.encode())
	}
	if h.ExtensionWord != nil {
		return WhatsappRtpHeaderDtxSize
	}
	return WhatsappRtpHeaderSize
}

// RtpHeaderByteLength returns the full on-wire header size (12 + CSRC + ext); ok=false if malformed.
func RtpHeaderByteLength(data []byte, log ...zerolog.Logger) (int, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L103-L127
	lg := pickLog(log)
	if len(data) < 12 {
		lg.Trace().Int("packet_bytes", len(data)).Msg("rtp header length: packet too short for fixed header")
		return 0, false
	}
	if (data[0]>>6)&0x03 != rtpVersion {
		lg.Trace().Int("packet_bytes", len(data)).Msg("rtp header length: not version 2")
		return 0, false
	}
	cc := int(data[0] & 0x0f)
	headerLen := 12 + cc*4
	if len(data) < headerLen {
		lg.Trace().Int("packet_bytes", len(data)).Int("csrc_count", cc).Msg("rtp header length: packet shorter than CSRC list")
		return 0, false
	}
	hasExtension := (data[0]>>4)&1 == 1
	if hasExtension {
		if len(data) < headerLen+4 {
			lg.Trace().Int("packet_bytes", len(data)).Msg("rtp header length: packet shorter than extension header")
			return 0, false
		}
		extWords := (int(data[headerLen+2]) << 8) | int(data[headerLen+3])
		headerLen += 4 + extWords*4
		if len(data) < headerLen {
			lg.Trace().Int("packet_bytes", len(data)).Int("ext_words", extWords).Msg("rtp header length: packet shorter than extension words")
			return 0, false
		}
	}
	lg.Trace().Int("packet_bytes", len(data)).Int("header_bytes", headerLen).Int("csrc_count", cc).Bool("extension", hasExtension).Msg("rtp header length resolved")
	return headerLen, true
}

// RtpExtensionProfileAndData returns the extension profile and word-aligned payload.
func RtpExtensionProfileAndData(data []byte) (uint16, []byte, bool) {
	if len(data) < 12 || (data[0]>>6)&0x03 != rtpVersion {
		return 0, nil, false
	}
	extensionOffset := 12 + int(data[0]&0x0f)*4
	if len(data) < extensionOffset || data[0]&0x10 == 0 {
		return 0, nil, false
	}
	if len(data) < extensionOffset+4 {
		return 0, nil, false
	}
	words := int(binary.BigEndian.Uint16(data[extensionOffset+2 : extensionOffset+4]))
	dataStart := extensionOffset + 4
	dataEnd := dataStart + words*4
	if dataEnd > len(data) {
		return 0, nil, false
	}
	return binary.BigEndian.Uint16(data[extensionOffset : extensionOffset+2]), data[dataStart:dataEnd], true
}

// ParseWhatsappVideoExtension decodes WhatsApp's one-byte-header video extensions.
func ParseWhatsappVideoExtension(data []byte) (*VideoRtpExtension, bool) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/2af70f9b5f88de1ab3b9ba5e9ecda8687810f498/datasheets/group-video-reactions.md#L109-L117
	profile, ext, ok := RtpExtensionProfileAndData(data)
	if !ok || profile != WhatsappRtpExtensionProfile {
		return nil, false
	}
	parsed := &VideoRtpExtension{}
	var hasFrameInfo, hasShortOffset bool
	for offset := 0; offset < len(ext); {
		header := ext[offset]
		offset++
		if header == 0 {
			continue
		}
		id := header >> 4
		length := int(header&0x0f) + 1
		if id == 15 || offset+length > len(ext) {
			return nil, false
		}
		value := ext[offset : offset+length]
		offset += length
		switch id {
		case 3:
			if length != 1 && length != 3 {
				return nil, false
			}
			parsed.MediaFrameInfo = value[0]
			if length == 3 {
				frameNumber := binary.BigEndian.Uint16(value[1:3])
				parsed.FrameNumber = &frameNumber
			}
			hasFrameInfo = true
		case 5:
			if length != 2 {
				return nil, false
			}
			parsed.InitialBandwidth = binary.BigEndian.Uint16(value)
		case 6:
			if length != 2 {
				return nil, false
			}
			parsed.ShortOffset = int16(binary.BigEndian.Uint16(value))
			hasShortOffset = true
		case 9:
			if length != 2 {
				return nil, false
			}
			parsed.TransportSequence = binary.BigEndian.Uint16(value)
		}
	}
	if !hasFrameInfo || !hasShortOffset {
		return nil, false
	}
	return parsed, true
}

// ParseWhatsappMediaTimeOffset reads the media time offset (one-byte extension element 6,
// VideoRtpExtension.ShortOffset) on its own, without the other 0xdebe elements
// ParseWhatsappVideoExtension requires: a signed millisecond offset from the RTP timestamp.
// Packets of one picture carry the same value, or one 1 ms later. A truncated element ends the
// scan.
func ParseWhatsappMediaTimeOffset(data []byte) (int16, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L304-L329
	profile, ext, ok := RtpExtensionProfileAndData(data)
	if !ok || profile != WhatsappRtpExtensionProfile {
		return 0, false
	}
	for offset := 0; offset < len(ext); {
		header := ext[offset]
		offset++
		id := header >> 4
		if id == 0 {
			continue
		}
		length := int(header&0x0f) + 1
		if offset+length > len(ext) {
			return 0, false
		}
		value := ext[offset : offset+length]
		offset += length
		if id == 6 && length == 2 {
			return int16(binary.BigEndian.Uint16(value)), true
		}
	}
	return 0, false
}

const (
	// RFC8285OneByteExtensionProfile is RFC 8285's one-byte header extension profile. WhatsApp's own
	// stack registers its one-byte element parser under it as well as under
	// WhatsappRtpExtensionProfile.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L331-L333
	RFC8285OneByteExtensionProfile uint16 = 0xbede
	// WhatsappRtpExtensionAudioPiggybackID is the one-byte extension element of WhatsApp's audio
	// piggyback (`AP` in its extender table). Two bytes, big-endian: how many bytes at the start of
	// the RTP payload are the packet's own media. Whatever follows them is a complete audio RTP
	// packet, header and payload with no tag of its own, that the sender's audio stream handed to
	// this packet instead of sending it alone. A WhatsApp client does this in video calls: its video
	// encoder takes the next queued audio packet onto each video and video FEC packet, and only
	// audio that finds no carrier within a timeout goes out on its own. The receiver splits it back
	// off once the outer packet authenticates and decrypts.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L335-L344
	WhatsappRtpExtensionAudioPiggybackID uint8 = 7
)

// ParseWhatsappAudioPiggybackOffset reads the payload offset at which a piggybacked audio packet
// starts, as the packet's header states it; ok is false when the packet has no audio piggyback
// element. The header is in the clear, so this can be read before decryption, but the offset only
// means something for an authenticated packet. A truncated element ends the scan, and the reserved
// id 15 stops it as RFC 8285 says.
func ParseWhatsappAudioPiggybackOffset(data []byte) (int, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L346-L377
	profile, ext, ok := RtpExtensionProfileAndData(data)
	if !ok || (profile != WhatsappRtpExtensionProfile && profile != RFC8285OneByteExtensionProfile) {
		return 0, false
	}
	for offset := 0; offset < len(ext); {
		header := ext[offset]
		offset++
		id := header >> 4
		if id == 0 {
			continue
		}
		if id == 15 {
			break
		}
		length := int(header&0x0f) + 1
		if offset+length > len(ext) {
			break
		}
		value := ext[offset : offset+length]
		offset += length
		if id == WhatsappRtpExtensionAudioPiggybackID && length == 2 {
			return int(binary.BigEndian.Uint16(value)), true
		}
	}
	return 0, false
}

// SplitWhatsappAudioPiggyback splits a piggybacked audio packet off payload, the decrypted payload
// of packet (only packet's header is read). media is the packet's own media and audio the whole
// audio RTP packet; both share payload's storage, which must not be modified while they are in
// use. Like the receiver in WhatsApp's own stack, an offset of zero, or one that leaves no audio
// behind it, is not a piggyback: ok is false and media is payload whole. RTP padding, when the
// outer packet has the P bit, belongs to the media part and is removed from its end.
func SplitWhatsappAudioPiggyback(packet, payload []byte) (media, audio []byte, ok bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L379-L399
	offset, found := ParseWhatsappAudioPiggybackOffset(packet)
	if !found || offset == 0 || offset >= len(payload) {
		return payload, nil, false
	}
	media, audio = payload[:offset:offset], payload[offset:]
	if packet[0]&0x20 != 0 && len(media) > 0 {
		if padding := int(media[len(media)-1]); padding <= len(media) {
			end := len(media) - padding
			media = media[:end:end]
		}
	}
	return media, audio, true
}

// PlainRtpPayload is the payload of a plain (unprotected) RTP packet: after the fixed header, the
// CSRCs and the extension block, without RTP padding. ok is false for a packet with no payload
// left.
func PlainRtpPayload(packet []byte) ([]byte, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L421-L431
	headerLen, ok := RtpHeaderByteLength(packet)
	if !ok {
		return nil, false
	}
	payload := packet[headerLen:]
	if packet[0]&0x20 != 0 {
		if len(payload) == 0 {
			return nil, false
		}
		padding := int(payload[len(payload)-1])
		if padding > len(payload) {
			return nil, false
		}
		payload = payload[:len(payload)-padding]
	}
	return payload, len(payload) > 0
}

// IsRtpVersion2 reports a version-2 RTP packet.
func IsRtpVersion2(data []byte) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L129-L131
	return len(data) >= 12 && (data[0]>>6)&0x03 == rtpVersion
}

// ParseRtpHeader parses the fixed RTP header fields (the extension word is not decoded).
func ParseRtpHeader(data []byte, log ...zerolog.Logger) (RtpHeader, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L134-L144
	lg := pickLog(log)
	if _, ok := RtpHeaderByteLength(data, lg); !ok {
		lg.Debug().Int("packet_bytes", len(data)).Msg("parse rtp header: malformed header")
		return RtpHeader{}, false
	}
	h := RtpHeader{
		Marker:         (data[1]>>7)&1 == 1,
		PayloadType:    data[1] & 0x7f,
		SequenceNumber: (uint16(data[2]) << 8) | uint16(data[3]),
		Timestamp:      binary.BigEndian.Uint32(data[4:8]),
		Ssrc:           binary.BigEndian.Uint32(data[8:12]),
		ExtensionWord:  nil,
	}
	h.VideoExtension, _ = ParseWhatsappVideoExtension(data)
	lg.Trace().Uint32("ssrc", h.Ssrc).Uint16("seq", h.SequenceNumber).Uint32("timestamp", h.Timestamp).Uint8("payload_type", h.PayloadType).Bool("marker", h.Marker).Msg("parsed rtp header")
	return h, true
}

// EncodeRtpHeader encodes the RTP header and its WhatsApp extension.
func EncodeRtpHeader(header *RtpHeader, log ...zerolog.Logger) []byte {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L146-L175
	lg := pickLog(log)
	size := header.ByteSize()
	buf := make([]byte, size)
	buf[0] = rtpVersion << 6
	if size > 12 {
		buf[0] |= 0x10 // X=1 (WhatsApp 0xdebe extension)
	}
	buf[1] = header.PayloadType & 0x7f
	if header.Marker {
		buf[1] |= 0x80
	}
	buf[2] = byte(header.SequenceNumber >> 8)
	buf[3] = byte(header.SequenceNumber)
	binary.BigEndian.PutUint32(buf[4:8], header.Timestamp)
	binary.BigEndian.PutUint32(buf[8:12], header.Ssrc)
	var videoExtension []byte
	if header.VideoExtension != nil {
		videoExtension = header.VideoExtension.encode()
	}
	if size >= 16 {
		binary.BigEndian.PutUint16(buf[12:14], WhatsappRtpExtensionProfile)
		var extWords uint16
		if header.VideoExtension != nil {
			extWords = uint16(len(videoExtension) / 4)
		} else if header.ExtensionWord != nil {
			extWords = 1
		}
		binary.BigEndian.PutUint16(buf[14:16], extWords)
	}
	if header.VideoExtension != nil {
		copy(buf[16:], videoExtension)
	} else if size >= 20 && header.ExtensionWord != nil {
		binary.BigEndian.PutUint32(buf[16:20], *header.ExtensionWord)
	}
	lg.Trace().Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("timestamp", header.Timestamp).Uint8("payload_type", header.PayloadType).Bool("marker", header.Marker).Bool("extension", header.ExtensionWord != nil).Int("header_bytes", size).Msg("encoded rtp header")
	return buf
}

// RtpStream is the send-side RTP sequencer: seq starts at 1, timestamp advances per packet.
type RtpStream struct {
	Ssrc             uint32
	seq              uint16
	timestamp        uint32
	samplesPerPacket uint32
	speechStarted    bool
	audioPacketIndex int
	warpPiggyback    bool
	log              zerolog.Logger

	// nativeOpus marks a stream whose payloads are native Opus rather than MLow: no
	// start-of-speech marker, and DTX by libopus's rule. The zero value is the MLow profile.
	nativeOpus bool
}

// VideoRtpStream sequences WhatsApp video packets. All packets in one access unit
// share a timestamp; the marker packet advances the 90 kHz clock.
type VideoRtpStream struct {
	ssrc              uint32
	seq               uint16
	timestamp         uint32
	lastSentTimestamp uint32
	sent              bool
	tsStride          uint32
	transportSequence uint16
	frameNumber       uint16
	firstPacket       bool
}

func NewVideoRtpStream(ssrc, tsStride uint32) *VideoRtpStream {
	return &VideoRtpStream{ssrc: ssrc, seq: 1, tsStride: tsStride, frameNumber: 1, firstPacket: true}
}

func (s *VideoRtpStream) RtpTimestamp() uint32 {
	if s.sent {
		return s.lastSentTimestamp
	}
	return s.timestamp
}

func (s *VideoRtpStream) SetTimestampStride(tsStride uint32) bool {
	if tsStride == 0 {
		return false
	}
	s.tsStride = tsStride
	return true
}

func (s *VideoRtpStream) NextPacket(lastInAccessUnit bool, mediaFrameInfo uint8) RtpHeader {
	var frameNumber *uint16
	if s.firstPacket {
		value := s.frameNumber
		frameNumber = &value
	}
	ext := &VideoRtpExtension{
		MediaFrameInfo:    mediaFrameInfo,
		FrameNumber:       frameNumber,
		InitialBandwidth:  0,
		ShortOffset:       0,
		TransportSequence: s.transportSequence,
	}
	header := RtpHeader{
		Marker:         lastInAccessUnit,
		PayloadType:    RtpPayloadTypeH264,
		SequenceNumber: s.seq,
		Timestamp:      s.timestamp,
		Ssrc:           s.ssrc,
		VideoExtension: ext,
	}
	s.lastSentTimestamp = header.Timestamp
	s.sent = true
	s.seq++
	s.transportSequence++
	if lastInAccessUnit {
		s.timestamp += s.tsStride
		s.frameNumber++
		s.firstPacket = true
	} else {
		s.firstPacket = false
	}
	return header
}

// NewRtpStream builds a sequencer for ssrc with samplesPerPacket per packet.
func NewRtpStream(ssrc, samplesPerPacket uint32, warpPiggyback bool, opts ...Option) *RtpStream {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L189-L200
	log := resolveConfig(opts).log
	log.Debug().Uint32("ssrc", ssrc).Uint32("samples_per_packet", samplesPerPacket).Bool("warp_piggyback", warpPiggyback).Msg("rtp stream created")
	return &RtpStream{
		Ssrc:             ssrc,
		seq:              1,
		samplesPerPacket: samplesPerPacket,
		warpPiggyback:    warpPiggyback,
		log:              log,
	}
}

// resolveWarpExtension picks the extension word: the DTX word for DTX frames, else
// the warp audio piggyback word when piggyback is enabled, else nil.
func (s *RtpStream) resolveWarpExtension(dtx bool) *uint32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L201-L212
	if dtx {
		w := WhatsappRtpExtensionDtxWord
		return &w
	}
	if !s.warpPiggyback {
		return nil
	}
	idx := s.audioPacketIndex
	s.audioPacketIndex++
	return srtp.AudioPiggybackExtensionFor(idx, true, srtp.WarpPiggybackStartPacket)
}

// SetMlowProfile selects the send rules for the stream's payloads: the MLow profile (the
// default) or native Opus. The payload type, the sequence and the timestamp step do not change,
// so a call can move between the two mid-stream with no discontinuity in its headers.
func (s *RtpStream) SetMlowProfile(enabled bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L574-L577
	s.nativeOpus = !enabled
	s.log.Debug().Uint32("ssrc", s.Ssrc).Bool("mlow_profile", enabled).Msg("rtp stream profile set")
}

// NextPacket builds the next RTP header for payload, latching the marker on the first speech frame.
func (s *RtpStream) NextPacket(payload []byte, marker bool) RtpHeader {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L213-L234
	dtx := IsOpusDtxPayload(payload)
	// Native Opus is classified by libopus's DTX rule and sends no start-of-speech marker.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L601-L609
	if s.nativeOpus {
		dtx = IsNativeOpusDtxPayload(payload)
	}
	priming := IsOpusPrimingPayload(payload)
	speech := !dtx && !priming
	useMarker := marker || (!s.nativeOpus && speech && !s.speechStarted)
	if speech {
		s.speechStarted = true
	}
	header := RtpHeader{
		Marker:         useMarker,
		PayloadType:    RtpPayloadTypeOpus,
		SequenceNumber: s.seq,
		Timestamp:      s.timestamp,
		Ssrc:           s.Ssrc,
		ExtensionWord:  s.resolveWarpExtension(dtx),
	}
	s.seq++
	s.timestamp += s.samplesPerPacket
	s.log.Trace().Uint32("ssrc", s.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("timestamp", header.Timestamp).Bool("marker", useMarker).Bool("dtx", dtx).Bool("speech", speech).Int("opus_bytes", len(payload)).Msg("rtp next packet")
	return header
}

// NextPreSpeechPacket builds a pre-speech ladder packet (advances seq/timestamp, no marker/latch).
func (s *RtpStream) NextPreSpeechPacket() RtpHeader {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/rtp.rs#L235-L247
	header := RtpHeader{
		Marker:         false,
		PayloadType:    RtpPayloadTypeOpus,
		SequenceNumber: s.seq,
		Timestamp:      s.timestamp,
		Ssrc:           s.Ssrc,
		ExtensionWord:  s.resolveWarpExtension(false),
	}
	s.seq++
	s.timestamp += s.samplesPerPacket
	s.log.Trace().Uint32("ssrc", s.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("timestamp", header.Timestamp).Msg("rtp next pre-speech packet")
	return header
}

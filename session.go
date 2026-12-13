package meowcaller

import (
	"sync"
	"sync/atomic"

	"github.com/polymorfa/hypermeow/types"
	"github.com/rs/zerolog"

	"github.com/purpshell/meowcaller/rtp"
	"github.com/purpshell/meowcaller/srtp"
)

// Call state machine and the media-pipeline composition (Opus payload → RTP WARP
// header → E2E-SRTP protect, and the reverse). The byte-level crypto/framing lives
// in the rtp/srtp packages; this stitches it together.

// CallDirection is the originating direction of a call.
type CallDirection int

const (
	CallDirectionOutgoing CallDirection = iota
	CallDirectionIncoming
)

// CallPhase is the lifecycle phase of a call.
type CallPhase int

const (
	CallPhaseIdle CallPhase = iota
	CallPhaseCalling
	CallPhaseRinging
	CallPhaseConnecting
	CallPhaseActive
	CallPhaseEnded
	CallPhaseWaitingRoom
)

// CallSession is the per-call signaling state with validated phase transitions.
type CallSession struct {
	CallID      string
	PeerJID     types.JID
	CallCreator types.JID
	Direction   CallDirection
	IsVideo     bool
	phase       CallPhase
	log         zerolog.Logger
}

// NewOutgoingSession starts an outgoing call session in the Idle phase.
func NewOutgoingSession(callID string, peerJID, callCreator types.JID, opts ...Option) *CallSession {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L45-L54
	s := &CallSession{
		CallID:      callID,
		PeerJID:     peerJID,
		CallCreator: callCreator,
		Direction:   CallDirectionOutgoing,
		phase:       CallPhaseIdle,
		log:         resolveConfig(opts).log,
	}
	s.log.Debug().Str("call_id", callID).Str("peer_jid", peerJID.String()).Str("direction", "outgoing").Msg("call session created")
	return s
}

// NewIncomingSession starts an incoming call session in the Ringing phase.
func NewIncomingSession(callID string, peerJID, callCreator types.JID, opts ...Option) *CallSession {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L56-L65
	s := &CallSession{
		CallID:      callID,
		PeerJID:     peerJID,
		CallCreator: callCreator,
		Direction:   CallDirectionIncoming,
		phase:       CallPhaseRinging,
		log:         resolveConfig(opts).log,
	}
	s.log.Debug().Str("call_id", callID).Str("peer_jid", peerJID.String()).Str("direction", "incoming").Msg("call session created")
	return s
}

// Phase returns the current lifecycle phase.
func (s *CallSession) Phase() CallPhase {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L67-L69
	return s.phase
}

// IsActive reports whether the call is in the Active phase.
func (s *CallSession) IsActive() bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L71-L73
	return s.phase == CallPhaseActive
}

// IsEnded reports whether the call has ended.
func (s *CallSession) IsEnded() bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L75-L77
	return s.phase == CallPhaseEnded
}

// TransitionTo attempts a phase transition, returning false (no-op) if illegal.
// Ended is reachable from anything except Ended.
func (s *CallSession) TransitionTo(next CallPhase) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L81-L97
	var ok bool
	switch {
	case s.phase == CallPhaseEnded:
		ok = false
	case next == CallPhaseEnded:
		ok = true
	case s.phase == CallPhaseIdle && next == CallPhaseCalling:
		ok = s.Direction == CallDirectionOutgoing
	case s.phase == CallPhaseCalling && next == CallPhaseRinging:
		ok = true
	case s.phase == CallPhaseRinging && next == CallPhaseConnecting:
		ok = true
	// Source of truth: https://github.com/purpshell/meowcaller/blob/f62ccfb2a431fc25008423954287fd3009fed161/datasheets/web-initial-group-call.md#L40-L120
	case (s.phase == CallPhaseCalling || s.phase == CallPhaseConnecting) &&
		next == CallPhaseWaitingRoom:
		ok = true
	case s.phase == CallPhaseWaitingRoom && next == CallPhaseConnecting:
		ok = true
	case s.phase == CallPhaseConnecting && next == CallPhaseActive:
		ok = true
	case s.phase == next:
		ok = true
	default:
		ok = false
	}
	prev := s.phase
	if ok {
		s.phase = next
		s.log.Debug().Str("call_id", s.CallID).Str("from", phaseName(prev)).Str("to", phaseName(next)).Msg("call phase transition")
	} else {
		s.log.Debug().Str("call_id", s.CallID).Str("from", phaseName(prev)).Str("to", phaseName(next)).Msg("call phase transition rejected")
	}
	return ok
}

// phaseName gives a stable, log-friendly label for a call phase.
func phaseName(p CallPhase) string {
	switch p {
	case CallPhaseIdle:
		return "idle"
	case CallPhaseCalling:
		return "calling"
	case CallPhaseRinging:
		return "ringing"
	case CallPhaseConnecting:
		return "connecting"
	case CallPhaseActive:
		return "active"
	case CallPhaseEnded:
		return "ended"
	case CallPhaseWaitingRoom:
		return "waiting_room"
	default:
		return "unknown"
	}
}

// MediaPipeline composes the outbound (protect) and inbound (unprotect) E2E 1:1
// media path. SFrame is omitted (plain Opus inside WAHKDF SRTP).
type MediaPipeline struct {
	sendMu       sync.Mutex
	sendKeys     srtp.E2eSrtpKeys
	recvKeys     srtp.E2eSrtpKeys
	warpMITagLen int
	stream       *rtp.RtpStream
	sendRoc      srtp.RocTracker
	recvMu       sync.Mutex
	recvRoc      srtp.RecvRocTracker
	// recvReplay turns away an audio packet already accepted, standalone or carried inside another
	// of the peer's packets. Only the audio receive path reads it (unprotectAudioOnce,
	// acceptCarriedAudio). Guarded by recvMu.
	recvReplay   srtp.ReplayWindow
	packetsSent  atomic.Uint32
	octetsSent   atomic.Uint32
	rtpTimestamp atomic.Uint32
	log          zerolog.Logger
}

// RekeyRecv switches the receive keystream to the companion device that answered an
// outgoing call. The send path remains keyed to this client's own LID.
func (p *MediaPipeline) RekeyRecv(callKey []byte, peerJID string) error {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/aafac5cf46e770f59a1ef2f842d2404154038692/wacore/src/voip/session.rs#L171-L187
	recvKeys, err := srtp.DeriveE2eKeys(callKey, rtp.FormatE2ESrtpParticipantID(peerJID))
	if err != nil {
		return err
	}
	p.installRecvKeys(recvKeys)
	return nil
}

// RekeyRecvFromRaw switches the receive keystream to a participant's keygen-v2
// raw E2E key. The send path remains unchanged.
func (p *MediaPipeline) RekeyRecvFromRaw(rawE2E []byte, peerJID string) error {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/aafac5cf46e770f59a1ef2f842d2404154038692/wacore/src/voip/session.rs#L171-L187
	recvKeys, err := srtp.DeriveE2eKeysFromRaw(rawE2E, rtp.FormatE2ESrtpParticipantID(peerJID))
	if err != nil {
		return err
	}
	p.installRecvKeys(recvKeys)
	return nil
}

// RekeySendFromRaw switches the send keystream to a shared keygen-v2 raw epoch
// derived with this client's own participant ID.
func (p *MediaPipeline) RekeySendFromRaw(rawE2E []byte, selfJID string) error {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/cbe1446dabb5842362b1a4362d4100ec15d8254f/datasheets/group-media-key-epoch.md#L56-L64
	sendKeys, err := srtp.DeriveE2eKeysFromRaw(rawE2E, rtp.FormatE2ESrtpParticipantID(selfJID))
	if err != nil {
		return err
	}
	p.installSendKeys(sendKeys)
	return nil
}

// RekeyRecvFromRawPreservingROC switches the receive keystream to a shared
// keygen-v2 raw epoch while retaining the continuing RTP stream's ROC state.
func (p *MediaPipeline) RekeyRecvFromRawPreservingROC(rawE2E []byte, peerJID string) error {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/cbe1446dabb5842362b1a4362d4100ec15d8254f/datasheets/group-media-key-epoch.md#L56-L64
	recvKeys, err := srtp.DeriveE2eKeysFromRaw(rawE2E, rtp.FormatE2ESrtpParticipantID(peerJID))
	if err != nil {
		return err
	}
	p.installRecvKeysPreservingROC(recvKeys)
	return nil
}

func (p *MediaPipeline) installSendKeys(sendKeys srtp.E2eSrtpKeys) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/cbe1446dabb5842362b1a4362d4100ec15d8254f/datasheets/group-media-key-epoch.md#L122-L136
	p.sendMu.Lock()
	p.sendKeys = sendKeys
	p.sendMu.Unlock()
}

func (p *MediaPipeline) installRecvKeysPreservingROC(recvKeys srtp.E2eSrtpKeys) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/cbe1446dabb5842362b1a4362d4100ec15d8254f/datasheets/group-media-key-epoch.md#L122-L136
	p.recvMu.Lock()
	p.recvKeys = recvKeys
	p.recvMu.Unlock()
}

func (p *MediaPipeline) installRecvKeys(recvKeys srtp.E2eSrtpKeys) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/aafac5cf46e770f59a1ef2f842d2404154038692/wacore/src/voip/session.rs#L171-L187
	p.recvMu.Lock()
	p.recvKeys = recvKeys
	p.recvRoc = srtp.RecvRocTracker{}
	p.recvReplay = srtp.ReplayWindow{}
	p.recvMu.Unlock()
}

// NewMediaPipeline derives both directions from the 32-byte callKey: send keys from
// the self LID, recv keys from the peer LID (an interop-load-bearing convention).
func NewMediaPipeline(callKey []byte, selfJID, peerJID string, ssrc, samplesPerPacket uint32, opts ...Option) (*MediaPipeline, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L118-L133
	log := resolveConfig(opts).log
	sendKeys, err := srtp.DeriveE2eKeys(callKey, rtp.FormatE2ESrtpParticipantID(selfJID))
	if err != nil {
		log.Debug().Err(err).Str("participant", "self").Msg("media pipeline: derive E2E keys failed")
		return nil, err
	}
	recvKeys, err := srtp.DeriveE2eKeys(callKey, rtp.FormatE2ESrtpParticipantID(peerJID))
	if err != nil {
		log.Debug().Err(err).Str("participant", "peer").Msg("media pipeline: derive E2E keys failed")
		return nil, err
	}
	log.Debug().Str("self_jid", selfJID).Str("peer_jid", peerJID).Uint32("ssrc", ssrc).
		Uint32("samples_per_packet", samplesPerPacket).Int("warp_mi_tag_len", srtp.WarpMITagLen).
		Msg("media pipeline initialized")
	return &MediaPipeline{
		sendKeys:     sendKeys,
		recvKeys:     recvKeys,
		warpMITagLen: srtp.WarpMITagLen,
		stream:       rtp.NewRtpStream(ssrc, samplesPerPacket, false),
		log:          log,
	}, nil
}

// setAudioMlowProfile selects the RTP send rules for the payloads ProtectAudio is handed: the
// MLow profile, or native Opus once the call's audio moves to it. It follows the codec, not
// the negotiated payload type, which stays 120 for both.
func (p *MediaPipeline) setAudioMlowProfile(enabled bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/session.rs#L456-L459
	p.sendMu.Lock()
	p.stream.SetMlowProfile(enabled)
	p.sendMu.Unlock()
}

// ProtectAudio wraps an Opus payload in an RTP WARP header, E2E-SRTP encrypts, and
// appends the WARP MI tag.
func (p *MediaPipeline) ProtectAudio(opusPayload []byte) ([]byte, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L136-L150
	// Source of truth: https://github.com/purpshell/meowcaller/blob/cbe1446dabb5842362b1a4362d4100ec15d8254f/datasheets/group-media-key-epoch.md#L122-L136
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	header := p.stream.NextPacket(opusPayload, false)
	roc := p.sendRoc.Advance(header.SequenceNumber)
	packet := rtp.EncodeRtpHeader(&header)
	encrypted, err := srtp.CryptPayload(&p.sendKeys, header.Ssrc, header.SequenceNumber, roc, opusPayload)
	if err != nil {
		p.log.Debug().Err(err).Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("roc", roc).Msg("protect: SRTP encrypt failed")
		return nil, err
	}
	packet = append(packet, encrypted...)
	out := srtp.AppendWarpMITag(p.sendKeys.AuthKey[:], packet, roc, p.warpMITagLen)
	p.packetsSent.Add(1)
	p.octetsSent.Add(uint32(len(opusPayload)))
	p.rtpTimestamp.Store(header.Timestamp)
	p.log.Trace().Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("roc", roc).
		Int("opus_bytes", len(opusPayload)).Int("packet_bytes", len(out)).Msg("protected audio frame")
	return out, nil
}

// ProtectRTP E2E-SRTP encrypts payload under the send keys for a caller-built RTP header
// and appends the WARP MI tag. It is the generic form of ProtectAudio used by the video
// send path, which manages its own PT-97 sequencer (header) per WaCalls.
//
// NOT VALIDATED: the video send media path is unproven.
func (p *MediaPipeline) ProtectRTP(header *rtp.RtpHeader, payload []byte) ([]byte, error) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/cbe1446dabb5842362b1a4362d4100ec15d8254f/datasheets/group-media-key-epoch.md#L122-L136
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	roc := p.sendRoc.Advance(header.SequenceNumber)
	packet := rtp.EncodeRtpHeader(header)
	encrypted, err := srtp.CryptPayload(&p.sendKeys, header.Ssrc, header.SequenceNumber, roc, payload)
	if err != nil {
		p.log.Debug().Err(err).Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("roc", roc).Msg("protect rtp: SRTP encrypt failed")
		return nil, err
	}
	packet = append(packet, encrypted...)
	out := srtp.AppendWarpMITag(p.sendKeys.AuthKey[:], packet, roc, p.warpMITagLen)
	p.packetsSent.Add(1)
	p.octetsSent.Add(uint32(len(payload)))
	p.rtpTimestamp.Store(header.Timestamp)
	return out, nil
}

// ProtectRepair protects one video FEC packet (rtp.EncodeVideoFECHeader, then a repair payload)
// of a stream with its own SSRC, sequence numbers and rollover counter, under the video's send
// keys: the peer authenticates every one of our streams with them. It is not counted in the
// Sender Report, which describes the video.
func (p *MediaPipeline) ProtectRepair(header []byte, ssrc uint32, seq uint16, roc uint32, payload []byte) ([]byte, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/15d30b5/wacore/src/voip/session.rs#L1389-L1428
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	encrypted, err := srtp.CryptPayload(&p.sendKeys, ssrc, seq, roc, payload)
	if err != nil {
		return nil, err
	}
	packet := append(append(make([]byte, 0, len(header)+len(encrypted)), header...), encrypted...)
	return srtp.AppendWarpMITag(p.sendKeys.AuthKey[:], packet, roc, p.warpMITagLen), nil
}

// SenderStats snapshots the counters used by an RTCP Sender Report.
func (p *MediaPipeline) SenderStats() rtp.RtcpSenderStats {
	return rtp.RtcpSenderStats{
		PacketsSent:  p.packetsSent.Load(),
		OctetsSent:   p.octetsSent.Load(),
		RtpTimestamp: p.rtpTimestamp.Load(),
	}
}

// UnprotectAudio authenticates and strips the WARP MI tag, parses the header, and
// decrypts the payload, guessing the ROC from the recv tracker. ok=false on a
// malformed or unauthenticated packet.
func (p *MediaPipeline) UnprotectAudio(packet []byte) (rtp.RtpHeader, []byte, bool) {
	header, plain, ok, _ := p.unprotect(packet, false)
	return header, plain, ok
}

// unprotectAudioOnce is UnprotectAudio for the audio receive path, which also turns away an
// authenticated packet already accepted, standalone or carried inside another of the peer's
// packets: replayed reports that, apart from a packet that failed authentication.
func (p *MediaPipeline) unprotectAudioOnce(packet []byte) (header rtp.RtpHeader, plain []byte, ok, replayed bool) {
	return p.unprotect(packet, true)
}

// acceptCarriedAudio accepts an audio packet the peer carried inside another of its packets,
// which authenticated as a whole, against this pipeline's replay window and rollover counter, the
// ones its standalone audio passes (unprotectAudioOnce), at the carried packet's own sequence
// number. False for audio already accepted, standalone or carried: a peer can send one audio
// packet in more than one carrier, and every copy past the first would be decoded again. The
// rollover counter follows the carried audio, so standalone audio after a wrap that only carried
// packets saw is still read at the counter it was protected with.
func (p *MediaPipeline) acceptCarriedAudio(sequence uint16) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/session.rs#L608-L627
	p.recvMu.Lock()
	defer p.recvMu.Unlock()
	roc := p.recvRoc.EstimateRoc(sequence)
	// No inner tag rejects an index guessed before the stream's origin; committing it would put the
	// replay maximum near 2^48 and turn away all later audio.
	if roc == ^uint32(0) {
		return false
	}
	if !p.recvReplay.Accept(uint64(roc)<<16 | uint64(sequence)) {
		return false
	}
	p.recvRoc.CommitRoc(roc, sequence)
	return true
}

// unprotect authenticates and decrypts one packet; with checkReplay, an authenticated packet the
// replay window has already accepted is turned away (replayed) before its rollover counter is
// committed.
func (p *MediaPipeline) unprotect(packet []byte, checkReplay bool) (rtp.RtpHeader, []byte, bool, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/src/voip/session.rs#L155-L175
	if len(packet) < 12+p.warpMITagLen {
		p.log.Debug().Int("packet_bytes", len(packet)).Int("min_bytes", 12+p.warpMITagLen).Msg("unprotect: packet too short")
		return rtp.RtpHeader{}, nil, false, false
	}
	withoutTag := packet[:len(packet)-p.warpMITagLen]
	header, ok := rtp.ParseRtpHeader(withoutTag)
	if !ok {
		p.log.Debug().Int("packet_bytes", len(packet)).Msg("unprotect: malformed RTP header")
		return rtp.RtpHeader{}, nil, false, false
	}
	headerLen, ok := rtp.RtpHeaderByteLength(withoutTag)
	if !ok || len(withoutTag) <= headerLen {
		p.log.Debug().Uint32("ssrc", header.Ssrc).Int("header_bytes", headerLen).Msg("unprotect: header length invalid or no payload")
		return rtp.RtpHeader{}, nil, false, false
	}
	p.recvMu.Lock()
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/2f001b5a3d6374cc5cf7177792c2a81f87a54080/wacore/src/voip/session.rs#L239-L250
	roc := p.recvRoc.EstimateRoc(header.SequenceNumber)
	tag := packet[len(withoutTag):]
	if !srtp.VerifyWarpMITag(p.recvKeys.AuthKey[:], withoutTag, roc, p.warpMITagLen, tag, p.log) {
		p.recvMu.Unlock()
		p.log.Debug().Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("roc", roc).Msg("unprotect: WARP MI authentication failed")
		return rtp.RtpHeader{}, nil, false, false
	}
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/session.rs#L209-L221
	if checkReplay && !p.recvReplay.Accept(uint64(roc)<<16|uint64(header.SequenceNumber)) {
		p.recvMu.Unlock()
		p.log.Debug().Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("roc", roc).Msg("unprotect: replayed packet turned away")
		return rtp.RtpHeader{}, nil, false, true
	}
	p.recvRoc.CommitRoc(roc, header.SequenceNumber)
	plain, err := srtp.CryptPayload(&p.recvKeys, header.Ssrc, header.SequenceNumber, roc, withoutTag[headerLen:])
	p.recvMu.Unlock()
	if err != nil {
		p.log.Debug().Err(err).Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("roc", roc).Msg("unprotect: SRTP decrypt failed")
		return rtp.RtpHeader{}, nil, false, false
	}
	p.log.Trace().Uint32("ssrc", header.Ssrc).Uint16("seq", header.SequenceNumber).Uint32("roc", roc).
		Int("plain_bytes", len(plain)).Msg("unprotected audio frame")
	return header, plain, true, false
}

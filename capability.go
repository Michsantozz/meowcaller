package meowcaller

import (
	"strconv"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types"
)

// What a peer's <capability> says about the audio codec. The blob is a version byte, a
// length byte and a bitmask; index 31 of the mask is use_mlow_codec_v1, the peer's statement
// that it decodes MLow. A peer outside that rollout sends standard Opus on the same payload
// type, and the MLow this client sends is silence to it. This build has no Opus encoder, so
// the statement is recorded, logged and exposed, while the media path stays on MLow.

// CapabilityBit is what a peer's <capability> says about one index. Three states rather than
// a bool, because WhatsApp treats two of them in opposite directions: a peer that sent no
// <capability> changes nothing, while a peer whose blob cannot be read answers false for
// every index.
type CapabilityBit int8

const (
	// CapabilityBitUnknown means the peer sent no <capability> (yet). It is not evidence
	// either way.
	CapabilityBitUnknown CapabilityBit = iota
	// CapabilityBitSet means the peer announced the index.
	CapabilityBitSet
	// CapabilityBitClear means the peer's blob does not carry the index, or cannot be read.
	CapabilityBitClear
)

// String renders the state for logs.
func (b CapabilityBit) String() string {
	switch b {
	case CapabilityBitSet:
		return "set"
	case CapabilityBitClear:
		return "clear"
	default:
		return "unknown"
	}
}

const (
	// capabilityIndexMlowV1 is the capability index the official client consults before it
	// turns use_mlow_codec_v1 off for a call.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/stanza/call.rs#L646-L651
	capabilityIndexMlowV1 = 31
	// capabilityVersion is the blob version this client speaks, and capabilityHeaderLen the
	// [version][len] bytes in front of the bitmask.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/stanza/call.rs#L653-L658
	capabilityVersion   = 1
	capabilityHeaderLen = 2
	// peerCapabilityDeviceCap bounds how many callee devices' statements one call keeps: a
	// peer answers from one device, and a stream of <preaccept>s must not grow the list.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/registry.rs#L50-L53
	peerCapabilityDeviceCap = 8
)

// capabilityBit reads one index out of a <capability> blob. version is the node's ver
// attribute and versionOK whether it parsed: a missing or unparseable ver is not absence,
// the official client rebuilds such a capability with a version that fails every query. A
// blob whose own version byte is not 1, or whose declared length runs past its content, is
// one the peer's parser rejects whole, so it reads Clear as well. An empty blob is Clear;
// only an absent node is Unknown, and that is for the caller to say.
func capabilityBit(version uint32, versionOK bool, blob []byte, index uint32) CapabilityBit {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/stanza/call.rs#L692-L763
	if !versionOK || version < capabilityVersion {
		return CapabilityBitClear
	}
	if len(blob) < capabilityHeaderLen || uint32(blob[0]) != capabilityVersion {
		return CapabilityBitClear
	}
	mask := blob[capabilityHeaderLen:]
	declared := int(blob[1])
	if declared > len(mask) {
		return CapabilityBitClear
	}
	mask = mask[:declared]
	// The client masks the byte index with 31, so an index past 255 aliases onto a low one.
	// Read the blob the way the peer that built it reads it.
	at := int(index/8) & 31
	if at >= len(mask) {
		return CapabilityBitClear
	}
	if mask[at]&(1<<(index%8)) != 0 {
		return CapabilityBitSet
	}
	return CapabilityBitClear
}

// announcedCapabilityBit reads index from the <capability> child of a call action node
// (<offer>, <preaccept>, <accept>). No child is Unknown; a present one goes through
// capabilityBit, which owns what an unreadable ver or blob means.
func announcedCapabilityBit(action *waBinary.Node, index uint32) CapabilityBit {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/direct_ingress.rs#L30-L41
	if action == nil {
		return CapabilityBitUnknown
	}
	capability, ok := action.GetOptionalChildByTag("capability")
	if !ok {
		return CapabilityBitUnknown
	}
	version, err := strconv.ParseUint(capability.AttrGetter().OptionalString("ver"), 10, 32)
	blob, _ := capability.Content.([]byte)
	return capabilityBit(uint32(version), err == nil, blob, index)
}

// mlowAfterPeerCapability applies the peer's statement to the locally enabled MLow setting.
// MLow survives only when it is on here and the peer did not clear it; a peer that said
// nothing is skipped, as the official client skips a participant with no blob.
func mlowAfterPeerCapability(local bool, peer CapabilityBit) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/stanza/call.rs#L765-L778
	return local && peer != CapabilityBitClear
}

// negotiatedAudioCodec is the codec a call's negotiation selects: local is what the
// server's voip_settings chose (selectAudioCodec), peer what the peer's capability says.
func negotiatedAudioCodec(local AudioCodec, peer CapabilityBit) AudioCodec {
	if mlowAfterPeerCapability(local == AudioCodecMlow, peer) {
		return AudioCodecMlow
	}
	return AudioCodecOpus
}

// deviceCapability is what one callee device stated about use_mlow_codec_v1.
type deviceCapability struct {
	device types.JID
	mlow   CapabilityBit
}

// notePeerCapability remembers what one callee device stated in a <preaccept> or <accept>,
// so a later <accept> from that device that omits the <capability> (a video accept does) is
// still read against what it said. Unknown is not a statement and never overwrites one. The
// caller holds e.mu.
func (m *engineCall) notePeerCapability(device types.JID, bit CapabilityBit) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/registry.rs#L3417-L3455
	if bit == CapabilityBitUnknown || device.IsEmpty() {
		return
	}
	for i := range m.peerCapabilities {
		if sameCallDevice(m.peerCapabilities[i].device, device) {
			m.peerCapabilities[i].mlow = bit
			return
		}
	}
	if len(m.peerCapabilities) < peerCapabilityDeviceCap {
		m.peerCapabilities = append(m.peerCapabilities, deviceCapability{device: device, mlow: bit})
	}
}

// resolvePeerCapability is what device has said about use_mlow_codec_v1, preferring what
// the current stanza carried. Only an absent statement falls back, and only to the same
// device: two devices of one account can sit on opposite sides of the rollout. The caller
// holds e.mu.
func (m *engineCall) resolvePeerCapability(device types.JID, stated CapabilityBit) CapabilityBit {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/registry.rs#L3457-L3485
	if stated != CapabilityBitUnknown || device.IsEmpty() {
		return stated
	}
	for _, known := range m.peerCapabilities {
		if sameCallDevice(known.device, device) {
			return known.mlow
		}
	}
	return CapabilityBitUnknown
}

// setPeerMlow records the peer's resolved statement about MLow for the call. It reports
// true the first time the statement says the peer cannot decode MLow, so the caller warns
// once per call. The caller holds e.mu.
func (m *engineCall) setPeerMlow(bit CapabilityBit) (firstUnsupported bool) {
	m.peerMlow = bit
	if bit != CapabilityBitClear || m.peerMlowWarned {
		return false
	}
	m.peerMlowWarned = true
	return true
}

// warnPeerWithoutMlow logs that the peer of a 1:1 call cannot decode MLow. stanza names the
// signaling node that carried the statement.
func (e *engine) warnPeerWithoutMlow(callID string, from types.JID, stanza string) {
	e.c.log.Warn().
		Str("call_id", callID).
		Str("from", from.String()).
		Str("stanza", stanza).
		Msg("peer does not support MLow; this build sends only MLow, so the peer may not hear this call")
	e.c.diag.Emit("meta", map[string]any{
		"event": "peer_mlow_unsupported", "call_id": callID, "from": from.String(), "stanza": stanza,
	})
}

// callPeerMlow returns what the peer of callID said about MLow.
func (e *engine) callPeerMlow(callID string) CapabilityBit {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.calls[callID]; m != nil {
		return m.peerMlow
	}
	return CapabilityBitUnknown
}

// callNegotiatedAudioCodec returns the codec the negotiation of callID selects.
func (e *engine) callNegotiatedAudioCodec(callID string) AudioCodec {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.calls[callID]; m != nil {
		return negotiatedAudioCodec(m.codec, m.peerMlow)
	}
	return AudioCodecMlow
}

// PeerMlowCapability reports what the peer said about the MLow codec in its <capability>:
// on the offer of an incoming 1:1 call, on the answering device's <accept> (or that device's
// <preaccept>) for an outgoing one. CapabilityBitClear means the peer cannot decode MLow and
// expects standard Opus. It stays Unknown until that stanza arrives, and for group calls.
func (c *Call) PeerMlowCapability() CapabilityBit {
	return c.eng.callPeerMlow(c.id)
}

// NegotiatedAudioCodec reports the codec the call's signaling selects: MLow when the
// server's voip_settings leave it on and the peer did not clear it, Opus otherwise. The
// media path sends MLow whatever this says, because this build has no Opus encoder; a call
// that reports Opus here is one whose peer will not hear this side.
func (c *Call) NegotiatedAudioCodec() AudioCodec {
	return c.eng.callNegotiatedAudioCodec(c.id)
}

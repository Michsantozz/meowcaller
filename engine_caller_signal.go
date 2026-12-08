package meowcaller

import (
	"context"
	"encoding/binary"
	"net"
	"slices"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types"
	"github.com/purpshell/meowcaller/signaling"
)

// callerRelayLatencyDefaultMs is the latency announced for a dialed relay whose te2 carries
// no c2r_rtt (an outbound offer's ack usually carries none).
const callerRelayLatencyDefaultMs = 40

// sendCallerRelayLatency announces, as the caller of a 1:1 call, the relay this call dials,
// the way the phone does for its own calls. With the <transport> sent on the callee's accept
// (sendCallerTransport), it is what makes the relay route the callee's media to us: without
// them the callee hears us and we get zero RTP for the whole call.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/src/voip/facade.rs#L2459-L2471
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/src/voip/facade.rs#L2568-L2603
func (e *engine) sendCallerRelayLatency(callID string, ack, relayNode *waBinary.Node) {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.direction != CallDirectionOutgoing || m.group || m.callerRelayLatencySent {
		e.mu.Unlock()
		return
	}
	m.callerRelayLatencySent = true
	to, creator := m.from, m.creator
	ringDevices := slices.Clone(m.ringDevices)
	e.mu.Unlock()

	// The same endpoint the media transport dials (connectAndAllocate).
	ep := getMediaRelayEndpoint(parseRelayData(relayNode), false)
	if ep == nil || len(ep.addresses) == 0 {
		e.c.log.Warn().Str("call_id", callID).Msg("caller relaylatency skipped: the ack has no usable relay endpoint")
		return
	}
	ip := net.ParseIP(ep.addresses[0].ipv4).To4()
	if ip == nil {
		e.c.log.Warn().Str("call_id", callID).Str("relay_name", ep.relayName).Msg("caller relaylatency skipped: the endpoint has no IPv4 te2")
		return
	}
	// The te2 bytes: IPv4 then the big-endian port.
	address := make([]byte, 6)
	copy(address, ip)
	binary.BigEndian.PutUint16(address[4:], ep.addresses[0].port)
	latency := ep.c2rRTT
	if latency == 0 {
		latency = callerRelayLatencyDefaultMs
	}
	devices := offerAckDevices(ack)
	if len(devices) == 0 {
		devices = ringDevices
	}
	node := signaling.BuildRelayLatency(&signaling.RelayLatencyParams{
		CallID:       callID,
		To:           to,
		CallCreator:  creator,
		LatencyMs:    latency,
		RelayName:    ep.relayName,
		AddressBytes: address,
		Devices:      devices,
	})
	e.c.log.Info().Str("call_id", callID).Str("relay_name", ep.relayName).Int("devices", len(devices)).
		Msg("sending caller relaylatency")
	e.sendCallerCallSignal(node, "relaylatency", callID)
}

// sendCallerTransport answers the callee's <accept> on a 1:1 call we placed with our
// <transport>, as the phone does when it is the caller. Sent once per call, to the device
// that answered.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/src/voip/direct_ingress.rs#L372-L459
func (e *engine) sendCallerTransport(callID string, to, creator types.JID) {
	if to.IsEmpty() {
		return
	}
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.direction != CallDirectionOutgoing || m.group || m.callerTransportSent {
		e.mu.Unlock()
		return
	}
	m.callerTransportSent = true
	e.mu.Unlock()
	one := "1"
	node := signaling.BuildTransport(&signaling.TransportParams{
		CallID:               callID,
		To:                   to,
		CallCreator:          creator,
		P2PCandRound:         &one,
		TransportMessageType: &one,
	})
	e.c.log.Info().Str("call_id", callID).Str("to", to.String()).Msg("sending caller transport")
	e.sendCallerCallSignal(node, "transport", callID)
}

// sendCallerCallSignal sends a caller-side call stanza with a fresh <call id>: without the
// id the server never acks it and the relay keeps the callee's media from us.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/src/voip/facade.rs#L2536-L2566
func (e *engine) sendCallerCallSignal(node waBinary.Node, what, callID string) {
	node.Attrs["id"] = e.nextCallNodeID()
	if err := e.transmitCallNode(context.Background(), node); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", callID).Str("stanza", what).Msg("send caller call signal failed")
	}
}

// offerAckDevices lists the callee devices the server names in its <ack type=offer>
// (<user><device jid>), skipping the relay block, which carries keys and tokens only.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/src/voip/facade.rs#L2507-L2531
func offerAckDevices(ack *waBinary.Node) []types.JID {
	var out []types.JID
	var walk func(node *waBinary.Node)
	walk = func(node *waBinary.Node) {
		kids := node.GetChildren()
		for i := range kids {
			child := &kids[i]
			switch child.Tag {
			case "relay":
			case "device":
				if jid, ok := child.Attrs["jid"].(types.JID); ok && !jid.IsEmpty() && !slices.Contains(out, jid) {
					out = append(out, jid)
				}
			default:
				walk(child)
			}
		}
	}
	walk(ack)
	return out
}

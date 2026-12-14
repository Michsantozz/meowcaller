package meowcaller

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"github.com/purpshell/meowcaller/signaling"
)

// How a 1:1 call ends when nobody hung it up: a device that cannot take it, an offer that
// sat too long in the server's queue, and media that never came up.

const (
	// EndReasonBusy ends an outgoing call whose callee devices all answered busy (or could
	// not open the offer) and none was left ringing.
	EndReasonBusy = "busy"
	// EndReasonOfferTimeout ends an outgoing call whose offer got no relay from the server.
	EndReasonOfferTimeout = "offer_timeout"
	// EndReasonMediaFailed ends a call whose relay never answered the allocate. Media that
	// stops on its own later ends the call with "media_lost" (terminateAfterMediaLoss).
	EndReasonMediaFailed = "media_failed"

	// offerRelayTimeout is how long an outgoing offer waits for the ack that carries its relay.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/facade.rs#L2373
	offerRelayTimeout = 10 * time.Second
	// relaySilenceTimeout is how long the relay may stay silent after the allocate.
	relaySilenceTimeout = 10 * time.Second

	// busySettle is how long after the offer a busy device waits for another device of the
	// callee to start ringing: an online device preaccepts within a second or two, and one
	// that has not by then is offline and will not answer.
	busySettle = 3 * time.Second
)

// rejectIsDeviceBusy reports whether a <reject> says the device is unavailable rather than
// that the callee declined. busy is a device already in a call, or a companion with no voice
// support; enc is a device that could not decrypt the offer. Either way the callee's other
// devices go on ringing and may still answer. Any other reason, including none, is the
// callee's own decision and ends the call.
func rejectIsDeviceBusy(reason string) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/direct_ingress.rs#L507-L521
	return reason == rejectReasonBusy || reason == rejectReasonEnc
}

// sameCallDevice compares two JIDs by device identity: a device list and a call stanza can
// name the same device with a different agent.
func sameCallDevice(a, b types.JID) bool {
	return a.User == b.User && a.Server == b.Server && a.Device == b.Device
}

func hasCallDevice(devices []types.JID, device types.JID) bool {
	return slices.ContainsFunc(devices, func(d types.JID) bool { return sameCallDevice(d, device) })
}

func withoutCallDevice(devices []types.JID, device types.JID) []types.JID {
	return slices.DeleteFunc(slices.Clone(devices), func(d types.JID) bool { return sameCallDevice(d, device) })
}

// stillRinging counts the callee devices that started ringing and did not answer busy. The
// caller holds e.mu.
func (m *engineCall) stillRinging() int {
	n := 0
	for _, device := range m.preaccepted {
		if !hasCallDevice(m.busyDevices, device) {
			n++
		}
	}
	return n
}

// onReject handles a <reject> for a call. On an outgoing 1:1 call a busy/enc reject only
// takes that device out of the ring; a decline ends the call and dismisses the callee's
// other devices.
func (e *engine) onReject(ev *events.CallReject) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/694e8185d12493f7f3d5f09082e647da8b0f91ec/src/voip/direct_ingress.rs#L506-L520
	reason := ""
	if ev.Data != nil {
		reason = ev.Data.AttrGetter().OptionalString("reason")
	}
	e.mu.Lock()
	m := e.calls[ev.CallID]
	if m == nil {
		e.mu.Unlock()
		return
	}
	// A group participant's reject is that participant's, and on an inbound call a reject
	// comes from another device of this account declining for itself: the caller's
	// <terminate> is what ends the call there.
	if m.group || m.direction == CallDirectionIncoming {
		e.mu.Unlock()
		e.c.log.Debug().Str("call_id", ev.CallID).Str("from", ev.From.String()).Str("reason", reason).
			Msg("reject keeps the call: a group participant's, or another device of ours declining for itself")
		return
	}
	// Only the device that answered ends an answered call (see terminateFromRingingSibling).
	if !m.answeredBy.IsEmpty() && !ev.From.IsEmpty() &&
		ev.From.User == m.answeredBy.User && ev.From.Server == m.answeredBy.Server && ev.From.Device != m.answeredBy.Device {
		e.mu.Unlock()
		e.c.log.Info().Str("call_id", ev.CallID).Str("from", ev.From.String()).Msg("ignored a reject from a peer device that did not answer")
		return
	}
	if m.answeredBy.IsEmpty() && !ev.From.IsEmpty() && rejectIsDeviceBusy(reason) {
		if !hasCallDevice(m.busyDevices, ev.From) {
			m.busyDevices = append(m.busyDevices, ev.From)
		}
		m.busyReason = reason
		wait := time.Until(m.offeredAt.Add(busySettle))
		e.mu.Unlock()
		e.c.log.Info().Str("call_id", ev.CallID).Str("from", ev.From.String()).Str("reason", reason).
			Msg("a peer device cannot take the call; its other devices go on ringing")
		e.c.diag.Emit("meta", map[string]any{
			"event": "peer_device_busy", "call_id": ev.CallID, "from": ev.From.String(), "reason": reason,
		})
		if wait > 0 {
			time.AfterFunc(wait, func() { e.endIfNobodyRings(ev.CallID, m) })
			return
		}
		e.endIfNobodyRings(ev.CallID, m)
		return
	}
	e.mu.Unlock()
	e.c.log.Info().
		Str("call_id", ev.CallID).
		Str("from", ev.From.String()).
		Str("reason", reason).
		Msg("peer rejected call")
	e.c.diag.Emit("meta", map[string]any{
		"event": "peer_reject", "call_id": ev.CallID, "from": ev.From.String(), "reason": reason,
	})
	e.dismissOtherCalleeDevices(ev.CallID, ev.From, terminateReasonRejectedElsewhere)
	e.finishCall(ev.CallID, "rejected")
}

// dismissAfterCalleeTerminate tells the callee's other devices to stop ringing when one of
// them ends an outgoing 1:1 call nobody answered: the phone gives up ringing after about
// 45 s and says so with <terminate reason="timeout">. The server routes call signaling per
// device, so a companion that is not told rings on to its own timeout (seen on a real call
// on 2026-12-14: a linked companion rang 44 s past the phone's timeout). The reference
// leaves a terminate to deregister the call and dismisses only on accept or decline.
func (e *engine) dismissAfterCalleeTerminate(ev *events.CallTerminate) {
	e.mu.Lock()
	m := e.calls[ev.CallID]
	if m == nil || m.group || m.direction != CallDirectionOutgoing || !m.answeredBy.IsEmpty() ||
		ev.From.IsEmpty() || len(m.rungDevices) == 0 {
		e.mu.Unlock()
		return
	}
	devices := withoutCallDevice(m.rungDevices, ev.From)
	m.rungDevices = nil
	creator := m.creator
	e.mu.Unlock()
	for _, dev := range devices {
		params := &signaling.TerminateParams{CallID: ev.CallID, To: dev, CallCreator: creator}
		if ev.Reason != "" {
			reason := ev.Reason
			params.Reason = &reason
		}
		term := signaling.BuildTerminate(params)
		term.Attrs["id"] = e.nextCallNodeID()
		if err := e.transmitCallNode(context.Background(), term); err != nil {
			e.c.log.Warn().Err(err).Str("call_id", ev.CallID).Str("device", dev.String()).Msg("dismiss callee device failed")
			continue
		}
		e.c.log.Debug().Str("call_id", ev.CallID).Str("device", dev.String()).Str("reason", ev.Reason).Msg("dismissed callee device after another one ended the call")
	}
}

// endIfNobodyRings ends an outgoing 1:1 call a device answered busy to, once no other
// device of the callee is ringing. m is the call the busy reject was for: a call replaced
// under the same id is left alone.
func (e *engine) endIfNobodyRings(callID string, m *engineCall) {
	e.mu.Lock()
	if e.calls[callID] != m || !m.answeredBy.IsEmpty() || len(m.busyDevices) == 0 || m.stillRinging() > 0 {
		e.mu.Unlock()
		return
	}
	reason := EndReasonBusy
	if m.busyReason != rejectReasonBusy {
		reason = m.busyReason
	}
	e.mu.Unlock()
	e.c.log.Info().Str("call_id", callID).Str("reason", reason).Msg("no device of the peer is ringing; ending the call")
	e.endCall(callID, reason)
}

// terminateTargets says who a <terminate> for the call goes to. An outgoing 1:1 call that
// nobody answered is still ringing on every device of the callee, and the server routes
// call signaling per device: each one gets its own <terminate>, or it rings on until its
// own timeout.
func (e *engine) terminateTargets(c *Call) (targets []types.JID, creator types.JID) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/direct_control.rs#L121-L176
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.calls[c.id]
	if m == nil {
		return []types.JID{c.peer}, c.peer
	}
	if m.direction == CallDirectionOutgoing && !m.group && m.answeredBy.IsEmpty() && len(m.rungDevices) > 0 {
		return slices.Clone(m.rungDevices), m.creator
	}
	return []types.JID{m.from}, m.creator
}

// sendTerminates sends one <terminate> to each target and returns the first failure.
func (e *engine) sendTerminates(callID string, creator types.JID, targets []types.JID) error {
	var failure error
	for _, to := range targets {
		term := signaling.BuildTerminate(&signaling.TerminateParams{CallID: callID, To: to, CallCreator: creator})
		term.Attrs["id"] = e.nextCallNodeID()
		if err := e.transmitCallNode(context.Background(), term); err != nil && failure == nil {
			failure = fmt.Errorf("send terminate: %w", err)
		}
	}
	return failure
}

// endCall ends a live call from here with reason and tells the peer. Hangup is the same
// with the reason "hangup".
func (e *engine) endCall(callID, reason string) {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.call == nil || m.call.State() == CallPhaseEnded {
		e.mu.Unlock()
		return
	}
	call := m.call
	e.mu.Unlock()
	targets, creator := e.terminateTargets(call)
	e.finishCall(callID, reason)
	if err := e.sendTerminates(callID, creator, targets); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", callID).Str("reason", reason).Msg("failed to tell the peer the call ended")
	}
}

// failMedia ends a 1:1 call whose media never came up: without it the
// call stays "connecting" on both sides until someone gives up. A group call is left to its
// own control plane.
func (e *engine) failMedia(callID, reason string) {
	e.mu.Lock()
	m := e.calls[callID]
	group := m != nil && m.group
	e.mu.Unlock()
	if m == nil || group {
		return
	}
	e.c.log.Warn().Str("call_id", callID).Str("reason", reason).Msg("call media failed; ending the call")
	e.c.diag.Emit("meta", map[string]any{"event": "media_failed", "call_id": callID, "reason": reason})
	e.endCall(callID, reason)
}

// watchOfferRelay ends an outgoing 1:1 call whose offer brought no relay: the server acks
// an offer with the relay allocation, and one that got none will never have media.
func (e *engine) watchOfferRelay(callID string, m *engineCall) {
	time.AfterFunc(offerRelayTimeout, func() {
		e.mu.Lock()
		waiting := e.calls[callID] == m && m.relay == nil && !m.started
		e.mu.Unlock()
		if waiting {
			e.failMedia(callID, EndReasonOfferTimeout)
		}
	})
}

// reportLateCall hands a stale 1:1 offer to the application as a call it missed. A group
// invite is left out, and so is an offer that already says how the call ended (answered or
// declined on another device of this account): neither is a call nobody took.
func (e *engine) reportLateCall(ev *events.CallOffer, queuedSecs int) {
	fn := e.c.lateCallHandler()
	if fn == nil || ev.Data == nil {
		return
	}
	if _, isGroup, err := signaling.ParseGroupInviteSnapshot(ev.Data); err != nil || isGroup {
		return
	}
	oag := ev.Data.AttrGetter()
	if oag.OptionalString("is_call_ended") == "1" || oag.OptionalString("terminate_reason") != "" {
		return
	}
	fn(LateCall{
		ID:     ev.CallID,
		From:   ev.From,
		Video:  signaling.OfferHasVideo(ev.Data),
		Queued: time.Duration(queuedSecs) * time.Second,
	})
}

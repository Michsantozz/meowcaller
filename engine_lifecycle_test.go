package meowcaller

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"github.com/purpshell/meowcaller/signaling"
)

type lifecycleAudioSource struct {
	closeCount int
}

func (s *lifecycleAudioSource) ReadFrame() ([]float32, error) {
	return nil, errors.New("unused")
}

func (s *lifecycleAudioSource) Close() error {
	s.closeCount++
	return nil
}

type lifecycleAudioSink struct {
	closeCount int
}

func (s *lifecycleAudioSink) WriteFrame([]float32) error {
	return nil
}

func (s *lifecycleAudioSink) Close() error {
	s.closeCount++
	return nil
}

func testEngineWithOutgoingCall() (*engine, *Call) {
	c := &Client{}
	c.eng = newEngine(c)
	call := &Call{eng: c.eng, id: "CID", peer: peerJID(), phase: CallPhaseCalling}
	c.eng.calls["CID"] = &engineCall{
		call:        call,
		direction:   CallDirectionOutgoing,
		from:        peerJID(),
		creator:     creatorJID(),
		localVideo:  true,
		remoteVideo: true,
	}
	return c.eng, call
}

func videoStateNode(state int) *waBinary.Node {
	return &waBinary.Node{Tag: "video", Attrs: waBinary.Attrs{
		"call-id": "CID", "state": strconv.Itoa(state),
	}}
}

func senderVideoState(sender *videoSender) (active, gated bool) {
	sender.mu.Lock()
	defer sender.mu.Unlock()
	return sender.active, sender.sendGated
}

func TestCallVideoUpgradeGatesUntilPeerAcceptAndCanStop(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.videoTx = &videoSender{}
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}

	if err := call.StartVideo(); err != nil {
		t.Fatalf("StartVideo: %v", err)
	}
	if len(sent) != 1 || sent[0].GetChildren()[0].AttrGetter().Int("state") != signaling.VideoStateUpgradeRequestV2 {
		t.Fatalf("StartVideo sent %#v, want one state=11 stanza", sent)
	}
	if orientation, ok := sent[0].GetChildren()[0].Attrs["device_orientation"]; !ok || orientation != "0" {
		t.Fatalf("StartVideo orientation = %v, want explicit 0", orientation)
	}
	if active, gated := senderVideoState(m.videoTx); !active || !gated {
		t.Fatalf("upgrade sender state = active:%v gated:%v, want true,true", active, gated)
	}

	eng.onVideoStanza(videoStateNode(signaling.VideoStateUpgradeAccept))
	if len(sent) != 2 || sent[1].GetChildren()[0].AttrGetter().Int("state") != signaling.VideoStateEnabled {
		t.Fatalf("peer acceptance sent %#v, want state=1 announcement after state=4", sent)
	}
	if orientation, ok := sent[1].GetChildren()[0].Attrs["device_orientation"]; !ok || orientation != "0" {
		t.Fatalf("enabled announcement orientation = %v, want explicit 0", orientation)
	}
	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("accepted sender state = active:%v gated:%v, want true,false", active, gated)
	}

	if err := call.StopVideo(); err != nil {
		t.Fatalf("StopVideo: %v", err)
	}
	if len(sent) != 3 || sent[2].GetChildren()[0].AttrGetter().Int("state") != signaling.VideoStateStopped {
		t.Fatalf("StopVideo sent %#v, want trailing state=6 stanza", sent)
	}
	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("video sender remained active after StopVideo")
	}
	if call.IsSendingVideo() {
		t.Fatal("call remained marked as sending video after StopVideo")
	}
	if !call.IsReceivingVideo() || !call.IsVideo() {
		t.Fatal("stopping local video also stopped the peer video flow")
	}
}

func TestSetVideoEnabledOnlyTogglesLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.videoTx = &videoSender{active: true}
	var states []int
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		states = append(states, node.GetChildren()[0].AttrGetter().Int("state"))
		return nil
	}

	if err := call.SetVideoEnabled(false); err != nil {
		t.Fatalf("SetVideoEnabled(false): %v", err)
	}
	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("disabling local video left sender active")
	}
	if call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("disabled state = send:%v receive:%v, want false,true", call.IsSendingVideo(), call.IsReceivingVideo())
	}

	if err := call.SetVideoEnabled(true); err != nil {
		t.Fatalf("SetVideoEnabled(true): %v", err)
	}
	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("enabled sender state = active:%v gated:%v, want true,false", active, gated)
	}
	if !call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("enabled state = send:%v receive:%v, want true,true", call.IsSendingVideo(), call.IsReceivingVideo())
	}
	if len(states) != 2 || states[0] != signaling.VideoStateDisabled || states[1] != signaling.VideoStateEnabled {
		t.Fatalf("toggle states = %v, want [0 1]", states)
	}
}

func TestCallAcceptVideoPreservesDisabledLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.peerVideoUpgrade = true
	m.videoTx = &videoSender{}
	var states []int
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		states = append(states, node.GetChildren()[0].AttrGetter().Int("state"))
		return nil
	}

	if err := call.AcceptVideo(); err != nil {
		t.Fatalf("AcceptVideo: %v", err)
	}
	if len(states) != 2 || states[0] != signaling.VideoStateStopped || states[1] != signaling.VideoStateUpgradeAccept {
		t.Fatalf("AcceptVideo states = %v, want [6 4]", states)
	}
	if active, gated := senderVideoState(m.videoTx); active || gated {
		t.Fatalf("accepted sender state = active:%v gated:%v, want false,false", active, gated)
	}
	if call.IsSendingVideo() {
		t.Fatal("accepting peer video enabled the local sender")
	}
}

func TestCallAcceptVideoPreservesEnabledLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerVideoUpgrade = true
	m.videoTx = &videoSender{active: true}
	var states []int
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		states = append(states, node.GetChildren()[0].AttrGetter().Int("state"))
		return nil
	}

	if err := call.AcceptVideo(); err != nil {
		t.Fatalf("AcceptVideo: %v", err)
	}
	if len(states) != 1 || states[0] != signaling.VideoStateUpgradeAccept {
		t.Fatalf("AcceptVideo states = %v, want [4]", states)
	}
	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("accepted sender state = active:%v gated:%v, want true,false", active, gated)
	}
}

func TestInboundVideoStopOnlyDisablesRemoteFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.videoTx = &videoSender{active: true}
	var got VideoState
	call.OnVideoState(func(state VideoState) { got = state })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateStopped))

	if got.Raw != signaling.VideoStateStopped {
		t.Fatalf("video callback state = %d, want 6", got.Raw)
	}
	if active, _ := senderVideoState(m.videoTx); !active {
		t.Fatal("peer stopping video disabled the local sender")
	}
	if !call.IsSendingVideo() || call.IsReceivingVideo() || !call.IsVideo() {
		t.Fatalf("directional state after peer stop = send:%v receive:%v any:%v, want true,false,true",
			call.IsSendingVideo(), call.IsReceivingVideo(), call.IsVideo())
	}
}

func TestInboundVideoEnabledDoesNotRestartLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.remoteVideo = false
	m.videoTx = &videoSender{}

	eng.onVideoStanza(videoStateNode(signaling.VideoStateEnabled))

	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("peer enabling video restarted the local sender")
	}
	if call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("directional state after peer enable = send:%v receive:%v, want false,true",
			call.IsSendingVideo(), call.IsReceivingVideo())
	}
}

func TestInboundVideoEnabledAcceptsPendingLocalUpgrade(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = true
	m.remoteVideo = false
	m.videoGate = true
	m.videoTx = &videoSender{active: true, sendGated: true}
	var keyframeRequests int
	call.OnVideoKeyframeRequest(func() { keyframeRequests++ })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateEnabled))

	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("pending sender after peer enabled = active:%v gated:%v, want true,false", active, gated)
	}
	if !call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("video flows after peer enabled = send:%v receive:%v, want true,true",
			call.IsSendingVideo(), call.IsReceivingVideo())
	}
	if keyframeRequests != 1 {
		t.Fatalf("keyframe requests = %d, want 1", keyframeRequests)
	}
}

func TestInboundVideoUpgradeWaitsForExplicitAcceptance(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.videoTx = &videoSender{}
	var sent int
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		sent++
		return nil
	}
	var got VideoState
	call.OnVideoState(func(state VideoState) { got = state })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateUpgradeRequestV2))

	if !got.Upgrade || got.Raw != signaling.VideoStateUpgradeRequestV2 {
		t.Fatalf("video callback = %+v, want pending state 11", got)
	}
	if sent != 0 {
		t.Fatalf("inbound upgrade auto-sent %d signaling stanzas", sent)
	}
	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("inbound upgrade activated video before explicit acceptance")
	}
	if !m.peerVideoUpgrade {
		t.Fatal("inbound upgrade was not marked pending")
	}
}

func TestVideoAcceptanceRequestsSourceKeyframe(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.calls[call.ID()].videoTx = &videoSender{}
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	var requests int
	call.OnVideoKeyframeRequest(func() { requests++ })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateUpgradeAccept))

	if requests != 1 {
		t.Fatalf("keyframe requests = %d, want 1", requests)
	}
}

func TestCallSetsVideoOrientation(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	var sent waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = node
		return nil
	}

	if err := call.SetVideoOrientation(2); err != nil {
		t.Fatalf("SetVideoOrientation: %v", err)
	}
	video := sent.GetChildren()[0].AttrGetter()
	if video.Int("state") != signaling.VideoStateEnabled || video.Int("device_orientation") != 2 {
		t.Fatalf("orientation stanza attrs = %#v", sent.GetChildren()[0].Attrs)
	}
	if err := call.SetVideoOrientation(4); err == nil {
		t.Fatal("SetVideoOrientation accepted orientation 4")
	}
}

func TestHangupTearsDownLocallyWhenSignalingFails(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	var canceled bool
	eng.calls[call.ID()].cancel = func() { canceled = true }
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		return errors.New("network unavailable")
	}
	var reason string
	call.OnEnd(func(got string) { reason = got })

	err := call.Hangup()

	if err == nil {
		t.Fatal("Hangup returned nil after signaling failure")
	}
	if !canceled {
		t.Fatal("Hangup did not cancel local media")
	}
	if call.State() != CallPhaseEnded || reason != "hangup" {
		t.Fatalf("local end state = (%d, %q), want (Ended, hangup)", call.State(), reason)
	}
	if eng.lookup(call.ID()) != nil {
		t.Fatal("Hangup retained ended call in engine registry")
	}
}

func TestOutgoingPeerAcceptLifecycle(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	from := types.JID{User: "222222222222222", Server: types.HiddenUserServer}

	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: from},
	})
	if got := call.State(); got != CallPhaseRinging {
		t.Fatalf("after preaccept phase = %d, want Ringing", got)
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: from},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	if got := call.State(); got != CallPhaseConnecting {
		t.Fatalf("after accept phase = %d, want Connecting", got)
	}
}

func TestOutgoingAcceptRekeysToAnsweringDevice(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	answeringDevice := peerJID()
	answeringDevice.Device = 7
	var rekeyed string
	m.rekeyPeer = func(peer string) error {
		rekeyed = peer
		return nil
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: answeringDevice},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if rekeyed != answeringDevice.String() {
		t.Fatalf("rekeyed peer = %q, want %q", rekeyed, answeringDevice.String())
	}
	eng.mu.Lock()
	gotPeer, gotFrom := m.peerLID, m.from
	eng.mu.Unlock()
	if gotPeer != answeringDevice.String() || gotFrom != answeringDevice {
		t.Fatalf("accepted routing = (%q, %s), want (%q, %s)", gotPeer, gotFrom, answeringDevice.String(), answeringDevice)
	}
}

func TestParseRelayDataResolvesElectedPeerDevice(t *testing.T) {
	primary := peerJID()
	companion := peerJID()
	companion.Device = 7
	relay := &waBinary.Node{
		Tag:   "relay",
		Attrs: waBinary.Attrs{"peer_pid": "2", "self_pid": "1"},
		Content: []waBinary.Node{
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "0", "jid": primary}},
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": companion}},
		},
	}

	rd := parseRelayData(relay)

	if rd.peerJID != companion {
		t.Fatalf("relay peer = %s, want %s", rd.peerJID, companion)
	}
}

func TestRelayRekeysToElectedPeerDevice(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	companion := peerJID()
	companion.Device = 7
	var rekeyed string
	m.rekeyPeer = func(peer string) error {
		rekeyed = peer
		return nil
	}
	relay := &waBinary.Node{
		Tag:   "relay",
		Attrs: waBinary.Attrs{"peer_pid": "2"},
		Content: []waBinary.Node{
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": companion}},
		},
	}

	eng.onRelay(call.ID(), relay)

	if rekeyed != companion.String() {
		t.Fatalf("rekeyed peer = %q, want %q", rekeyed, companion.String())
	}
	eng.mu.Lock()
	gotPeer := m.peerLID
	eng.mu.Unlock()
	if gotPeer != companion.String() {
		t.Fatalf("stored peer = %q, want %q", gotPeer, companion.String())
	}
}

func TestUnqualifiedAcceptPreservesRelayElectedPeerDevice(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	companion := peerJID()
	companion.Device = 7
	var rekeyed []string
	m.rekeyPeer = func(peer string) error {
		rekeyed = append(rekeyed, peer)
		return nil
	}
	relay := &waBinary.Node{
		Tag:   "relay",
		Attrs: waBinary.Attrs{"peer_pid": "2"},
		Content: []waBinary.Node{
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": companion}},
		},
	}
	eng.onRelay(call.ID(), relay)

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if len(rekeyed) != 1 || rekeyed[0] != companion.String() {
		t.Fatalf("rekeyed peers = %v, want only %q", rekeyed, companion.String())
	}
	eng.mu.Lock()
	gotPeer := m.peerLID
	eng.mu.Unlock()
	if gotPeer != companion.String() {
		t.Fatalf("stored peer after accept = %q, want %q", gotPeer, companion.String())
	}
}

func TestOutgoingPeerAcceptCallbackFiresOnceAfterMediaStarted(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	call.setPhase(CallPhaseConnecting)
	var accepted int
	call.OnPeerAccept(func() { accepted++ })
	event := &events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	}

	eng.onAccept(event)
	eng.onAccept(event)

	if accepted != 1 {
		t.Fatalf("peer accept callbacks = %d, want 1", accepted)
	}
}

func TestOutgoingPeerAcceptCallbackReplaysAfterRegistration(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	var accepted int

	call.OnPeerAccept(func() { accepted++ })

	if accepted != 1 {
		t.Fatalf("late peer accept callbacks = %d, want 1", accepted)
	}
}

func TestOutgoingPeerAcceptIgnoredAfterCallEnded(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	call.setPhase(CallPhaseEnded)
	var accepted int
	call.OnPeerAccept(func() { accepted++ })

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if accepted != 0 {
		t.Fatalf("peer accept callbacks after end = %d, want 0", accepted)
	}
}

func TestOutgoingPeerAcceptDoesNotRegressActiveCall(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	call.setPhase(CallPhaseActive)

	eng.onPreAccept(&events.CallPreAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID"}})
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID"},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	if got := call.State(); got != CallPhaseActive {
		t.Fatalf("phase = %d, want Active", got)
	}
}

func TestPeerRejectEndsCall(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	var reason string
	call.OnEnd(func(r string) { reason = r })

	eng.onReject(&events.CallReject{BasicCallMeta: types.BasicCallMeta{CallID: "CID"}})
	if got := call.State(); got != CallPhaseEnded {
		t.Fatalf("phase = %d, want Ended", got)
	}
	if reason != "rejected" {
		t.Fatalf("reason = %q, want rejected", reason)
	}
}

func TestFinishCallClosesAttachedAudioDevices(t *testing.T) {
	source := &lifecycleAudioSource{}
	sink := &lifecycleAudioSink{}
	call := &Call{id: "CALL", phase: CallPhaseActive}
	call.Play(source)
	call.Receive(sink)
	eng := &engine{calls: map[string]*engineCall{
		"CALL": {call: call},
	}}

	eng.finishCall("CALL", "done")

	if source.closeCount != 1 {
		t.Fatalf("audio source close count = %d, want 1", source.closeCount)
	}
	if sink.closeCount != 1 {
		t.Fatalf("audio sink close count = %d, want 1", sink.closeCount)
	}
}

func TestTerminateFromADeviceThatDidNotAnswerIsNotTheCallEnding(t *testing.T) {
	eng, _ := testEngineWithOutgoingCall()
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	companion := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	terminate := func(from types.JID) *events.CallTerminate {
		return &events.CallTerminate{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: from}}
	}

	if eng.terminateFromRingingSibling(terminate(companion)) {
		t.Fatal("before anyone answered, a terminate from any device ends the call")
	}
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: phone},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	if !eng.terminateFromRingingSibling(terminate(companion)) {
		t.Fatal("a terminate from a device that did not answer must not end the answered call")
	}
	if eng.terminateFromRingingSibling(terminate(phone)) {
		t.Fatal("a terminate from the device that answered ends the call")
	}
	stranger := types.JID{User: "333333333333333", Server: types.HiddenUserServer, Device: 80}
	if eng.terminateFromRingingSibling(terminate(stranger)) {
		t.Fatal("a terminate from another account is not a ringing sibling")
	}
}

func TestOutgoingAcceptDismissesThePeersOtherRingingDevices(t *testing.T) {
	eng, _ := testEngineWithOutgoingCall()
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	companion := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	eng.calls["CID"].ringDevices = []types.JID{phone, companion}
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}
	accept := &events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: phone},
		Data:          &waBinary.Node{Tag: "accept"},
	}

	eng.onAccept(accept)
	eng.onAccept(accept)

	// The caller's <transport> to the device that answered goes out too.
	sent = slices.DeleteFunc(sent, func(node waBinary.Node) bool { return callAction(node) != "terminate" })
	if len(sent) != 1 {
		t.Fatalf("sent %d call nodes, want one terminate to the device that did not answer", len(sent))
	}
	if to, _ := sent[0].Attrs["to"].(types.JID); to != companion {
		t.Fatalf("terminate to = %v, want %v", sent[0].Attrs["to"], companion)
	}
	if id, _ := sent[0].Attrs["id"].(string); id == "" {
		t.Fatal("terminate has no stanza id")
	}
	children, _ := sent[0].Content.([]waBinary.Node)
	if len(children) != 1 || children[0].Tag != "terminate" {
		t.Fatalf("call content = %v, want one terminate", sent[0].Content)
	}
	term := children[0]
	if term.Attrs["reason"] != "accepted_elsewhere" || term.Attrs["call-id"] != "CID" || term.Attrs["call-creator"] != creatorJID() {
		t.Fatalf("terminate attrs = %v", term.Attrs)
	}
	if content, _ := term.Content.([]waBinary.Node); len(content) != 0 {
		t.Fatalf("terminate content = %v, want none: one stanza per device, no destination block", term.Content)
	}
}

// callAction names the action a sent <call> stanza carries.
func callAction(node waBinary.Node) string {
	children, _ := node.Content.([]waBinary.Node)
	if len(children) != 1 {
		return ""
	}
	return children[0].Tag
}

func outgoingCallRinging(devices ...types.JID) (*engine, *Call, *[]waBinary.Node) {
	eng, call := testEngineWithOutgoingCall()
	eng.calls["CID"].ringDevices = devices
	sent := &[]waBinary.Node{}
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		*sent = append(*sent, node)
		return nil
	}
	return eng, call, sent
}

func rejectFrom(device types.JID, reason string) *events.CallReject {
	attrs := waBinary.Attrs{"call-id": "CID"}
	if reason != "" {
		attrs["reason"] = reason
	}
	return &events.CallReject{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: device},
		Data:          &waBinary.Node{Tag: "reject", Attrs: attrs},
	}
}

func TestHangupBeforeAnswerTerminatesEveryRingingDevice(t *testing.T) {
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	companion := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	_, call, sent := outgoingCallRinging(phone, companion)

	if err := call.Hangup(); err != nil {
		t.Fatalf("Hangup: %v", err)
	}

	if len(*sent) != 2 {
		t.Fatalf("sent %d call nodes, want one terminate per ringing device", len(*sent))
	}
	for i, want := range []types.JID{phone, companion} {
		node := (*sent)[i]
		if to, _ := node.Attrs["to"].(types.JID); to != want || callAction(node) != "terminate" {
			t.Fatalf("node %d = %s to %v, want terminate to %v", i, callAction(node), node.Attrs["to"], want)
		}
		if id, _ := node.Attrs["id"].(string); id == "" {
			t.Fatalf("terminate %d has no stanza id", i)
		}
	}
}

func TestHangupAfterAnswerTerminatesOnlyTheAnsweringDevice(t *testing.T) {
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	companion := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	eng, call, sent := outgoingCallRinging(phone, companion)
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: companion},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	*sent = nil

	if err := call.Hangup(); err != nil {
		t.Fatalf("Hangup: %v", err)
	}

	if len(*sent) != 1 {
		t.Fatalf("sent %d call nodes, want one terminate", len(*sent))
	}
	if to, _ := (*sent)[0].Attrs["to"].(types.JID); to != companion {
		t.Fatalf("terminate to = %v, want the device that answered %v", (*sent)[0].Attrs["to"], companion)
	}
}

func TestBusyDeviceLeavesTheOthersRinging(t *testing.T) {
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	companion := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	eng, call, sent := outgoingCallRinging(phone, companion)
	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: phone},
		Data:          &waBinary.Node{Tag: "preaccept"},
	})

	eng.onReject(rejectFrom(companion, "busy"))

	if call.State() == CallPhaseEnded {
		t.Fatal("a busy companion ended a call still ringing on the phone")
	}
	if len(*sent) != 0 {
		t.Fatalf("sent %d call nodes, want none: the phone goes on ringing", len(*sent))
	}

	// The phone answers: the busy companion is not ringing, so it gets no dismissal.
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: phone},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	for _, node := range *sent {
		if callAction(node) == "terminate" {
			t.Fatalf("terminate to %v after the phone answered, want none", node.Attrs["to"])
		}
	}
}

func TestBusyOnEveryRingingDeviceEndsTheCallAsBusy(t *testing.T) {
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	offline := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	eng, call, sent := outgoingCallRinging(phone, offline)
	var reason string
	call.OnEnd(func(r string) { reason = r })
	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: phone},
		Data:          &waBinary.Node{Tag: "preaccept"},
	})

	eng.onReject(rejectFrom(phone, "busy"))

	if call.State() != CallPhaseEnded || reason != EndReasonBusy {
		t.Fatalf("end state = (%d, %q), want (Ended, busy)", call.State(), reason)
	}
	// The device that never started ringing is told the call is over.
	if len(*sent) != 1 || callAction((*sent)[0]) != "terminate" {
		t.Fatalf("sent %d call nodes, want one terminate", len(*sent))
	}
	if to, _ := (*sent)[0].Attrs["to"].(types.JID); to != offline {
		t.Fatalf("terminate to = %v, want %v", (*sent)[0].Attrs["to"], offline)
	}
}

func TestDeclineDismissesThePeersOtherDevicesAsRejectedElsewhere(t *testing.T) {
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	companion := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	eng, call, sent := outgoingCallRinging(phone, companion)
	var reason string
	call.OnEnd(func(r string) { reason = r })

	eng.onReject(rejectFrom(phone, ""))

	if call.State() != CallPhaseEnded || reason != "rejected" {
		t.Fatalf("end state = (%d, %q), want (Ended, rejected)", call.State(), reason)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d call nodes, want one terminate to the device that did not decline", len(*sent))
	}
	if to, _ := (*sent)[0].Attrs["to"].(types.JID); to != companion {
		t.Fatalf("terminate to = %v, want %v", (*sent)[0].Attrs["to"], companion)
	}
	children, _ := (*sent)[0].Content.([]waBinary.Node)
	if children[0].Attrs["reason"] != "rejected_elsewhere" {
		t.Fatalf("terminate reason = %v, want rejected_elsewhere", children[0].Attrs["reason"])
	}
}

func TestRejectFromADeviceThatDidNotAnswerIsIgnored(t *testing.T) {
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	companion := types.JID{User: "222222222222222", Server: types.HiddenUserServer, Device: 80}
	eng, call, _ := outgoingCallRinging(phone, companion)
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: phone},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	eng.onReject(rejectFrom(companion, ""))

	if call.State() == CallPhaseEnded {
		t.Fatal("a reject from a device that did not answer ended an answered call")
	}
}

func TestStaleOfferFromTheOfflineQueueDoesNotRing(t *testing.T) {
	for _, tc := range []struct {
		queued string
		stale  bool
	}{{"3", false}, {"29", false}, {"30", true}, {"45", true}, {"", false}} {
		c := &Client{}
		c.eng = newEngine(c)
		offer := waBinary.Node{Tag: "offer", Attrs: waBinary.Attrs{"call-id": "CID"}}
		attrs := waBinary.Attrs{"offline": "1"}
		if tc.queued != "" {
			attrs["e"] = tc.queued
		}
		c.eng.onCallRaw(&waBinary.Node{Tag: "call", Attrs: attrs, Content: []waBinary.Node{offer}})

		if _, stale := c.eng.takeStaleOffer("CID"); stale != tc.stale {
			t.Fatalf("offer queued %q s: stale = %v, want %v", tc.queued, stale, tc.stale)
		}
		if _, again := c.eng.takeStaleOffer("CID"); again {
			t.Fatalf("offer queued %q s: the stale mark was not consumed", tc.queued)
		}
	}
}

func TestMediaFailureEndsTheCallAndTellsThePeer(t *testing.T) {
	phone := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	eng, call, sent := outgoingCallRinging(phone)
	var reason string
	call.OnEnd(func(r string) { reason = r })

	eng.failMedia("CID", EndReasonMediaFailed)
	eng.failMedia("CID", EndReasonMediaFailed)

	if call.State() != CallPhaseEnded || reason != EndReasonMediaFailed {
		t.Fatalf("end state = (%d, %q), want (Ended, media_failed)", call.State(), reason)
	}
	if len(*sent) != 1 || callAction((*sent)[0]) != "terminate" {
		t.Fatalf("sent %d call nodes, want one terminate", len(*sent))
	}
}

func TestStaleOfferIsReportedAsALateCall(t *testing.T) {
	from := types.NewJID("111", types.HiddenUserServer)
	for _, tc := range []struct {
		name   string
		attrs  waBinary.Attrs
		kids   []waBinary.Node
		report bool
		video  bool
	}{
		{name: "voice", report: true},
		{name: "video", kids: []waBinary.Node{{Tag: "video"}}, report: true, video: true},
		{name: "answered on another device", attrs: waBinary.Attrs{"terminate_reason": "accepted_elsewhere"}},
		{name: "already ended", attrs: waBinary.Attrs{"is_call_ended": "1"}},
	} {
		c := &Client{}
		c.eng = newEngine(c)
		var got []LateCall
		c.OnLateCall(func(l LateCall) { got = append(got, l) })
		attrs := waBinary.Attrs{"call-id": "CID"}
		for k, v := range tc.attrs {
			attrs[k] = v
		}
		ev := &events.CallOffer{Data: &waBinary.Node{Tag: "offer", Attrs: attrs, Content: tc.kids}}
		ev.CallID, ev.From = "CID", from
		c.eng.reportLateCall(ev, 45)

		if !tc.report {
			if len(got) != 0 {
				t.Fatalf("%s: reported as a late call", tc.name)
			}
			continue
		}
		if len(got) != 1 || got[0].ID != "CID" || got[0].From != from || got[0].Video != tc.video || got[0].Queued != 45*time.Second {
			t.Fatalf("%s: late call = %+v", tc.name, got)
		}
	}
}

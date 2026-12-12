package meowcaller

import (
	"testing"
	"time"

	"github.com/purpshell/meowcaller/rtp"
)

func TestRequestVideoKeyframeNeedsActiveMedia(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	if err := call.RequestVideoKeyframe(); err == nil {
		t.Fatal("RequestVideoKeyframe before media started returned nil error")
	}

	requests := 0
	eng.mu.Lock()
	eng.calls["CID"].requestKeyframe = func() { requests++ }
	eng.mu.Unlock()
	if err := call.RequestVideoKeyframe(); err != nil {
		t.Fatalf("RequestVideoKeyframe with live media: %v", err)
	}
	if requests != 1 {
		t.Fatalf("media loop received %d keyframe requests, want 1", requests)
	}
}

// A peer's PLI/FIR reaches the application's encoder and leaves our stream alone: the deltas that
// follow still go out, since the peer's decoder needs only our next IDR and our stream is intact.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/engine.rs#L12197-L12253
func TestPeerKeyframeRequestAsksTheApplicationWithoutGatingDeltas(t *testing.T) {
	_, call := testEngineWithOutgoingCall()
	requests := 0
	call.OnVideoKeyframeRequest(func() { requests++ })
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	sender := &videoSender{
		pipe:             pipe,
		stream:           rtp.NewVideoRtpStream(0x55667788, 4500),
		active:           true,
		keyframeRequired: true,
	}
	idr := []byte{0, 0, 0, 1, 0x65, 1, 2, 3}
	delta := []byte{0, 0, 0, 1, 0x41, 1, 2, 3}
	if packets := sender.protectAccessUnit(idr, 50*time.Millisecond); len(packets) != 1 {
		t.Fatalf("the initial IDR produced %d packets, want 1", len(packets))
	}
	if packets := sender.protectAccessUnit(delta, 50*time.Millisecond); len(packets) != 1 {
		t.Fatalf("delta after the IDR produced %d packets, want 1", len(packets))
	}

	if !passOnPeerKeyframeRequest(sender, call) {
		t.Fatal("a peer keyframe request was not passed on while our video was going out")
	}
	if requests != 1 {
		t.Fatalf("application heard %d keyframe requests, want 1", requests)
	}
	// Our stream is intact, so the deltas keep going: gating them on a PLI froze our video for a
	// whole GOP on each of the periodic PLIs real peers send.
	for i := range 3 {
		if packets := sender.protectAccessUnit(delta, 50*time.Millisecond); len(packets) != 1 {
			t.Fatalf("delta %d after a peer keyframe request produced %d packets, want 1", i, len(packets))
		}
	}
	sender.mu.Lock()
	required := sender.keyframeRequired
	sender.mu.Unlock()
	if required {
		t.Fatal("a peer keyframe request gated our own stream on an IDR")
	}

	// While our video cannot go out, an IDR made for the request would be dropped: say nothing.
	sender.enable(true)
	if passOnPeerKeyframeRequest(sender, call) {
		t.Fatal("a peer keyframe request was passed on while our video was gated")
	}
	sender.disable()
	if passOnPeerKeyframeRequest(sender, call) {
		t.Fatal("a peer keyframe request was passed on while our video was off")
	}
	if passOnPeerKeyframeRequest(nil, call) {
		t.Fatal("a peer keyframe request was passed on with no video sender")
	}
	if requests != 1 {
		t.Fatalf("application heard %d keyframe requests, want still 1", requests)
	}
}

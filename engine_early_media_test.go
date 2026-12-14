package meowcaller

import (
	"context"
	"testing"

	waBinary "github.com/polymorfa/hypermeow/binary"
)

func testEngineWithRingingIncomingCall() (*engine, *Call, *int) {
	c := &Client{}
	c.eng = newEngine(c)
	call := &Call{eng: c.eng, id: "CID", peer: peerJID(), phase: CallPhaseRinging}
	ready := 0
	call.OnReady(func() { ready++ })
	c.eng.calls["CID"] = &engineCall{
		call:      call,
		direction: CallDirectionIncoming,
		from:      peerJID(),
		creator:   creatorJID(),
	}
	// Answer sends the <accept> at once.
	c.eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	return c.eng, call, &ready
}

func TestFirstInboundRTPWhileRingingWaitsForAnswer(t *testing.T) {
	eng, call, ready := testEngineWithRingingIncomingCall()

	eng.onFirstInboundRTP("CID", call)
	if call.State() != CallPhaseRinging || *ready != 0 {
		t.Fatalf("before answer: phase=%v ready=%d, want ringing and not ready", call.State(), *ready)
	}

	if err := eng.answer(call); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if call.State() != CallPhaseActive || *ready != 1 {
		t.Fatalf("after answer: phase=%v ready=%d, want active and ready once", call.State(), *ready)
	}
}

func TestFirstInboundRTPAfterAnswerActivates(t *testing.T) {
	eng, call, ready := testEngineWithRingingIncomingCall()

	if err := eng.answer(call); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if call.State() != CallPhaseConnecting || *ready != 0 {
		t.Fatalf("after answer: phase=%v ready=%d, want connecting", call.State(), *ready)
	}

	eng.onFirstInboundRTP("CID", call)
	if call.State() != CallPhaseActive || *ready != 1 {
		t.Fatalf("after first RTP: phase=%v ready=%d, want active and ready once", call.State(), *ready)
	}
}

func TestRingingCallDoesNotStartMediaBeforeTheAnswer(t *testing.T) {
	eng, _, _ := testEngineWithRingingIncomingCall()
	m := eng.calls["CID"]
	m.relay = &relayData{}
	m.callKey = make([]byte, 32)

	eng.maybeStartMedia("CID")

	if m.started {
		t.Fatal("a ringing call dialed the relay before it was answered")
	}
}

package meowcaller

import (
	"context"
	"testing"
	"time"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
)

func te2(name, authTokenID, c2rRTT, isFNA string, ip [4]byte) waBinary.Node {
	attrs := waBinary.Attrs{"relay_name": name, "relay_id": "1", "token_id": "0", "auth_token_id": authTokenID}
	if c2rRTT != "" {
		attrs["c2r_rtt"] = c2rRTT
	}
	if isFNA != "" {
		attrs["is_fna"] = isFNA
	}
	return waBinary.Node{Tag: "te2", Attrs: attrs, Content: []byte{ip[0], ip[1], ip[2], ip[3], 0x0d, 0x96}}
}

func TestInboundRelayWithoutFNAPicksLowestRTTPeerRelay(t *testing.T) {
	rd := parseRelayData(&waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		te2("own", "1", "10", "", [4]byte{10, 0, 0, 1}),
		te2("peer-far", "0", "80", "", [4]byte{10, 0, 0, 2}),
		te2("peer-near", "0", "25", "", [4]byte{10, 0, 0, 3}),
		te2("peer-unmeasured", "0", "", "", [4]byte{10, 0, 0, 4}),
	}})

	if got := getMediaRelayEndpoint(rd, true); got == nil || got.relayName != "peer-near" {
		t.Fatalf("inbound endpoint = %+v, want peer-near", got)
	}
	if got := getMediaRelayEndpoint(rd, false); got == nil || got.relayName != "own" {
		t.Fatalf("outbound endpoint = %+v, want own", got)
	}
}

func TestInboundRelayPrefersFNA(t *testing.T) {
	rd := parseRelayData(&waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		te2("peer-near", "0", "5", "", [4]byte{10, 0, 0, 3}),
		te2("fna", "0", "90", "1", [4]byte{10, 0, 0, 5}),
	}})

	if got := getMediaRelayEndpoint(rd, true); got == nil || got.relayName != "fna" {
		t.Fatalf("inbound endpoint = %+v, want fna", got)
	}
}

func TestInboundRelayWithoutRTTFallsBackToOwnRelay(t *testing.T) {
	rd := parseRelayData(&waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		te2("peer", "0", "", "", [4]byte{10, 0, 0, 2}),
		te2("own", "1", "", "", [4]byte{10, 0, 0, 1}),
	}})

	if got := getMediaRelayEndpoint(rd, true); got == nil || got.relayName != "own" {
		t.Fatalf("inbound endpoint = %+v, want own", got)
	}
}

// The live shape: our own FNA relay, plus the non-FNA relay a library caller dialed.
func callerAnnouncedRelay() *relayData {
	return parseRelayData(&waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		te2("own-fna", "0", "14", "1", [4]byte{10, 0, 0, 1}),
		te2("caller-relay", "1", "22", "", [4]byte{10, 0, 0, 2}),
		te2("other", "1", "8", "", [4]byte{10, 0, 0, 3}),
	}})
}

func TestInboundRelayFollowsTheRelayTheCallerAnnounced(t *testing.T) {
	rd := callerAnnouncedRelay()
	rd.callerRelays = []string{"10.0.0.2:3478"}

	if got := getMediaRelayEndpoint(rd, true); got == nil || got.relayName != "caller-relay" {
		t.Fatalf("inbound endpoint = %+v, want caller-relay", got)
	}
	if got := getMediaRelayEndpoint(rd, false); got == nil || got.relayName != "caller-relay" {
		t.Fatalf("outbound endpoint = %+v, want the first outbound candidate", got)
	}
}

// A phone announces every relay it probes, its FNA one first.
func TestInboundRelayTakesTheFirstAnnouncedRelay(t *testing.T) {
	rd := callerAnnouncedRelay()
	rd.callerRelays = []string{"10.0.0.1:3478", "10.0.0.3:3478", "10.0.0.2:3478"}

	if got := getMediaRelayEndpoint(rd, true); got == nil || got.relayName != "own-fna" {
		t.Fatalf("inbound endpoint = %+v, want own-fna", got)
	}
}

func TestInboundRelayIgnoresAnAnnouncedRelayTheOfferLacks(t *testing.T) {
	rd := callerAnnouncedRelay()
	rd.callerRelays = []string{"10.9.9.9:3478"}

	if got := getMediaRelayEndpoint(rd, true); got == nil || got.relayName != "own-fna" {
		t.Fatalf("inbound endpoint = %+v, want own-fna", got)
	}
}

func engineWithAnsweredInboundCall(rd *relayData) (*engine, *engineCall, chan struct{}) {
	c := &Client{}
	c.eng = newEngine(c)
	announced := make(chan struct{})
	m := &engineCall{direction: CallDirectionIncoming, answered: true, relay: rd, callerRelaysAnnounced: announced}
	c.eng.calls["CID"] = m
	return c.eng, m, announced
}

// A call answered before the caller's <relaylatency> connects on the relay it announces.
func TestAnsweredInboundCallWaitsForTheCallerRelay(t *testing.T) {
	eng, m, announced := engineWithAnsweredInboundCall(callerAnnouncedRelay())
	offered := m.relay.snapshot()
	go eng.noteCallerRelays(
		&events.CallRelayLatency{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()}},
		[]rlProbe{{latency: 22, relayName: "caller-relay", addr: []byte{10, 0, 0, 2, 0x0d, 0x96}}},
	)

	start := time.Now()
	rd := eng.awaitCallerRelays(context.Background(), "CID", m, announced, offered)
	if waited := time.Since(start); waited >= callerRelayWait {
		t.Fatalf("waited %s, want the announcement to end the wait", waited)
	}
	if got := getMediaRelayEndpoint(rd, true); got == nil || got.relayName != "caller-relay" {
		t.Fatalf("inbound endpoint = %+v, want caller-relay", got)
	}
	if m.callerRelaysAnnounced != nil {
		t.Fatal("the wait left its channel on the call")
	}
	// Announcements after the media connected do not move the relay it dialed.
	m.relay.callerRelays = append(m.relay.callerRelays, "10.0.0.1:3478")
	if len(rd.callerRelays) != 1 {
		t.Fatalf("media relay data shares the call's announcements: %v", rd.callerRelays)
	}
}

func TestAwaitCallerRelaysStopsWhenTheCallEnds(t *testing.T) {
	eng, m, announced := engineWithAnsweredInboundCall(callerAnnouncedRelay())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if rd := eng.awaitCallerRelays(ctx, "CID", m, announced, m.relay.snapshot()); rd != nil {
		t.Fatalf("ended call returned relay data %+v", rd)
	}
}

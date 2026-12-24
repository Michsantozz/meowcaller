package meowcaller

import (
	"fmt"
	"testing"

	waBinary "github.com/polymorfa/hypermeow/binary"
)

func te2Node(attrs waBinary.Attrs, ip byte) waBinary.Node {
	return waBinary.Node{Tag: "te2", Attrs: attrs, Content: []byte{57, 144, ip, 57, 0x0d, 0x96}}
}

// TestCrossRegionRelayTakesItsXTokenID is the offer-ack shape of a cross-region
// call: the xpop relay names its token with xtoken_id, not token_id.
func TestCrossRegionRelayTakesItsXTokenID(t *testing.T) {
	rd := parseRelayData(crossRegionRelay())
	xpop := &rd.endpoints[2]
	if !xpop.xpop || xpop.tokenID != 2 {
		t.Fatalf("cross-region relay = %+v, want xpop with token 2 from xtoken_id", xpop)
	}
	if rd.endpoints[0].xpop || rd.endpoints[1].xpop {
		t.Fatalf("a relay with token_id read as xpop: %+v", rd.endpoints)
	}
}

func crossRegionRelay() *waBinary.Node {
	return &waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte{0, 0, 0, 0}},
		{Tag: "token", Attrs: waBinary.Attrs{"id": "1"}, Content: []byte{1, 1, 1, 1}},
		{Tag: "token", Attrs: waBinary.Attrs{"id": "2"}, Content: []byte{2, 2, 2, 2}},
		te2Node(waBinary.Attrs{"relay_id": "0", "relay_name": "maa3c02", "token_id": "1", "auth_token_id": "0", "c2r_rtt": "29"}, 209),
		te2Node(waBinary.Attrs{"relay_id": "1", "relay_name": "bom2c03", "token_id": "0", "auth_token_id": "0", "c2r_rtt": "7"}, 125),
		te2Node(waBinary.Attrs{"relay_id": "2", "relay_name": "bom5c01", "xtoken_id": "2", "xrtt_ms": "52", "auth_token_id": "1", "c2r_rtt": "7"}, 43),
	}}
}

// TestPlacedCallTakesARelayTheCalleeHolds has both sides of one call as the server sent
// them: relays 0 and 2 are the same on both, relay 1 is each side's own xpop. The callee
// must find the relay the caller dials.
func TestPlacedCallTakesARelayTheCalleeHolds(t *testing.T) {
	caller := parseRelayData(&waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		te2Node(waBinary.Attrs{"relay_id": "0", "relay_name": "lga3c03", "token_id": "2", "auth_token_id": "0", "c2r_rtt": "191"}, 181),
		te2Node(waBinary.Attrs{"relay_id": "1", "relay_name": "iad3c02", "xtoken_id": "0", "auth_token_id": "1", "c2r_rtt": "6"}, 75),
		te2Node(waBinary.Attrs{"relay_id": "2", "relay_name": "gru1c03", "token_id": "1", "auth_token_id": "0", "c2r_rtt": "126"}, 31),
	}})
	callee := parseRelayData(&waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		te2Node(waBinary.Attrs{"relay_id": "0", "relay_name": "lga3c03", "token_id": "2", "auth_token_id": "0", "c2r_rtt": "135"}, 181),
		te2Node(waBinary.Attrs{"relay_id": "1", "relay_name": "gru3c01", "xtoken_id": "1", "auth_token_id": "1", "c2r_rtt": "23"}, 89),
		te2Node(waBinary.Attrs{"relay_id": "2", "relay_name": "gru1c03", "token_id": "0", "auth_token_id": "0", "c2r_rtt": "23"}, 31),
	}})
	dialed := getMediaRelayEndpoint(caller, false)
	if dialed == nil || dialed.relayName != "gru1c03" {
		t.Fatalf("caller dials %+v, want gru1c03, the nearest relay both sides hold", dialed)
	}
	callee.callerRelays = []string{fmt.Sprintf("%s:%d", dialed.addresses[0].ipv4, dialed.addresses[0].port)}
	if got := getMediaRelayEndpoint(callee, true); got == nil || got.relayName != dialed.relayName {
		t.Fatalf("callee allocates on %+v, the caller is on %s", got, dialed.relayName)
	}
}

// With nothing else to dial, the xpop relay is still better than no call.
func TestPlacedCallFallsBackToAnXpopRelay(t *testing.T) {
	rd := parseRelayData(&waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		te2Node(waBinary.Attrs{"relay_id": "0", "relay_name": "fna", "token_id": "0", "auth_token_id": "0", "is_fna": "1"}, 1),
		te2Node(waBinary.Attrs{"relay_id": "1", "relay_name": "xpop", "xtoken_id": "1", "auth_token_id": "1"}, 2),
	}})
	if got := getMediaRelayEndpoint(rd, false); got == nil || got.relayName != "xpop" {
		t.Fatalf("picked %+v, want xpop", got)
	}
}

func TestTokenIDTakesPrecedenceOverXTokenID(t *testing.T) {
	n := te2Node(waBinary.Attrs{"token_id": "1", "xtoken_id": "2"}, 1)
	if got := relayTokenID(&n); got != 1 {
		t.Fatalf("token id = %d, want token_id 1", got)
	}
}

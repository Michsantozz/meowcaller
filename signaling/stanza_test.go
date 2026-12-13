package signaling

import (
	"bytes"
	"encoding/json"
	"testing"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types"
)

func peerJID() types.JID {
	return types.JID{User: "214482127208608", Server: types.HiddenUserServer}
}

func creatorJID() types.JID {
	return types.JID{User: "243426515787784", Server: types.HiddenUserServer, Device: 19}
}

func contentNodes(t *testing.T, n waBinary.Node) []waBinary.Node {
	t.Helper()
	nodes, ok := n.Content.([]waBinary.Node)
	if !ok {
		t.Fatalf("node %q content is not []Node: %T", n.Tag, n.Content)
	}
	return nodes
}

func childTags(t *testing.T, call waBinary.Node) []string {
	t.Helper()
	action := contentNodes(t, call)[0]
	var tags []string
	for _, c := range contentNodes(t, action) {
		tags = append(tags, c.Tag)
	}
	return tags
}

func getChild(t *testing.T, n waBinary.Node, tag string) (waBinary.Node, bool) {
	t.Helper()
	for _, c := range contentNodes(t, n) {
		if c.Tag == tag {
			return c, true
		}
	}
	return waBinary.Node{}, false
}

func attrString(n waBinary.Node, key string) (string, bool) {
	v, ok := n.Attrs[key].(string)
	return v, ok
}

func eqTags(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestOfferChildOrderIsLoadBearing pins the mandatory <offer> child order (single device key).
func TestOfferChildOrderIsLoadBearing(t *testing.T) {
	peer, creator := peerJID(), creatorJID()
	dk := OfferDeviceKey{DeviceJid: peer, Ciphertext: []byte{1, 2, 3}, EncType: "pkmsg"}
	call := BuildOffer(&OfferParams{
		CallID: "CID", To: peer, CallCreator: creator,
		DeviceKeys:   []OfferDeviceKey{dk},
		PrivacyToken: []byte{0xaa, 0xbb}, Capability: CapabilityOffer, DeviceIdentity: []byte{0xcc},
	})
	want := []string{"privacy", "audio", "audio", "net", "capability", "enc", "encopt", "device-identity"}
	if got := childTags(t, call); !eqTags(got, want) {
		t.Errorf("child tags = %v, want %v", got, want)
	}
	if call.Tag != "call" {
		t.Errorf("outer tag = %q, want call", call.Tag)
	}
	offer := contentNodes(t, call)[0]
	if offer.Tag != "offer" {
		t.Errorf("action tag = %q, want offer", offer.Tag)
	}
	if id, _ := attrString(offer, "call-id"); id != "CID" {
		t.Errorf("call-id = %q, want CID", id)
	}
}

// TestOfferMultiDeviceUsesDestination checks >1 device key emits <destination>, not <enc>.
func TestOfferMultiDeviceUsesDestination(t *testing.T) {
	peer, creator := peerJID(), creatorJID()
	keys := []OfferDeviceKey{
		{DeviceJid: peer, Ciphertext: []byte{1}, EncType: "pkmsg"},
		{DeviceJid: creator, Ciphertext: []byte{2}, EncType: "msg"},
	}
	call := BuildOffer(&OfferParams{CallID: "CID", To: peer, CallCreator: creator, DeviceKeys: keys})
	tags := childTags(t, call)
	hasDest, hasEnc := false, false
	for _, tg := range tags {
		if tg == "destination" {
			hasDest = true
		}
		if tg == "enc" {
			hasEnc = true
		}
	}
	if !hasDest || hasEnc {
		t.Errorf("tags = %v, want destination present and enc absent", tags)
	}
}

// TestAcceptAndPreacceptShape checks the accept and preaccept child orders.
func TestAcceptAndPreacceptShape(t *testing.T) {
	peer, creator := peerJID(), creatorJID()
	accept := BuildAccept(&AcceptParams{
		CallID: "CID", To: peer, CallCreator: creator,
		AudioRates: []string{"16000"}, RelayTe: make([]byte, 6), Capability: CapabilityOffer,
	})
	if got := childTags(t, accept); !eqTags(got, []string{"audio", "te", "net", "encopt", "capability"}) {
		t.Errorf("accept tags = %v", got)
	}
	pre := BuildPreaccept("CID", peer, creator, "abcd1234", []string{"8000", "16000"}, false)
	if got := childTags(t, pre); !eqTags(got, []string{"audio", "audio", "encopt", "capability"}) {
		t.Errorf("preaccept tags = %v", got)
	}
	if id, _ := attrString(pre, "id"); id != "abcd1234" {
		t.Errorf("preaccept id = %q, want abcd1234", id)
	}
}

// TestTransportNetProtocolRule checks the net protocol=0 rule (omitted for type "9").
func TestTransportNetProtocolRule(t *testing.T) {
	peer, creator := peerJID(), creatorJID()
	round, t1type := "1", "1"
	t1 := BuildTransport(&TransportParams{
		CallID: "CID", To: peer, CallCreator: creator,
		P2PCandRound: &round, TransportMessageType: &t1type, RelayTe: make([]byte, 6),
	})
	action := contentNodes(t, t1)[0]
	if mt, _ := attrString(action, "transport-message-type"); mt != "1" {
		t.Errorf("transport-message-type = %q, want 1", mt)
	}
	net1, ok := getChild(t, action, "net")
	if !ok {
		t.Fatal("net child missing")
	}
	if proto, _ := attrString(net1, "protocol"); proto != "0" {
		t.Errorf("net protocol = %q, want 0", proto)
	}

	t9type := "9"
	t9 := BuildTransport(&TransportParams{CallID: "CID", To: peer, CallCreator: creator, TransportMessageType: &t9type})
	net9, _ := getChild(t, contentNodes(t, t9)[0], "net")
	if _, has := net9.Attrs["protocol"]; has {
		t.Error("type 9 net must not carry a protocol attr")
	}
}

// TestRelayLatencyEncodingAndHeartbeat checks latency encoding + heartbeat addressing.
func TestRelayLatencyEncodingAndHeartbeat(t *testing.T) {
	if got := EncodeLatency(45); got != "33554477" {
		t.Errorf("EncodeLatency(45) = %q, want 33554477", got)
	}
	peer, creator := peerJID(), creatorJID()
	rl := BuildRelayLatency(&RelayLatencyParams{
		CallID: "CID", To: peer, CallCreator: creator,
		LatencyMs: 45, RelayName: "gru1c02", AddressBytes: []byte{1, 2, 3, 4, 5, 6}, Devices: []types.JID{peer},
	})
	action := contentNodes(t, rl)[0]
	te, ok := getChild(t, action, "te")
	if !ok {
		t.Fatal("te child missing")
	}
	if lat, _ := attrString(te, "latency"); lat != "33554477" {
		t.Errorf("te latency = %q", lat)
	}
	if rn, _ := attrString(te, "relay_name"); rn != "gru1c02" {
		t.Errorf("te relay_name = %q", rn)
	}
	if _, ok := getChild(t, action, "destination"); !ok {
		t.Error("destination missing")
	}

	hb := BuildHeartbeat("CALLID", creator, "DEADBEEF")
	if to, _ := attrString(hb, "to"); to != "CALLID@call" {
		t.Errorf("heartbeat to = %q, want CALLID@call", to)
	}
	if id, _ := attrString(hb, "id"); id != "DEADBEEF" {
		t.Errorf("heartbeat id = %q, want DEADBEEF", id)
	}
}

// TestTerminateWithTargets checks the reason attr and target destination.
func TestTerminateWithTargets(t *testing.T) {
	peer, creator := peerJID(), creatorJID()
	reason := "accepted_elsewhere"
	term := BuildTerminate(&TerminateParams{
		CallID: "CID", To: peer, CallCreator: creator, Reason: &reason, TargetDevices: []types.JID{peer},
	})
	action := contentNodes(t, term)[0]
	if r, _ := attrString(action, "reason"); r != "accepted_elsewhere" {
		t.Errorf("reason = %q", r)
	}
	if _, ok := getChild(t, action, "destination"); !ok {
		t.Error("destination missing")
	}
}

// The native Opus blobs are the captured ones with capability index 31 (byte 5, bit 0x80)
// cleared and nothing else, and deriving them leaves the captured blobs as they were.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/stanza/call.rs#L1424-L1456
func TestStandardOpusCapabilityClearsOnlyTheMlowBit(t *testing.T) {
	cases := []struct {
		name       string
		mlow, opus []byte
	}{
		{"offer", CapabilityOffer, CapabilityStandardOpusOffer},
		{"preaccept", CapabilityPreaccept, CapabilityStandardOpusPreaccept},
	}
	for _, tc := range cases {
		if tc.mlow[5] != 0xbb {
			t.Fatalf("%s: deriving the native Opus blob changed the captured one: byte 5 = %#x, want 0xbb", tc.name, tc.mlow[5])
		}
		if len(tc.opus) != len(tc.mlow) {
			t.Fatalf("%s: native Opus blob is %d bytes, want %d", tc.name, len(tc.opus), len(tc.mlow))
		}
		for i := range tc.mlow {
			want := tc.mlow[i]
			if i == 5 {
				want &^= 0x80
			}
			if tc.opus[i] != want {
				t.Errorf("%s: native Opus blob byte %d = %#x, want %#x", tc.name, i, tc.opus[i], want)
			}
		}
	}
}

// The callee's preaccept carries the blob for its codec and media.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/signaling_plan.rs#L126-L134
func TestPreacceptCapabilityPerCodec(t *testing.T) {
	cases := []struct {
		video, standardOpus bool
		want                []byte
	}{
		{true, true, CapabilityStandardOpusOffer},
		{false, true, CapabilityStandardOpusPreaccept},
		{true, false, CapabilityOffer},
		{false, false, CapabilityPreaccept},
	}
	for _, tc := range cases {
		if got := PreacceptCapability(tc.video, tc.standardOpus); !bytes.Equal(got, tc.want) {
			t.Errorf("PreacceptCapability(video %v, opus %v) = %x, want %x", tc.video, tc.standardOpus, got, tc.want)
		}
	}
	pre := BuildPreacceptWithCapability("CID", peerJID(), creatorJID(), "abcd1234", []string{"16000"}, CapabilityStandardOpusPreaccept, false)
	capability, ok := getChild(t, contentNodes(t, pre)[0], "capability")
	if !ok {
		t.Fatal("native Opus preaccept has no capability")
	}
	if got, _ := capability.Content.([]byte); !bytes.Equal(got, CapabilityStandardOpusPreaccept) {
		t.Errorf("native Opus preaccept capability = %x, want %x", got, CapabilityStandardOpusPreaccept)
	}
}

// A native Opus audio accept carries the cleared capability and its own voip_settings, which
// say MLow is off in a form the official parser and this one both read; a video accept carries
// no capability.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/stanza/call.rs#L2850-L2890
func TestNativeOpusAcceptCarriesDirectionalSettings(t *testing.T) {
	if got := StandardOpusAcceptCapability(true); got != nil {
		t.Fatalf("a native Opus video accept carries capability %x", got)
	}
	accept := BuildAccept(&AcceptParams{
		CallID: "CID", To: peerJID(), CallCreator: creatorJID(), AudioRates: []string{"16000"},
		Metadata:     waBinary.Attrs{"peer_abtest_bucket_id_list": "125208,94276"},
		Capability:   StandardOpusAcceptCapability(false),
		VoipSettings: StandardOpusVoipSettings,
	})
	if got := childTags(t, accept); !eqTags(got, []string{"audio", "net", "encopt", "metadata", "capability", "voip_settings"}) {
		t.Fatalf("native Opus accept tags = %v", got)
	}
	action := contentNodes(t, accept)[0]
	capability, _ := getChild(t, action, "capability")
	if got, _ := capability.Content.([]byte); !bytes.Equal(got, CapabilityStandardOpusOffer) {
		t.Errorf("accept capability = %x, want %x", got, CapabilityStandardOpusOffer)
	}
	settings, _ := getChild(t, action, "voip_settings")
	if uncompressed, _ := attrString(settings, "uncompressed"); uncompressed != "1" {
		t.Errorf("voip_settings uncompressed = %q, want 1", uncompressed)
	}
	raw, _ := settings.Content.([]byte)
	if !bytes.Equal(raw, StandardOpusVoipSettings) {
		t.Fatalf("voip_settings content = %s, want %s", raw, StandardOpusVoipSettings)
	}
	var doc struct {
		Encode struct {
			UseMlowCodecV1 string `json:"use_mlow_codec_v1"`
		} `json:"encode"`
		Options struct {
			Enable48kHzRtpClock string `json:"enable_48khz_rtp_clock"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("voip_settings is not JSON: %v", err)
	}
	if doc.Encode.UseMlowCodecV1 != "false" || doc.Options.Enable48kHzRtpClock != "false" {
		t.Errorf("voip_settings = %+v, want both fields \"false\"", doc)
	}
	parsed, err := ParseVoipSettings(raw)
	if err != nil || parsed.UseMlowCodecV1 {
		t.Errorf("ParseVoipSettings(accept settings) = (%+v, %v), want MLow off", parsed, err)
	}
}

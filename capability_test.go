package meowcaller

import (
	"testing"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"github.com/purpshell/meowcaller/signaling"
)

// withoutMlow clears capability index 31 in a copy of blob: byte 31/8 of the mask, which
// starts after the two header bytes, is blob[5], and the bit within it is 0x80.
func withoutMlow(blob []byte) []byte {
	out := append([]byte(nil), blob...)
	out[5] &^= 0x80
	return out
}

// capabilityChild builds a <capability> node; an empty ver leaves the attribute out.
func capabilityChild(ver string, blob []byte) waBinary.Node {
	node := waBinary.Node{Tag: "capability", Attrs: waBinary.Attrs{}}
	if ver != "" {
		node.Attrs["ver"] = ver
	}
	if blob != nil {
		node.Content = blob
	}
	return node
}

func calleeDevice(device uint16) types.JID {
	jid := peerJID()
	jid.Device = device
	return jid
}

func TestCapabilityBitReadsTheBlobsThisClientSends(t *testing.T) {
	if (capabilityIndexMlowV1/8)+capabilityHeaderLen != 5 || 1<<(capabilityIndexMlowV1%8) != 0x80 {
		t.Fatal("index 31 does not map to blob[5] bit 0x80")
	}
	for name, blob := range map[string][]byte{
		"offer":       signaling.CapabilityOffer,
		"preaccept":   signaling.CapabilityPreaccept,
		"video offer": signaling.CapabilityVideoOffer,
	} {
		if got := capabilityBit(1, true, blob, capabilityIndexMlowV1); got != CapabilityBitSet {
			t.Errorf("%s blob = %v, want set", name, got)
		}
		if got := capabilityBit(1, true, withoutMlow(blob), capabilityIndexMlowV1); got != CapabilityBitClear {
			t.Errorf("%s blob without MLow = %v, want clear", name, got)
		}
	}
}

// An absent blob and an unreadable one go in opposite directions: only absence is Unknown,
// and absence is decided by the caller, which is the one that sees whether the node existed.
func TestCapabilityBitUnreadableBlobReadsClear(t *testing.T) {
	cases := []struct {
		name      string
		version   uint32
		versionOK bool
		blob      []byte
	}{
		{"empty blob", 1, true, nil},
		{"unparseable ver", 0, false, signaling.CapabilityOffer},
		{"ver below the index's own", 0, true, signaling.CapabilityOffer},
		{"header with no mask", 1, true, []byte{0x01, 0x05}},
		{"declared length past the content", 1, true, []byte{0x01, 0x40, 0xff}},
		{"no length byte", 1, true, []byte{0x01}},
		{"truncated offer that keeps blob[5]", 1, true, signaling.CapabilityOffer[:len(signaling.CapabilityOffer)-1]},
		{"embedded version 0", 1, true, []byte{0x00, 0x04, 0x00, 0x00, 0x00, 0x80}},
		{"embedded version 2", 1, true, []byte{0x02, 0x04, 0x00, 0x00, 0x00, 0x80}},
	}
	for _, c := range cases {
		if got := capabilityBit(c.version, c.versionOK, c.blob, capabilityIndexMlowV1); got != CapabilityBitClear {
			t.Errorf("%s = %v, want clear", c.name, got)
		}
	}
	if got := capabilityBit(1, true, []byte{0x01, 0x04, 0x00, 0x00, 0x00, 0x80}, capabilityIndexMlowV1); got != CapabilityBitSet {
		t.Errorf("well-formed mask with index 31 = %v, want set", got)
	}
	if got := capabilityBit(7, true, signaling.CapabilityOffer, capabilityIndexMlowV1); got != CapabilityBitSet {
		t.Errorf("ver 7 attribute = %v, want set (only a ver below 1 refuses)", got)
	}
}

// The official reader masks the byte index with 31; pinned so it is not "fixed" into a
// bounds check that reads a blob differently from the peer that wrote it.
func TestCapabilityBitIndexPastTheMaskAliases(t *testing.T) {
	blob := []byte{0x01, 0x05, 0x01, 0x00, 0x00, 0x00, 0x00}
	if got := capabilityBit(1, true, blob, 0); got != CapabilityBitSet {
		t.Errorf("index 0 = %v, want set", got)
	}
	if got := capabilityBit(1, true, blob, 256); got != CapabilityBitSet {
		t.Errorf("index 256 = %v, want set (aliases index 0)", got)
	}
}

func TestAnnouncedCapabilityBit(t *testing.T) {
	action := func(children ...waBinary.Node) *waBinary.Node {
		return &waBinary.Node{Tag: "accept", Content: children}
	}
	cases := []struct {
		name string
		node *waBinary.Node
		want CapabilityBit
	}{
		{"nil node", nil, CapabilityBitUnknown},
		{"no capability child", action(waBinary.Node{Tag: "audio"}), CapabilityBitUnknown},
		{"capability nested deeper", action(waBinary.Node{Tag: "destination", Content: []waBinary.Node{
			capabilityChild("1", withoutMlow(signaling.CapabilityOffer)),
		}}), CapabilityBitUnknown},
		{"offer blob", action(capabilityChild("1", signaling.CapabilityOffer)), CapabilityBitSet},
		{"blob without MLow", action(capabilityChild("1", withoutMlow(signaling.CapabilityOffer))), CapabilityBitClear},
		{"missing ver", action(capabilityChild("", signaling.CapabilityOffer)), CapabilityBitClear},
		{"invalid ver", action(capabilityChild("invalid", signaling.CapabilityOffer)), CapabilityBitClear},
		{"ver past uint32", action(capabilityChild("4294967296", signaling.CapabilityOffer)), CapabilityBitClear},
		{"present but empty", action(capabilityChild("1", nil)), CapabilityBitClear},
	}
	for _, c := range cases {
		if got := announcedCapabilityBit(c.node, capabilityIndexMlowV1); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNegotiatedAudioCodec(t *testing.T) {
	cases := []struct {
		local AudioCodec
		peer  CapabilityBit
		want  AudioCodec
	}{
		{AudioCodecMlow, CapabilityBitSet, AudioCodecMlow},
		{AudioCodecMlow, CapabilityBitUnknown, AudioCodecMlow},
		{AudioCodecMlow, CapabilityBitClear, AudioCodecOpus},
		{AudioCodecOpus, CapabilityBitSet, AudioCodecOpus},
		{AudioCodecOpus, CapabilityBitUnknown, AudioCodecOpus},
	}
	for _, c := range cases {
		if got := negotiatedAudioCodec(c.local, c.peer); got != c.want {
			t.Errorf("negotiatedAudioCodec(%v, %v) = %v, want %v", c.local, c.peer, got, c.want)
		}
	}
}

func TestPeerCapabilityStatementsArePerDevice(t *testing.T) {
	m := &engineCall{}
	a, b := calleeDevice(1), calleeDevice(2)

	m.notePeerCapability(a, CapabilityBitUnknown)
	if len(m.peerCapabilities) != 0 {
		t.Fatal("an absent capability was recorded as a statement")
	}
	m.notePeerCapability(a, CapabilityBitSet)
	m.notePeerCapability(a, CapabilityBitClear)
	m.notePeerCapability(a, CapabilityBitUnknown)
	if got := m.resolvePeerCapability(a, CapabilityBitUnknown); got != CapabilityBitClear {
		t.Fatalf("device a = %v, want its latest statement clear", got)
	}
	if got := m.resolvePeerCapability(a, CapabilityBitSet); got != CapabilityBitSet {
		t.Fatalf("device a with a stated bit = %v, want the stanza's own set", got)
	}
	if got := m.resolvePeerCapability(b, CapabilityBitUnknown); got != CapabilityBitUnknown {
		t.Fatalf("device b = %v, want unknown: another device's statement is not borrowed", got)
	}

	for device := uint16(10); device < 30; device++ {
		m.notePeerCapability(calleeDevice(device), CapabilityBitSet)
	}
	if len(m.peerCapabilities) != peerCapabilityDeviceCap {
		t.Fatalf("kept %d device statements, want the cap %d", len(m.peerCapabilities), peerCapabilityDeviceCap)
	}
}

func TestPeerWithoutMlowIsWarnedOncePerCall(t *testing.T) {
	m := &engineCall{}
	if m.setPeerMlow(CapabilityBitSet) {
		t.Fatal("a peer that announced MLow was warned about")
	}
	if !m.setPeerMlow(CapabilityBitClear) {
		t.Fatal("the first clear statement was not warned about")
	}
	if m.setPeerMlow(CapabilityBitClear) {
		t.Fatal("the same call was warned about twice")
	}
	if m.peerMlow != CapabilityBitClear {
		t.Fatalf("peerMlow = %v, want clear", m.peerMlow)
	}
}

// A video <accept> omits the <capability>; the answering device's <preaccept> statement
// stands in for it, and a sibling's opposite statement does not.
func TestOutgoingAcceptWithoutCapabilityReadsTheAnsweringDevicesPreaccept(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	answering, sibling := calleeDevice(3), calleeDevice(4)

	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering},
		Data:          &waBinary.Node{Tag: "preaccept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityPreaccept))}},
	})
	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: sibling},
		Data:          &waBinary.Node{Tag: "preaccept", Content: []waBinary.Node{capabilityChild("1", signaling.CapabilityPreaccept)}},
	})
	if got := call.PeerMlowCapability(); got != CapabilityBitUnknown {
		t.Fatalf("before the accept = %v, want unknown: only the answering device decides", got)
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if got := call.PeerMlowCapability(); got != CapabilityBitClear {
		t.Fatalf("after the accept = %v, want the answering device's clear", got)
	}
	if got := call.NegotiatedAudioCodec(); got != AudioCodecOpus {
		t.Fatalf("negotiated codec = %v, want opus", got)
	}
}

func TestOutgoingAcceptCapabilityWinsOverPreaccept(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	answering := calleeDevice(3)

	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering},
		Data:          &waBinary.Node{Tag: "preaccept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityPreaccept))}},
	})
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering},
		Data:          &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("1", signaling.CapabilityOffer)}},
	})

	if got := call.PeerMlowCapability(); got != CapabilityBitSet {
		t.Fatalf("peer MLow = %v, want the accept's own set", got)
	}
	if got := call.NegotiatedAudioCodec(); got != AudioCodecMlow {
		t.Fatalf("negotiated codec = %v, want mlow", got)
	}
}

func TestOutgoingLateSiblingAcceptDecidesNothing(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: calleeDevice(3)},
		Data:          &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("1", signaling.CapabilityOffer)}},
	})
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: calleeDevice(4)},
		Data:          &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityOffer))}},
	})

	if got := call.PeerMlowCapability(); got != CapabilityBitSet {
		t.Fatalf("peer MLow = %v, want the first answering device's set", got)
	}
}

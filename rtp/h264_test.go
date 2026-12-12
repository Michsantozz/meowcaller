package rtp

// Ported from WaCalls (jotadev66, MIT) feat/video-calls:
// https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet_test.go

import (
	"bytes"
	"testing"
)

func depacketizeAll(d *H264Depacketizer, pkts [][]byte) [][]byte {
	var out [][]byte
	for _, p := range pkts {
		out = append(out, d.Depacketize(p)...)
	}
	return out
}

func TestH264SingleNALURoundtrip(t *testing.T) {
	nalu := []byte{0x41, 0x9a, 0x00, 0x11, 0x22}
	pkts := PackageH264NALU(nalu)
	if len(pkts) != 1 {
		t.Fatalf("small NALU should be one packet, got %d", len(pkts))
	}
	var d H264Depacketizer
	got := depacketizeAll(&d, pkts)
	if len(got) != 1 || !bytes.Equal(got[0], nalu) {
		t.Fatalf("roundtrip mismatch: got %x", got)
	}
}

func TestH264FUARoundtrip(t *testing.T) {
	nalu := make([]byte, 5000)
	nalu[0] = 0x65
	for i := 1; i < len(nalu); i++ {
		nalu[i] = byte(i)
	}
	pkts := PackageH264NALU(nalu)
	if len(pkts) < 2 {
		t.Fatalf("large NALU should fragment, got %d packets", len(pkts))
	}
	for _, p := range pkts {
		if p[0]&0x1F != h264FuaType {
			t.Fatalf("fragment is not FU-A: %x", p[0])
		}
	}
	var d H264Depacketizer
	got := depacketizeAll(&d, pkts)
	if len(got) != 1 || !bytes.Equal(got[0], nalu) {
		t.Fatalf("FU-A reassembly mismatch: got %d NALUs", len(got))
	}
}

func TestH264AccessUnitAssemblerWaitsForIDRAfterPacketGap(t *testing.T) {
	idr := make([]byte, 2400)
	idr[0] = 0x65
	for i := 1; i < len(idr); i++ {
		idr[i] = byte(i)
	}
	idrPackets := PackageH264NALU(idr)
	if len(idrPackets) != 4 {
		t.Fatalf("IDR packet count = %d, want 4", len(idrPackets))
	}

	var assembler H264AccessUnitAssembler
	if got, complete, recovery := assembler.Push(100, false, idrPackets[0]); complete || recovery || got != nil {
		t.Fatalf("first fragment = complete:%t recovery:%t bytes:%d", complete, recovery, len(got))
	}
	if got, complete, recovery := assembler.Push(102, false, idrPackets[2]); complete || !recovery || got != nil {
		t.Fatalf("gapped fragment = complete:%t recovery:%t bytes:%d", complete, recovery, len(got))
	}
	if got, complete, recovery := assembler.Push(103, true, idrPackets[3]); complete || recovery || got != nil {
		t.Fatalf("damaged IDR = complete:%t recovery:%t bytes:%d", complete, recovery, len(got))
	}
	if got, complete, recovery := assembler.Push(103, true, []byte{0x41, 0x01}); complete || recovery || got != nil {
		t.Fatalf("reordered packet while recovering = complete:%t recovery:%t bytes:%d", complete, recovery, len(got))
	}

	delta := []byte{0x41, 0x9a, 0x01}
	if got, complete, recovery := assembler.Push(104, true, delta); complete || recovery || got != nil {
		t.Fatalf("delta after loss = complete:%t recovery:%t bytes:%d", complete, recovery, len(got))
	}

	recovery := []byte{0x65, 0x88, 0x84}
	got, complete, request := assembler.Push(105, true, recovery)
	want := append([]byte{0, 0, 0, 1}, recovery...)
	if !complete || request || !bytes.Equal(got, want) {
		t.Fatalf("recovery access unit = (%t, %t, %x), want (true, false, %x)", complete, request, got, want)
	}
}

func TestH264AccessUnitAssemblerBoundsMarkerFreeStreamAndRequestsRecoveryOnce(t *testing.T) {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L138-L210
	var assembler H264AccessUnitAssembler
	payload := make([]byte, 64<<10)
	payload[0] = 0x41
	recoveryRequests := 0
	var sequence uint16
	for total := 0; total < maxAccessUnitBytes*2; total += len(payload) {
		_, complete, recovery := assembler.Push(sequence, false, payload)
		sequence++
		if complete {
			t.Fatal("marker-free stream emitted an access unit")
		}
		if recovery {
			recoveryRequests++
		}
		if len(assembler.accessUnit) > maxAccessUnitBytes {
			t.Fatalf("access unit grew to %d bytes", len(assembler.accessUnit))
		}
	}
	if recoveryRequests != 1 {
		t.Fatalf("recovery requests = %d, want 1", recoveryRequests)
	}

	if got, complete, recovery := assembler.Push(sequence, true, []byte{0x41, 1}); complete || recovery || got != nil {
		t.Fatalf("delta while recovering = complete:%t recovery:%t bytes:%d", complete, recovery, len(got))
	}
	sequence++
	idr := []byte{0x65, 1, 2}
	got, complete, recovery := assembler.Push(sequence, true, idr)
	if !complete || recovery || !bytes.Equal(got, append([]byte{0, 0, 0, 1}, idr...)) {
		t.Fatalf("IDR recovery = complete:%t recovery:%t bytes:%x", complete, recovery, got)
	}
}

func TestH264AccessUnitAssemblerBoundsFragmentedNALU(t *testing.T) {
	// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/transport/h264_packet.go#L138-L210
	var assembler H264AccessUnitAssembler
	start := append([]byte{0x7c, 0x85}, make([]byte, 64<<10)...)
	if _, complete, recovery := assembler.Push(1, false, start); complete || recovery {
		t.Fatalf("FU start = complete:%t recovery:%t", complete, recovery)
	}
	continuation := append([]byte{0x7c, 0x05}, make([]byte, 64<<10)...)
	recoveryRequests := 0
	for sequence := uint16(2); sequence < 80; sequence++ {
		_, complete, recovery := assembler.Push(sequence, false, continuation)
		if complete {
			t.Fatal("unterminated FU emitted an access unit")
		}
		if recovery {
			recoveryRequests++
		}
		if len(assembler.depacketizer.fuBuf) > maxFuReassemblyBytes {
			t.Fatalf("FU buffer grew to %d bytes", len(assembler.depacketizer.fuBuf))
		}
	}
	if recoveryRequests != 1 {
		t.Fatalf("fragment recovery requests = %d, want 1", recoveryRequests)
	}
}

// Access unit timestamps, ported from whatsapp-rust's depacketizer tests. Pictures here end on
// their marker, so what is checked is the timestamp each access unit comes out with.
// https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/h264.rs#L2006-L2239

func h264TestNAL(kind byte, length int) []byte {
	nal := make([]byte, length)
	nal[0] = 0x40 | kind
	for i := 1; i < length; i++ {
		nal[i] = byte(i) | 1
	}
	return nal
}

func annexBOf(nals ...[]byte) []byte {
	var out []byte
	for _, nal := range nals {
		out = append(append(out, 0, 0, 0, 1), nal...)
	}
	return out
}

// pushTimed pushes one packet and checks what comes out: nothing when want is nil, else want on
// wantTimestamp. No packet here may ask for a keyframe.
func pushTimed(t *testing.T, a *H264AccessUnitAssembler, sequence uint16, timestamp uint32, offset int16, hasOffset, marker bool, payload, want []byte, wantTimestamp uint32) {
	t.Helper()
	au, got, complete, recovery := a.PushWithTimeOffset(sequence, timestamp, offset, hasOffset, marker, payload)
	if recovery {
		t.Fatalf("packet %d asked for a keyframe", sequence)
	}
	if want == nil {
		if complete {
			t.Fatalf("packet %d completed an access unit", sequence)
		}
		return
	}
	if !complete || got != wantTimestamp || !bytes.Equal(au, want) {
		t.Fatalf("packet %d gave (%v, %d, %d bytes), want (true, %d, %d bytes)", sequence, complete, got, len(au), wantTimestamp, len(want))
	}
}

// The pattern an iPhone sender produced: a new picture on the previous picture's RTP timestamp,
// its media time offset one frame interval later, its sequence numbers following.
func TestH264PictureOnASharedTimestampComesOutAFrameIntervalLater(t *testing.T) {
	var a H264AccessUnitAssembler
	a1, a2 := h264TestNAL(1, 30), h264TestNAL(1, 20)
	pushTimed(t, &a, 10, 9000, 12, true, false, a1, nil, 0)
	pushTimed(t, &a, 11, 9000, 12, true, true, a2, annexBOf(a1, a2), 9000)
	b1, b2 := h264TestNAL(1, 25), h264TestNAL(1, 15)
	pushTimed(t, &a, 12, 9000, 79, true, false, b1, nil, 0)
	pushTimed(t, &a, 13, 9000, 79, true, true, b2, annexBOf(b1, b2), 9000+67*h264TicksPerMs)
	c := h264TestNAL(1, 20)
	pushTimed(t, &a, 14, 21000, 12, true, true, c, annexBOf(c), 21000)
}

// A third picture on the same RTP timestamp: each is placed by its offset from the first picture
// on that timestamp, not from the one before it.
func TestH264PicturesOnOneTimestampArePlacedFromTheFirst(t *testing.T) {
	var a H264AccessUnitAssembler
	for i, picture := range []struct {
		offset int16
		want   uint32
	}{{12, 9000}, {79, 9000 + 67*h264TicksPerMs}, {145, 9000 + 133*h264TicksPerMs}} {
		n := h264TestNAL(1, 20)
		pushTimed(t, &a, uint16(i), 9000, picture.offset, true, true, n, annexBOf(n), picture.want)
	}
}

// A picture after the marker on the same RTP timestamp gets a timestamp of its own, at least one
// tick past the one before it, whatever its offset says or without one.
func TestH264PictureAfterTheMarkerOnItsTimestampIsKeptInOrder(t *testing.T) {
	for _, c := range []struct {
		first, second int16
		hasOffsets    bool
		advance       uint32
	}{
		{12, 15, true, 3 * h264TicksPerMs},
		{12, 12, true, 1},
		{12, 5, true, 1},
		{0, 0, false, 1},
	} {
		var a H264AccessUnitAssembler
		x := h264TestNAL(1, 10)
		pushTimed(t, &a, 10, 9000, c.first, c.hasOffsets, true, x, annexBOf(x), 9000)
		b0, b1 := h264TestNAL(1, 11), h264TestNAL(1, 12)
		pushTimed(t, &a, 11, 9000, c.second, c.hasOffsets, false, b0, nil, 0)
		pushTimed(t, &a, 12, 9000, c.second, c.hasOffsets, true, b1, annexBOf(b0, b1), 9000+c.advance)
		// And the picture after it on the same timestamp is placed after it in turn.
		y := h264TestNAL(1, 13)
		pushTimed(t, &a, 13, 9000, c.second, c.hasOffsets, true, y, annexBOf(y), 9000+c.advance+1)
	}
}

func TestH264SharedTimestampPicturesWrapTimestampSequenceAndOffsetSign(t *testing.T) {
	var a H264AccessUnitAssembler
	start := ^uint32(0) - 100
	x := h264TestNAL(1, 20)
	pushTimed(t, &a, 0xffff, start, -30, true, true, x, annexBOf(x), start)
	y := h264TestNAL(1, 25)
	pushTimed(t, &a, 0, start, 37, true, true, y, annexBOf(y), start+67*h264TicksPerMs)
	z := h264TestNAL(1, 30)
	next := start + 12000
	pushTimed(t, &a, 1, next, -30, true, true, z, annexBOf(z), next)
}

// A picture's packets carry its first packet's offset, or one a millisecond later: the access unit
// comes out on its first packet's timestamp.
func TestH264MillisecondStepInsideAPictureDoesNotMoveIt(t *testing.T) {
	idr := h264TestNAL(5, 3000)
	payloads := PackageH264NALU(idr)
	if len(payloads) < 4 {
		t.Fatalf("%d fragments, want at least 4", len(payloads))
	}
	var a H264AccessUnitAssembler
	last := len(payloads) - 1
	for i, payload := range payloads {
		offset := []int16{12, 12, 13, 12}[min(i, 3)]
		var want []byte
		if i == last {
			want = annexBOf(idr)
		}
		pushTimed(t, &a, uint16(i), 9000, offset, true, i == last, payload, want, 9000)
	}
}

func TestH264STAPARoundtrip(t *testing.T) {
	sps := []byte{0x67, 0x42, 0x00, 0x1f}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	stap := PackageH264STAPA([][]byte{sps, pps})
	if stap == nil || stap[0]&0x1F != h264StapAType {
		t.Fatalf("expected STAP-A aggregate")
	}
	var d H264Depacketizer
	got := d.Depacketize(stap)
	if len(got) != 2 || !bytes.Equal(got[0], sps) || !bytes.Equal(got[1], pps) {
		t.Fatalf("STAP-A split mismatch: got %d NALUs", len(got))
	}
}

func TestSplitAnnexB(t *testing.T) {
	n1 := []byte{0x67, 0x01, 0x02}
	n2 := []byte{0x68, 0x03}
	n3 := []byte{0x65, 0x04, 0x05, 0x06}
	var stream []byte
	stream = append(stream, 0, 0, 0, 1)
	stream = append(stream, n1...)
	stream = append(stream, 0, 0, 1)
	stream = append(stream, n2...)
	stream = append(stream, 0, 0, 0, 1)
	stream = append(stream, n3...)

	nalus := SplitAnnexB(stream)
	if len(nalus) != 3 || !bytes.Equal(nalus[0], n1) || !bytes.Equal(nalus[1], n2) || !bytes.Equal(nalus[2], n3) {
		t.Fatalf("AnnexB split mismatch: got %d NALUs %x", len(nalus), nalus)
	}
}

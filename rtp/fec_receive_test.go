package rtp

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
)

// Ported from whatsapp-rust's fec_receive.rs tests and the held-receiver tests in session.rs:
// https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec_receive.rs#L385-L601
// https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/session.rs#L2131-L2233

const fecTestSSRC uint32 = 0x12345678

// fecTestPacket is a plaintext H.264 RTP packet of the test stream with a bare 12-byte header.
func fecTestPacket(sequence uint16, body []byte) []byte {
	packet := []byte{0x80, RtpPayloadTypeH264}
	packet = binary.BigEndian.AppendUint16(packet, sequence)
	packet = binary.BigEndian.AppendUint32(packet, 9000)
	packet = binary.BigEndian.AppendUint32(packet, fecTestSSRC)
	return append(packet, body...)
}

func releasedSequences(released []ReleasedPacket) []uint16 {
	out := []uint16{}
	for _, r := range released {
		out = append(out, binary.BigEndian.Uint16(r.Packet[2:4]))
	}
	return out
}

func fecRepairOf(t *testing.T, packets [][]byte) []byte {
	t.Helper()
	repair := EncodeFECPayload(packets)
	if repair == nil {
		t.Fatal("no repair payload for the group")
	}
	return repair
}

func wantSequences(t *testing.T, what string, released []ReleasedPacket, want ...uint16) {
	t.Helper()
	if want == nil {
		want = []uint16{}
	}
	if got := releasedSequences(released); !slices.Equal(got, want) {
		t.Fatalf("%s released %v, want %v", what, got, want)
	}
}

func TestInboundFECPassesInOrderPacketsStraightThrough(t *testing.T) {
	var fec InboundFEC
	for sequence := uint16(10); sequence < 15; sequence++ {
		wantSequences(t, "in-order packet", fec.Arrive(0, sequence, fecTestPacket(sequence, []byte{1, 2, 3})), sequence)
	}
	if stats := fec.TakeStats(); stats != (InboundFECStats{}) {
		t.Fatalf("in-order packets left counters %+v", stats)
	}
}

func TestInboundFECHoldsAGapUntilTheRepairRebuildsIt(t *testing.T) {
	var packets [][]byte
	for s := uint16(100); s < 104; s++ {
		packets = append(packets, fecTestPacket(s, []byte{byte(s), 7, 7, byte(s)}))
	}
	repair := fecRepairOf(t, packets)
	var fec InboundFEC
	wantSequences(t, "first packet", fec.Arrive(0, 100, packets[0]), 100)
	// 101 is lost: 102 and 103 wait for it.
	wantSequences(t, "packet after the gap", fec.Arrive(5, 102, packets[2]))
	wantSequences(t, "second packet after the gap", fec.Arrive(10, 103, packets[3]))
	ready := fec.Repair(20, fecTestSSRC, repair)
	wantSequences(t, "repair", ready, 101, 102, 103)
	if !bytes.Equal(ready[0].Packet, packets[1]) {
		t.Fatalf("rebuilt packet = %x, want %x", ready[0].Packet, packets[1])
	}
	if !ready[0].Rebuilt || ready[1].Rebuilt {
		t.Fatalf("rebuilt flags = %v, %v", ready[0].Rebuilt, ready[1].Rebuilt)
	}
	stats := fec.TakeStats()
	if stats.PacketsRecovered != 1 || stats.PacketsHeld != 2 || stats.GapsSkipped != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestInboundFECSkipsAnUnfilledGapAfterTheHold(t *testing.T) {
	var fec InboundFEC
	fec.Arrive(0, 1, fecTestPacket(1, []byte{1}))
	wantSequences(t, "packet after the gap", fec.Arrive(10, 3, fecTestPacket(3, []byte{3})))
	wantSequences(t, "second packet after the gap", fec.Arrive(50, 4, fecTestPacket(4, []byte{4})))
	wantSequences(t, "packet past the hold", fec.Arrive(10+FECHoldMs, 5, fecTestPacket(5, []byte{5})), 3, 4, 5)
	stats := fec.TakeStats()
	if stats.GapsSkipped != 1 || stats.PacketsSkipped != 1 {
		t.Fatalf("gaps skipped %d, packets skipped %d, want 1, 1", stats.GapsSkipped, stats.PacketsSkipped)
	}
}

func TestInboundFECChecksTheParityOfACompleteGroup(t *testing.T) {
	var packets [][]byte
	for s := uint16(7); s < 10; s++ {
		packets = append(packets, fecTestPacket(s, bytes.Repeat([]byte{byte(s)}, 5)))
	}
	repair := fecRepairOf(t, packets)
	var fec InboundFEC
	for i, p := range packets {
		fec.Arrive(0, uint16(7+i), p)
	}
	wantSequences(t, "repair of a complete group", fec.Repair(1, fecTestSSRC, repair))
	if stats := fec.TakeStats(); stats.ParityMatched != 1 || stats.ParityMismatched != 0 {
		t.Fatalf("parity matched %d, mismatched %d", stats.ParityMatched, stats.ParityMismatched)
	}
}

func TestInboundFECLetsALatePacketFillTheGapWithoutARepair(t *testing.T) {
	var fec InboundFEC
	fec.Arrive(0, 65534, fecTestPacket(65534, []byte{1}))
	wantSequences(t, "packet after the gap", fec.Arrive(1, 0, fecTestPacket(0, []byte{3})))
	wantSequences(t, "late packet", fec.Arrive(2, 65535, fecTestPacket(65535, []byte{2})), 65535, 0)
	if stats := fec.TakeStats(); stats.PacketsFilledLate != 1 || stats.GapsSkipped != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

// A repair can rebuild a packet that was only delayed. Its original must not reach reassembly
// afterwards: an old fragment would cut off the NAL being rebuilt.
func TestInboundFECDropsAnOriginalArrivingAfterItsRebuild(t *testing.T) {
	var packets [][]byte
	for s := uint16(100); s < 103; s++ {
		packets = append(packets, fecTestPacket(s, bytes.Repeat([]byte{byte(s)}, 4)))
	}
	var fec InboundFEC
	fec.Arrive(0, 100, packets[0])
	fec.Arrive(1, 102, packets[2])
	wantSequences(t, "repair", fec.Repair(2, fecTestSSRC, fecRepairOf(t, packets)), 101, 102)
	wantSequences(t, "rebuilt original", fec.Arrive(3, 101, packets[1]))
	wantSequences(t, "repeated packet", fec.Arrive(4, 100, packets[0]))
	if stats := fec.TakeStats(); stats.PacketsLate != 2 {
		t.Fatalf("late packets %d, want 2", stats.PacketsLate)
	}
}

func TestInboundFECCountsWhatARestartedStreamSkipped(t *testing.T) {
	var fec InboundFEC
	fec.Arrive(0, 1, fecTestPacket(1, []byte{1}))
	wantSequences(t, "packet after the gap", fec.Arrive(1, 3, fecTestPacket(3, []byte{3})))
	jump := uint16(3 + fecRestartJump)
	wantSequences(t, "restarted stream", fec.Arrive(2, jump, fecTestPacket(jump, []byte{9})), 3, jump)
	stats := fec.TakeStats()
	if stats.GapsSkipped != 1 || stats.PacketsSkipped != uint32(jump)-2-1 {
		t.Fatalf("gaps skipped %d, packets skipped %d", stats.GapsSkipped, stats.PacketsSkipped)
	}
}

// Nothing more may arrive after a gap -- the peer's camera paused -- and the held picture must
// still come out when its hold runs out.
func TestInboundFECReleasesAHeldPacketByTheTimer(t *testing.T) {
	var fec InboundFEC
	fec.Arrive(0, 1, fecTestPacket(1, []byte{1}))
	wantSequences(t, "packet after the gap", fec.Arrive(10, 3, fecTestPacket(3, []byte{3})))
	if deadline, ok := fec.Deadline(); !ok || deadline != 10+FECHoldMs {
		t.Fatalf("deadline = (%d, %v), want (%d, true)", deadline, ok, 10+FECHoldMs)
	}
	wantSequences(t, "poll before the deadline", fec.Poll(9+FECHoldMs))
	wantSequences(t, "poll at the deadline", fec.Poll(10+FECHoldMs), 3)
	if _, ok := fec.Deadline(); ok {
		t.Fatal("a deadline remains with nothing held")
	}
	if stats := fec.TakeStats(); stats.GapsSkipped != 1 {
		t.Fatalf("gaps skipped %d, want 1", stats.GapsSkipped)
	}
}

// Several gaps in a row: each packet waits from its own arrival, so packets that arrived together
// come out together, not one hold per gap later.
func TestInboundFECGapsInARowDoNotAddTheirHoldsUp(t *testing.T) {
	var fec InboundFEC
	fec.Arrive(0, 1, fecTestPacket(1, []byte{1}))
	for _, sequence := range []uint16{3, 5, 7} {
		wantSequences(t, "packet after a gap", fec.Arrive(10, sequence, fecTestPacket(sequence, []byte{1})))
	}
	wantSequences(t, "poll at the deadline", fec.Poll(10+FECHoldMs), 3, 5, 7)
	if stats := fec.TakeStats(); stats.GapsSkipped != 3 || stats.PacketsSkipped != 3 {
		t.Fatalf("gaps skipped %d, packets skipped %d, want 3, 3", stats.GapsSkipped, stats.PacketsSkipped)
	}
}

// 101 lost and 102 late when the repair comes: two missing, so it waits. 102 arriving makes one
// parity enough, and 101 is rebuilt.
func TestInboundFECRepairShortOfTwoPacketsWaitsForALateOne(t *testing.T) {
	var packets [][]byte
	for s := uint16(100); s < 104; s++ {
		packets = append(packets, fecTestPacket(s, []byte{byte(s), 3, byte(s)}))
	}
	var fec InboundFEC
	fec.Arrive(0, 100, packets[0])
	fec.Arrive(1, 103, packets[3])
	wantSequences(t, "repair two short", fec.Repair(2, fecTestSSRC, fecRepairOf(t, packets)))
	ready := fec.Arrive(3, 102, packets[2])
	wantSequences(t, "late packet", ready, 101, 102, 103)
	if !bytes.Equal(ready[0].Packet, packets[1]) {
		t.Fatalf("rebuilt packet = %x, want %x", ready[0].Packet, packets[1])
	}
	if stats := fec.TakeStats(); stats.PacketsRecovered != 1 || stats.RepairsInsufficient != 0 {
		t.Fatalf("recovered %d, insufficient %d, want 1, 0", stats.PacketsRecovered, stats.RepairsInsufficient)
	}
}

func TestInboundFECGivesUpARepairStillShortWithItsGap(t *testing.T) {
	var packets [][]byte
	for s := uint16(100); s < 104; s++ {
		packets = append(packets, fecTestPacket(s, []byte{byte(s)}))
	}
	var fec InboundFEC
	fec.Arrive(0, 100, packets[0])
	fec.Arrive(1, 103, packets[3])
	wantSequences(t, "repair two short", fec.Repair(2, fecTestSSRC, fecRepairOf(t, packets)))
	wantSequences(t, "poll at the deadline", fec.Poll(2+FECHoldMs), 103)
	if stats := fec.TakeStats(); stats.RepairsInsufficient != 1 {
		t.Fatalf("insufficient repairs %d, want 1", stats.RepairsInsufficient)
	}
}

func TestInboundFECHoldBoundReleasesBeforeTheDeadline(t *testing.T) {
	var fec InboundFEC
	fec.Arrive(0, 1, fecTestPacket(1, []byte{1}))
	for sequence := uint16(3); sequence < 3+fecHoldMax; sequence++ {
		wantSequences(t, "packet after the gap", fec.Arrive(1, sequence, fecTestPacket(sequence, []byte{1})))
	}
	if len(fec.held) != fecHoldMax {
		t.Fatalf("%d packets held, want %d", len(fec.held), fecHoldMax)
	}
	last := uint16(3 + fecHoldMax)
	var want []uint16
	for sequence := uint16(3); sequence <= last; sequence++ {
		want = append(want, sequence)
	}
	wantSequences(t, "packet past the bound", fec.Arrive(1, last, fecTestPacket(last, []byte{1})), want...)
	if len(fec.held) != 0 {
		t.Fatalf("%d packets still held", len(fec.held))
	}
	if stats := fec.TakeStats(); stats.GapsSkipped != 1 || stats.PacketsSkipped != 1 {
		t.Fatalf("gaps skipped %d, packets skipped %d, want 1, 1", stats.GapsSkipped, stats.PacketsSkipped)
	}
}

func TestInboundFECPendingBoundEvictsTheOldestShortRepair(t *testing.T) {
	var fec InboundFEC
	fec.Arrive(0, 100, fecTestPacket(100, []byte{1}))
	var repairs [][]byte
	for n := 0; n <= fecPendingMax; n++ {
		repairs = append(repairs, fecRepairOf(t, [][]byte{fecTestPacket(101, []byte{byte(n)}), fecTestPacket(102, []byte{2})}))
	}
	for _, repair := range repairs {
		wantSequences(t, "repair two short", fec.Repair(1, fecTestSSRC, repair))
	}
	if len(fec.pending) != fecPendingMax {
		t.Fatalf("%d repairs pending, want %d", len(fec.pending), fecPendingMax)
	}
	if !bytes.Equal(fec.pending[0].payload, repairs[1]) {
		t.Fatal("the oldest short repair was not the one evicted")
	}
	if stats := fec.TakeStats(); stats.RepairsInsufficient != 1 {
		t.Fatalf("insufficient repairs %d, want 1", stats.RepairsInsufficient)
	}
}

func TestInboundFECIgnoresARepairForAnotherStream(t *testing.T) {
	var packets [][]byte
	for s := uint16(100); s < 103; s++ {
		packets = append(packets, fecTestPacket(s, []byte{byte(s)}))
	}
	var fec InboundFEC
	fec.Arrive(0, 100, packets[0])
	fec.Arrive(1, 102, packets[2])
	wantSequences(t, "repair for another stream", fec.Repair(2, fecTestSSRC+1, fecRepairOf(t, packets)))
	if stats := fec.TakeStats(); stats.RepairsReceived != 0 || stats.PacketsRecovered != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

// h264TestPacket is a plaintext H.264 RTP packet of the test stream with WhatsApp's header.
func h264TestPacket(sequence uint16, timestamp uint32, marker bool, payload []byte) []byte {
	header := RtpHeader{PayloadType: RtpPayloadTypeH264, SequenceNumber: sequence, Timestamp: timestamp, Ssrc: fecTestSSRC, Marker: marker}
	return append(EncodeRtpHeader(&header), payload...)
}

// pushReleased feeds released packets into the assembler, as the receive loop does, and returns
// the access units completed and whether reassembly asked for a keyframe.
func pushReleased(t *testing.T, assembler *H264AccessUnitAssembler, released []ReleasedPacket) ([][]byte, bool) {
	t.Helper()
	var units [][]byte
	recovery := false
	for _, r := range released {
		header, ok := ParseRtpHeader(r.Packet)
		headerLen, okLen := RtpHeaderByteLength(r.Packet)
		if !ok || !okLen {
			t.Fatalf("released packet is not RTP: %x", r.Packet)
		}
		au, _, complete, needed := assembler.PushWithTimeOffset(header.SequenceNumber, header.Timestamp, 0, false, header.Marker, r.Packet[headerLen:])
		recovery = recovery || needed
		if complete {
			units = append(units, au)
		}
	}
	return units, recovery
}

// A packet reordered inside the hold window used to cost the picture and a keyframe request:
// reassembly reads packets in arrival order. Held, the picture comes out whole and nothing is
// asked for.
func TestInboundFECReorderedPacketInsideTheHoldYieldsTheAccessUnit(t *testing.T) {
	nalu := make([]byte, 2400)
	nalu[0] = 0x41
	for i := 1; i < len(nalu); i++ {
		nalu[i] = byte(i)
	}
	payloads := PackageH264NALU(nalu)
	if len(payloads) != 4 {
		t.Fatalf("%d fragments, want 4", len(payloads))
	}
	var packets [][]byte
	for i, payload := range payloads {
		packets = append(packets, h264TestPacket(uint16(10+i), 3000, i == len(payloads)-1, payload))
	}
	arrival := []int{0, 2, 1, 3}

	var bare H264AccessUnitAssembler
	bareRecovery := false
	for _, i := range arrival {
		header, _ := ParseRtpHeader(packets[i])
		headerLen, _ := RtpHeaderByteLength(packets[i])
		if _, _, complete, needed := bare.PushWithTimeOffset(header.SequenceNumber, header.Timestamp, 0, false, header.Marker, packets[i][headerLen:]); complete {
			t.Fatal("arrival-order reassembly completed a reordered picture")
		} else {
			bareRecovery = bareRecovery || needed
		}
	}
	if !bareRecovery {
		t.Fatal("arrival-order reassembly did not ask for a keyframe")
	}

	var fec InboundFEC
	var assembler H264AccessUnitAssembler
	var units [][]byte
	recovery := false
	for now, i := range arrival {
		got, needed := pushReleased(t, &assembler, fec.Arrive(uint64(now*5), uint16(10+i), packets[i]))
		units = append(units, got...)
		recovery = recovery || needed
	}
	want := append([]byte{0, 0, 0, 1}, nalu...)
	if len(units) != 1 || !bytes.Equal(units[0], want) {
		t.Fatalf("held reassembly gave %d access units, want the picture once", len(units))
	}
	stats := fec.TakeStats()
	if recovery || stats.GapsSkipped != 0 {
		t.Fatalf("a reordered packet asked for a keyframe: recovery %v, stats %+v", recovery, stats)
	}
	if stats.PacketsHeld != 1 || stats.PacketsFilledLate != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

// The receiving half end to end: a packet lost from a picture is rebuilt from the repair packets
// that follow it, and the pictures come out exactly as a lossless receiver assembles them.
func TestInboundFECRebuildsALostPacketFromThePeersRepair(t *testing.T) {
	sender := NewVideoFECSender(DefaultVideoFECConfig())
	type wirePacket struct {
		plain  []byte
		repair bool
	}
	var wire []wirePacket
	sequence := uint16(1)
	for frame := 0; frame < 2; frame++ {
		nalu := make([]byte, 20_000)
		nalu[0] = 0x65
		for i := 1; i < len(nalu); i++ {
			nalu[i] = byte(i*7 + frame)
		}
		payloads := PackageH264NALU(nalu)
		sender.BeginAccessUnit(len(payloads), uint64(frame)*59)
		for i, payload := range payloads {
			packet := h264TestPacket(sequence, uint32(3000*(frame+1)), i == len(payloads)-1, payload)
			sequence++
			wire = append(wire, wirePacket{plain: packet})
			for _, repair := range sender.Push(packet) {
				wire = append(wire, wirePacket{plain: repair, repair: true})
			}
		}
	}

	var lossless H264AccessUnitAssembler
	var fec InboundFEC
	var held H264AccessUnitAssembler
	var expected, rebuilt [][]byte
	video := 0
	for now, packet := range wire {
		if packet.repair {
			got, _ := pushReleased(t, &held, fec.Repair(uint64(now), fecTestSSRC, packet.plain))
			rebuilt = append(rebuilt, got...)
			continue
		}
		got, _ := pushReleased(t, &lossless, []ReleasedPacket{{Packet: packet.plain}})
		expected = append(expected, got...)
		video++
		if video == 3 {
			continue // lost on the way
		}
		header, _ := ParseRtpHeader(packet.plain)
		got, _ = pushReleased(t, &held, fec.Arrive(uint64(now), header.SequenceNumber, packet.plain))
		rebuilt = append(rebuilt, got...)
	}
	if len(expected) != 2 {
		t.Fatalf("lossless reassembly gave %d access units, want 2", len(expected))
	}
	if len(rebuilt) != len(expected) {
		t.Fatalf("held reassembly gave %d access units, want %d", len(rebuilt), len(expected))
	}
	for i := range expected {
		if !bytes.Equal(rebuilt[i], expected[i]) {
			t.Fatalf("access unit %d differs from the lossless one", i)
		}
	}
	if stats := fec.TakeStats(); stats.PacketsRecovered != 1 || stats.GapsSkipped != 0 {
		t.Fatalf("recovered %d, gaps skipped %d, want 1, 0", stats.PacketsRecovered, stats.GapsSkipped)
	}
}

// Packets of a multi-slice picture arrive out of order -- its marker before slices sent ahead of
// it, and the next picture's first packet before this one's first -- within the hold. The picture
// still comes out whole, once, and the next one after it.
func TestInboundFECKeepsReorderedSlicesOfAMultislicePicture(t *testing.T) {
	slice := func(firstMB byte, length int) []byte {
		nal := []byte{0x41, firstMB}
		for i := 0; i < length; i++ {
			nal = append(nal, byte(i%251)|1)
		}
		return nal
	}
	annexB := func(nals ...[]byte) []byte {
		var out []byte
		for _, nal := range nals {
			out = append(append(out, 0, 0, 0, 1), nal...)
		}
		return out
	}
	before := slice(0x80, 100)
	first, middle, last := slice(0x80, 300), slice(0x40, 3_000), slice(0x60, 300)
	next := slice(0x80, 200)

	var fec InboundFEC
	var assembler H264AccessUnitAssembler
	completed, recovery := pushReleased(t, &assembler, fec.Arrive(0, 1, h264TestPacket(1, 1000, true, before)))

	// The picture: its first slice, the middle one in FU-A fragments, its last slice with the marker.
	picture := [][]byte{h264TestPacket(2, 2000, false, first)}
	fragments := PackageH264NALU(middle)
	if len(fragments) < 2 {
		t.Fatal("the middle slice should span FU-A fragments")
	}
	for i, fragment := range fragments {
		picture = append(picture, h264TestPacket(uint16(3+i), 2000, false, fragment))
	}
	picture = append(picture, h264TestPacket(uint16(3+len(fragments)), 2000, true, last))
	nextPacket := h264TestPacket(uint16(4+len(fragments)), 3000, true, next)

	// Marker first, then the rest of the picture backwards, with the next picture's packet ahead
	// of the picture's first.
	var order [][]byte
	for i := len(picture) - 1; i >= 1; i-- {
		order = append(order, picture[i])
	}
	order = append(order, nextPacket, picture[0])
	for now, packet := range order {
		header, _ := ParseRtpHeader(packet)
		got, needed := pushReleased(t, &assembler, fec.Arrive(uint64(now*5), header.SequenceNumber, packet))
		completed = append(completed, got...)
		recovery = recovery || needed
	}
	want := [][]byte{annexB(before), annexB(first, middle, last), annexB(next)}
	if len(completed) != len(want) {
		t.Fatalf("%d access units, want %d", len(completed), len(want))
	}
	for i := range want {
		if !bytes.Equal(completed[i], want[i]) {
			t.Fatalf("access unit %d differs", i)
		}
	}
	if stats := fec.TakeStats(); recovery || stats.GapsSkipped != 0 {
		t.Fatalf("recovery %v, stats %+v", recovery, stats)
	}
}

// A slow stream under loss, end to end: one packet per picture at 17 pictures per second, every
// tenth packet lost. Each lost packet is rebuilt before its hold runs out, so no gap is skipped
// and no keyframe is asked for.
func TestInboundFECRebuildsASlowStreamsLossesInTime(t *testing.T) {
	sender := NewVideoFECSender(DefaultVideoFECConfig())
	var fec InboundFEC
	sequence := uint16(1)
	delivered := 0
	const frames = 200
	for frame := 0; frame < frames; frame++ {
		now := uint64(frame) * 59
		sender.BeginAccessUnit(1, now)
		packet := h264TestPacket(sequence, uint32(frame)*5310, true, []byte{0x41, byte(frame)})
		repairs := sender.Push(packet)
		delivered += len(fec.Poll(now))
		if frame%10 != 3 {
			delivered += len(fec.Arrive(now, sequence, packet))
		}
		for _, repair := range repairs {
			delivered += len(fec.Repair(now, fecTestSSRC, repair))
		}
		sequence++
	}
	stats := fec.TakeStats()
	if stats.GapsSkipped != 0 || stats.RepairsLate != 0 {
		t.Fatalf("gaps were given up on: %+v", stats)
	}
	if stats.PacketsRecovered != frames/10 || delivered != frames {
		t.Fatalf("recovered %d of %d lost, delivered %d of %d", stats.PacketsRecovered, frames/10, delivered, frames)
	}
}

package meowcaller

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/purpshell/meowcaller/rtp"
)

// The inbound 1:1 video path: the hold in front of reassembly, the keyframe decision and the
// timestamps handed to the sink.
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/session.rs#L2131-L2233

const videoReceiveTestSSRC = 0x55667788

// plainVideoPacket is a plaintext H.264 RTP packet as the receive loop hands it to the hold: the
// header as it arrived, then the decrypted payload. With hasOffset, the header carries WhatsApp's
// video extension and offset as its media time offset.
func plainVideoPacket(sequence uint16, timestamp uint32, marker bool, offset int16, hasOffset bool, payload []byte) []byte {
	header := rtp.RtpHeader{PayloadType: rtp.RtpPayloadTypeH264, SequenceNumber: sequence, Timestamp: timestamp, Ssrc: videoReceiveTestSSRC, Marker: marker}
	if hasOffset {
		header.VideoExtension = &rtp.VideoRtpExtension{ShortOffset: offset}
	}
	return append(rtp.EncodeRtpHeader(&header), payload...)
}

// videoTestAccessUnit is an Annex-B access unit: SPS, PPS and an IDR slice, or one delta slice,
// of size bytes past its NAL header, none of them zero.
func videoTestAccessUnit(idr bool, size int) []byte {
	var au []byte
	nal := byte(0x41)
	if idr {
		au = append(au, 0, 0, 0, 1, 0x67, 0x42, 0, 0x1f, 0, 0, 0, 1, 0x68, 0xce, 6, 0xe2)
		nal = 0x65
	}
	au = append(au, 0, 0, 0, 1, nal)
	for i := 0; i < size; i++ {
		au = append(au, byte(i*7)|1)
	}
	return au
}

// timedVideoSink records what it is handed, and how.
type timedVideoSink struct {
	plain  [][]byte
	timed  [][]byte
	stamps []uint32
}

func (s *timedVideoSink) WriteVideo(accessUnit []byte) error {
	s.plain = append(s.plain, accessUnit)
	return nil
}

func (s *timedVideoSink) WriteVideoAt(accessUnit []byte, rtpTimestamp uint32) error {
	s.timed = append(s.timed, accessUnit)
	s.stamps = append(s.stamps, rtpTimestamp)
	return nil
}

func (s *timedVideoSink) Close() error { return nil }

var _ VideoTimestampSink = (*timedVideoSink)(nil)

// A packet reordered inside the hold window used to cost the picture and a keyframe request:
// reassembly reads packets in arrival order. In a 1:1 call the hold puts it back in its place.
func TestVideoReceiveReorderedPacketInsideTheHoldYieldsTheAccessUnitWithoutAKeyframeRequest(t *testing.T) {
	nalu := make([]byte, 2400)
	nalu[0] = 0x41
	for i := 1; i < len(nalu); i++ {
		nalu[i] = byte(i) | 1
	}
	payloads := rtp.PackageH264NALU(nalu)
	if len(payloads) != 4 {
		t.Fatalf("%d fragments, want 4", len(payloads))
	}
	var packets [][]byte
	for i, payload := range payloads {
		packets = append(packets, plainVideoPacket(uint16(10+i), 3000, i == len(payloads)-1, 0, false, payload))
	}
	arrival := []int{0, 2, 1, 3}
	receive := func(held bool) ([]receivedVideoFrame, bool) {
		state := &videoReceiveState{orientation: -1}
		var frames []receivedVideoFrame
		due := false
		for now, i := range arrival {
			released := state.release(uint64(now*5), held, uint16(10+i), packets[i])
			recovery := state.reassemble(released, nil, func(frame receivedVideoFrame) {
				frames = append(frames, frame)
			})
			due = due || videoKeyframeDue(state.hold.TakeStats(), recovery)
		}
		return frames, due
	}

	frames, due := receive(true)
	want := append([]byte{0, 0, 0, 1}, nalu...)
	if len(frames) != 1 || !bytes.Equal(frames[0].accessUnit, want) {
		t.Fatalf("held receive gave %d access units, want the picture once", len(frames))
	}
	if frames[0].timestamp != 3000 || frames[0].ssrc != videoReceiveTestSSRC {
		t.Fatalf("access unit timestamp %d ssrc %#x", frames[0].timestamp, frames[0].ssrc)
	}
	if due {
		t.Fatal("a packet reordered inside the hold asked for a keyframe")
	}

	// Without the hold, as in a group call, the same arrival order loses the picture.
	frames, due = receive(false)
	if len(frames) != 0 || !due {
		t.Fatalf("unheld receive gave %d access units, keyframe due %v; want none and true", len(frames), due)
	}
}

func TestVideoTimestampSinkTakesEachAccessUnitWithItsTimestamp(t *testing.T) {
	au := []byte{0, 0, 0, 1, 0x65, 1, 2}
	timed := &timedVideoSink{}
	if err := writeVideoSink(timed, au, 123456); err != nil {
		t.Fatal(err)
	}
	if len(timed.plain) != 0 || len(timed.timed) != 1 || !bytes.Equal(timed.timed[0], au) || timed.stamps[0] != 123456 {
		t.Fatalf("timestamp sink got plain %d, timed %d, stamps %v", len(timed.plain), len(timed.timed), timed.stamps)
	}
	var plain [][]byte
	sink := VideoSinkFunc(func(accessUnit []byte) { plain = append(plain, accessUnit) })
	if err := writeVideoSink(sink, au, 123456); err != nil {
		t.Fatal(err)
	}
	if len(plain) != 1 || !bytes.Equal(plain[0], au) {
		t.Fatalf("plain sink got %d access units, want 1", len(plain))
	}
}

// An iPhone sender was seen sending a picture on the previous picture's RTP timestamp, its media
// time offset a frame interval later. The sink gets the two a frame interval apart.
func TestVideoReceiveTimesPicturesThatShareAnRTPTimestamp(t *testing.T) {
	state := &videoReceiveState{orientation: -1}
	sink := &timedVideoSink{}
	for i, picture := range []struct {
		offset int16
		nal    []byte
	}{{12, []byte{0x41, 1, 3}}, {79, []byte{0x41, 5, 7}}, {12, []byte{0x41, 9, 11}}} {
		timestamp := uint32(9000)
		if i == 2 {
			timestamp = 21000
		}
		sequence := uint16(i + 1)
		released := state.release(0, true, sequence, plainVideoPacket(sequence, timestamp, true, picture.offset, true, picture.nal))
		state.reassemble(released, nil, func(frame receivedVideoFrame) {
			if err := writeVideoSink(sink, frame.accessUnit, frame.timestamp); err != nil {
				t.Fatal(err)
			}
		})
	}
	if want := []uint32{9000, 9000 + 67*90, 21000}; !slices.Equal(sink.stamps, want) || len(sink.plain) != 0 {
		t.Fatalf("sink stamps %v (plain writes %d), want %v", sink.stamps, len(sink.plain), want)
	}
}

// The receiving half end to end, through the peer's encryption. Our own sender stands in for the
// peer, its video and repair packets protected under the peer's keys on the peer's streams. One
// video packet is lost on the way; the repair packets after it rebuild it, and the pictures come
// out exactly as a receiver that lost nothing assembles them, with no keyframe asked for.
func TestHeldVideoReceiverRebuildsALostPacketFromThePeersRepair(t *testing.T) {
	callKey := iota32()
	self := mediaTestJID("111111111111111", 0)
	peer := mediaTestJID("222222222222222", 0)
	participantID := rtp.FormatE2ESrtpParticipantID(peer.String())
	videoSSRC, err := rtp.DeriveWasmParticipantSsrc("CID", participantID, rtp.VideoSlotWord)
	if err != nil {
		t.Fatalf("derive peer video SSRC: %v", err)
	}
	fecSSRC, err := rtp.DeriveWasmParticipantSsrc("CID", participantID, rtp.VideoFECSlotWord)
	if err != nil {
		t.Fatalf("derive peer video FEC SSRC: %v", err)
	}
	pipe, err := NewMediaPipeline(callKey, peer.String(), self.String(), videoSSRC, FrameSamples)
	if err != nil {
		t.Fatalf("peer pipeline: %v", err)
	}
	sender := &videoSender{
		pipe:             pipe,
		stream:           rtp.NewVideoRtpStream(videoSSRC, 4500),
		active:           true,
		keyframeRequired: true,
		fec:              newVideoFECStream(fecSSRC, rtp.DefaultVideoFECConfig()),
	}
	accessUnits := [][]byte{videoTestAccessUnit(true, 40_000), videoTestAccessUnit(false, 20_000)}
	var wire [][]byte
	for i, au := range accessUnits {
		packets := sender.protectAccessUnit(au, 50*time.Millisecond)
		if len(packets) == 0 {
			t.Fatalf("access unit %d was not sent", i)
		}
		wire = append(wire, packets...)
	}

	type outcome struct {
		frames  []receivedVideoFrame
		stats   rtp.InboundFECStats
		due     bool
		repairs int
	}
	// receive runs the wire through a fresh receiver, losing the lose-th video packet (1-based;
	// 0 loses nothing).
	receive := func(lose int) outcome {
		registry, err := newParticipantReceiveRegistry("CID", callKey, self.String(), peer.String(), nil)
		if err != nil {
			t.Fatalf("receive registry: %v", err)
		}
		var state videoReceiveState
		var out outcome
		video := 0
		for now, packet := range wire {
			header, ok := rtp.ParseRtpHeader(packet)
			if !ok {
				t.Fatalf("packet %d is not RTP", now)
			}
			var released []rtp.ReleasedPacket
			switch classifyMediaPayload(header) {
			case mediaPayloadVideo:
				if video++; video == lose {
					continue // lost on the way
				}
				media, ok := registry.UnprotectVideo(packet)
				if !ok {
					t.Fatalf("video packet %d failed to unprotect", now)
				}
				headerLen, _ := rtp.RtpHeaderByteLength(packet)
				plain := append(append([]byte(nil), packet[:headerLen]...), media.Payload...)
				released = state.release(uint64(now), true, media.Header.SequenceNumber, plain)
			case mediaPayloadVideoFEC:
				media, ok := registry.UnprotectVideoFEC(packet)
				if !ok {
					t.Fatalf("repair packet %d failed to unprotect", now)
				}
				out.repairs++
				released = state.hold.Repair(uint64(now), media.receiver.videoSSRC, media.Payload)
			default:
				t.Fatalf("packet %d has payload type %d", now, header.PayloadType)
			}
			stats := state.hold.TakeStats()
			out.stats.Add(stats)
			recovery := state.reassemble(released, nil, func(frame receivedVideoFrame) {
				out.frames = append(out.frames, frame)
			})
			out.due = out.due || videoKeyframeDue(stats, recovery)
		}
		return out
	}

	lossless := receive(0)
	if len(lossless.frames) != len(accessUnits) || lossless.due || lossless.repairs == 0 {
		t.Fatalf("lossless receive: %d access units, keyframe due %v, %d repair packets", len(lossless.frames), lossless.due, lossless.repairs)
	}
	for i, frame := range lossless.frames {
		if !bytes.Equal(frame.accessUnit, accessUnits[i]) {
			t.Fatalf("lossless access unit %d differs from the one sent", i)
		}
	}
	lossy := receive(3)
	if len(lossy.frames) != len(lossless.frames) {
		t.Fatalf("held receive gave %d access units, want %d", len(lossy.frames), len(lossless.frames))
	}
	for i := range lossless.frames {
		if !bytes.Equal(lossy.frames[i].accessUnit, lossless.frames[i].accessUnit) || lossy.frames[i].timestamp != lossless.frames[i].timestamp {
			t.Fatalf("held access unit %d differs from the lossless one", i)
		}
	}
	if lossy.stats.PacketsRecovered != 1 || lossy.stats.GapsSkipped != 0 || lossy.due {
		t.Fatalf("held receive: recovered %d, gaps skipped %d, keyframe due %v", lossy.stats.PacketsRecovered, lossy.stats.GapsSkipped, lossy.due)
	}
}

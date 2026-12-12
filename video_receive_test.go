package meowcaller

import (
	"bytes"
	"encoding/binary"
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

// plainAudioPacket is an audio RTP packet as the peer's audio stream writes it, in the clear: the
// 16-byte header, then payload.
func plainAudioPacket(ssrc uint32, sequence uint16, timestamp uint32, payload []byte) []byte {
	header := rtp.RtpHeader{PayloadType: rtp.RtpPayloadTypeOpus, SequenceNumber: sequence, Timestamp: timestamp, Ssrc: ssrc}
	return append(rtp.EncodeRtpHeader(&header), payload...)
}

// videoCarrierHeader is a marked H.264 RTP header whose 0xdebe block holds only the audio
// piggyback element, saying the first mediaLen payload bytes are the video's own.
func videoCarrierHeader(ssrc uint32, sequence uint16, timestamp uint32, mediaLen int) []byte {
	header := []byte{0x90, 0x80 | rtp.RtpPayloadTypeH264, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xde, 0xbe, 0, 1, 0x71, 0, 0, 0}
	binary.BigEndian.PutUint16(header[2:4], sequence)
	binary.BigEndian.PutUint32(header[4:8], timestamp)
	binary.BigEndian.PutUint32(header[8:12], ssrc)
	binary.BigEndian.PutUint16(header[17:19], uint16(mediaLen))
	return header
}

// A received carrier's audio went out when it arrived; a rebuilt one's never did, and is handed
// over from reassembly instead.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/session.rs#L2235-L2277
func TestVideoReceiveHandsOverTheAudioOfARebuiltCarrier(t *testing.T) {
	media := []byte{0x41, 1, 2, 3}
	audio := []byte{0x80, rtp.RtpPayloadTypeOpus, 0, 9, 0, 0, 0, 1, 0, 0, 0, 2, 0xf8, 0xff}
	// 0xdebe with one word: the audio piggyback element, naming where the audio starts.
	carrier := []byte{0x90, rtp.RtpPayloadTypeH264, 0, 7, 0, 0, 0x23, 0x28, 0, 0, 0, 5, 0xde, 0xbe, 0, 1, 0x71, 0, byte(len(media)), 0}
	carrier = append(append(carrier, media...), audio...)
	var state videoReceiveState
	state.reassemble([]rtp.ReleasedPacket{{Packet: carrier}}, nil, nil)
	if recovered := state.takeRecoveredAudio(); len(recovered) != 0 {
		t.Fatalf("a received carrier's audio was handed over again from reassembly: %x", recovered)
	}
	state.reassemble([]rtp.ReleasedPacket{{Packet: carrier, Rebuilt: true}}, nil, nil)
	recovered := state.takeRecoveredAudio()
	if len(recovered) != 1 || !bytes.Equal(recovered[0], audio) {
		t.Fatalf("rebuilt carrier handed over %x, want [%x]", recovered, audio)
	}
	if again := state.takeRecoveredAudio(); len(again) != 0 {
		t.Fatalf("recovered audio taken twice: %x", again)
	}
}

// The peer's video with its audio riding on it, through the peer's encryption: the access unit is
// the one the same video without audio gives, the audio is decoded once, and the same audio
// packet is not decoded again, carried a second time or sent on its own, in either order.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/engine.rs#L14247-L14293
func TestCarriedAudioIsSplitOffTheVideoAndDecodedOnce(t *testing.T) {
	callKey := iota32()
	self := mediaTestJID("111111111111111", 0)
	peer := mediaTestJID("222222222222222", 0)
	participantID := rtp.FormatE2ESrtpParticipantID(peer.String())
	videoSSRC, err := rtp.DeriveWasmParticipantSsrc("CID", participantID, rtp.VideoSlotWord)
	if err != nil {
		t.Fatalf("derive peer video SSRC: %v", err)
	}
	videoTx, err := NewMediaPipeline(callKey, peer.String(), self.String(), videoSSRC, FrameSamples)
	if err != nil {
		t.Fatalf("peer video pipeline: %v", err)
	}
	audioTx, audioSSRC := participantAudioSender(t, callKey, self, peer)
	decoder := &recordingParticipantDecoder{}
	registry, err := newParticipantReceiveRegistry("CID", callKey, self.String(), peer.String(), func() participantAudioDecoder {
		return decoder
	})
	if err != nil {
		t.Fatalf("receive registry: %v", err)
	}
	standalone := func(sequence uint16, payload []byte) []byte {
		t.Helper()
		header := rtp.RtpHeader{PayloadType: rtp.RtpPayloadTypeOpus, SequenceNumber: sequence, Timestamp: uint32(sequence) * 960, Ssrc: audioSSRC}
		packet, protectErr := audioTx.ProtectRepair(rtp.EncodeRtpHeader(&header), audioSSRC, sequence, 0, payload)
		if protectErr != nil {
			t.Fatalf("protect standalone audio: %v", protectErr)
		}
		return packet
	}

	nal := []byte{0x41, 5, 6, 7, 8}
	audio := plainAudioPacket(audioSSRC, 5, 5*960, []byte{0x11, 0x22})
	header := videoCarrierHeader(videoSSRC, 1, 3000, len(nal))
	packet, err := videoTx.ProtectRepair(header, videoSSRC, 1, 0, append(bytes.Clone(nal), audio...))
	if err != nil {
		t.Fatalf("protect carrier: %v", err)
	}
	media, ok := registry.UnprotectVideo(packet)
	if !ok {
		t.Fatal("carrier failed to unprotect")
	}
	_, carried, ok := rtp.SplitWhatsappAudioPiggyback(packet, media.Payload)
	if !ok || !bytes.Equal(carried, audio) {
		t.Fatalf("carried audio = (%x, %v), want (%x, true)", carried, ok, audio)
	}

	// The hold keeps the payload whole; reassembly reads only the video's part of it.
	var state videoReceiveState
	var frames []receivedVideoFrame
	plain := append(bytes.Clone(header), media.Payload...)
	state.reassemble(state.release(0, true, 1, plain), nil, func(frame receivedVideoFrame) {
		frames = append(frames, frame)
	})
	var bare videoReceiveState
	var bareFrames []receivedVideoFrame
	bare.reassemble(bare.release(0, true, 1, plainVideoPacket(1, 3000, true, 0, false, nal)), nil, func(frame receivedVideoFrame) {
		bareFrames = append(bareFrames, frame)
	})
	if len(frames) != 1 || len(bareFrames) != 1 || !bytes.Equal(frames[0].accessUnit, bareFrames[0].accessUnit) {
		t.Fatalf("carrier gave %d access units, the same video without audio %d; want the same one", len(frames), len(bareFrames))
	}
	if want := append([]byte{0, 0, 0, 1}, nal...); !bytes.Equal(frames[0].accessUnit, want) {
		t.Fatalf("access unit %x, want %x", frames[0].accessUnit, want)
	}
	if recovered := state.takeRecoveredAudio(); len(recovered) != 0 {
		t.Fatalf("a received carrier left recovered audio: %x", recovered)
	}

	decoded, audioHeader, ok := registry.DecodeCarriedAudio(media.receiver, carried)
	if !ok || decoded.SSRC != audioSSRC || decoded.Timestamp != 5*960 || audioHeader.SequenceNumber != 5 {
		t.Fatalf("carried audio decoded = %+v, seq %d, %v", decoded, audioHeader.SequenceNumber, ok)
	}
	if len(decoder.payloads) != 1 || !bytes.Equal(decoder.payloads[0], []byte{0x11, 0x22}) {
		t.Fatalf("decoder got %x, want the carried payload once", decoder.payloads)
	}
	// The same audio in a second carrier, then on its own.
	if decoded, _, ok := registry.DecodeCarriedAudio(media.receiver, carried); ok || !decoded.Replayed {
		t.Fatalf("carried audio decoded twice: %+v, %v", decoded, ok)
	}
	if decoded, ok := registry.DecodeAudio(standalone(5, []byte{0x11, 0x22})); ok || !decoded.Replayed {
		t.Fatalf("standalone copy of carried audio = %+v, %v; want turned away as heard", decoded, ok)
	}
	// The other order: heard on its own first, then carried.
	if _, ok := registry.DecodeAudio(standalone(6, []byte{0x33})); !ok {
		t.Fatal("standalone audio failed to decode")
	}
	if decoded, _, ok := registry.DecodeCarriedAudio(media.receiver, plainAudioPacket(audioSSRC, 6, 6*960, []byte{0x33})); ok || !decoded.Replayed {
		t.Fatalf("carried copy of standalone audio = %+v, %v; want turned away as heard", decoded, ok)
	}
	if len(decoder.payloads) != 2 {
		t.Fatalf("decoder ran %d times, want 2", len(decoder.payloads))
	}

	// Not the carrier's audio stream, or not audio at all: dropped, and not as a replay.
	if decoded, _, ok := registry.DecodeCarriedAudio(media.receiver, plainAudioPacket(audioSSRC^1, 7, 7*960, []byte{0x44})); ok || decoded.Replayed {
		t.Fatalf("audio of another stream = %+v, %v", decoded, ok)
	}
	unknown := plainAudioPacket(audioSSRC, 8, 8*960, []byte{0x55})
	unknown[1] = 106
	if decoded, _, ok := registry.DecodeCarriedAudio(media.receiver, unknown); ok || decoded.Replayed {
		t.Fatalf("carried packet of an unknown payload type = %+v, %v", decoded, ok)
	}
	if len(decoder.payloads) != 2 {
		t.Fatalf("decoder ran %d times, want still 2", len(decoder.payloads))
	}
}

// A carrier lost on the way is rebuilt from the repair packet that protects it, audio and all:
// the pictures are the ones a receiver that lost nothing assembles, and the lost carrier's audio
// reaches the audio path in order, ahead of the audio of the carrier whose arrival rebuilt it.
func TestRebuiltCarrierHandsItsAudioOverInOrder(t *testing.T) {
	const audioSSRC = 0x0a0b0c0d
	var nals, audios, carriers [][]byte
	for i := range 3 {
		nal := []byte{0x41, byte(i + 1), 2, 3, 4, 5}
		audio := plainAudioPacket(audioSSRC, uint16(20+i), uint32(i+1)*960, []byte{byte(0x10 + i), 9})
		carrier := videoCarrierHeader(videoReceiveTestSSRC, uint16(10+i), uint32(i+1)*3000, len(nal))
		nals = append(nals, nal)
		audios = append(audios, audio)
		carriers = append(carriers, append(append(carrier, nal...), audio...))
	}
	// The repair packet protects the second and third carriers, header and whole payload.
	repair := rtp.EncodeFECPayload(carriers[1:])
	if repair == nil {
		t.Fatal("no repair payload")
	}

	// receive runs the arrivals (an index into carriers, or -1 for the repair packet) through a
	// fresh receiver as the media loop does, and returns the access units and the audio packets
	// handed to the audio path, in order.
	receive := func(arrivals []int) ([][]byte, [][]byte) {
		var state videoReceiveState
		watermark := make(audioTimestampWatermark)
		var units, played [][]byte
		for now, index := range arrivals {
			var released []rtp.ReleasedPacket
			var carried []byte
			if index < 0 {
				released = state.hold.Repair(uint64(now), videoReceiveTestSSRC, repair)
			} else {
				headerLen, _ := rtp.RtpHeaderByteLength(carriers[index])
				_, carried, _ = rtp.SplitWhatsappAudioPiggyback(carriers[index], carriers[index][headerLen:])
				released = state.release(uint64(now), true, uint16(10+index), carriers[index])
			}
			state.reassemble(released, nil, func(frame receivedVideoFrame) {
				units = append(units, frame.accessUnit)
			})
			for _, audio := range sequenceCarriedAudio(state.takeRecoveredAudio(), carried) {
				if audio.recovered && watermark.behind(audio.packet) {
					continue
				}
				header, _ := rtp.ParseRtpHeader(audio.packet)
				watermark.observe(header.Ssrc, header.Timestamp)
				played = append(played, audio.packet)
			}
		}
		return units, played
	}

	units, played := receive([]int{0, 1, 2})
	if len(units) != 3 || !slices.EqualFunc(played, audios, bytes.Equal) {
		t.Fatalf("lossless receive: %d access units, audio %x", len(units), played)
	}
	for i, unit := range units {
		if want := append([]byte{0, 0, 0, 1}, nals[i]...); !bytes.Equal(unit, want) {
			t.Fatalf("lossless access unit %d = %x, want %x", i, unit, want)
		}
	}

	// The second carrier is lost; the repair packet comes before the third carrier, which the
	// rebuild then waits for.
	lostUnits, lostPlayed := receive([]int{0, -1, 2})
	if !slices.EqualFunc(lostUnits, units, bytes.Equal) {
		t.Fatalf("rebuilt receive gave %d access units, want the lossless %d", len(lostUnits), len(units))
	}
	if !slices.EqualFunc(lostPlayed, audios, bytes.Equal) {
		t.Fatalf("rebuilt receive handed on audio %x, want %x", lostPlayed, audios)
	}

	// The third carrier comes before the repair packet: its audio is played on arrival, and the
	// lost carrier's, older, is rebuilt too late to be played in front of it.
	lateUnits, latePlayed := receive([]int{0, 2, -1})
	if !slices.EqualFunc(lateUnits, units, bytes.Equal) {
		t.Fatalf("late-rebuilt receive gave %d access units, want the lossless %d", len(lateUnits), len(units))
	}
	if want := [][]byte{audios[0], audios[2]}; !slices.EqualFunc(latePlayed, want, bytes.Equal) {
		t.Fatalf("late-rebuilt receive handed on audio %x, want %x", latePlayed, want)
	}
}

// What one arrival hands the audio path: the arriving carrier's audio goes in front of the first
// rebuilt audio of its own stream it is not newer than, else last; rebuilt audio at or before the
// newest of its stream already handed on is too late to play.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/engine.rs#L3585-L3626
func TestCarriedAudioSequenceAndWatermark(t *testing.T) {
	const ssrc = 0x0a0b0c0d
	r1 := plainAudioPacket(ssrc, 1, 960, []byte{1})
	r2 := plainAudioPacket(ssrc, 3, 2880, []byte{3})
	order := func(got []carriedAudioPacket) [][]byte {
		var out [][]byte
		for _, packet := range got {
			out = append(out, packet.packet)
		}
		return out
	}
	between := plainAudioPacket(ssrc, 2, 1920, []byte{2})
	onTimestamp := plainAudioPacket(ssrc, 4, 2880, []byte{4})
	newest := plainAudioPacket(ssrc, 5, 3840, []byte{5})
	otherStream := plainAudioPacket(ssrc^1, 1, 0, []byte{6})
	for _, c := range []struct {
		name      string
		recovered [][]byte
		carrier   []byte
		want      [][]byte
	}{
		{"nothing", nil, nil, nil},
		{"only the carrier", nil, r1, [][]byte{r1}},
		{"only rebuilt audio", [][]byte{r1, r2}, nil, [][]byte{r1, r2}},
		{"carrier between two rebuilt", [][]byte{r1, r2}, between, [][]byte{r1, between, r2}},
		{"carrier on the timestamp of a rebuilt one", [][]byte{r1, r2}, onTimestamp, [][]byte{r1, onTimestamp, r2}},
		{"carrier newer than all", [][]byte{r1, r2}, newest, [][]byte{r1, r2, newest}},
		{"carrier of another stream", [][]byte{r1, r2}, otherStream, [][]byte{r1, r2, otherStream}},
	} {
		got := sequenceCarriedAudio(c.recovered, c.carrier)
		if !slices.EqualFunc(order(got), c.want, bytes.Equal) {
			t.Errorf("%s: order %x, want %x", c.name, order(got), c.want)
		}
		for _, packet := range got {
			if packet.recovered == bytes.Equal(packet.packet, c.carrier) {
				t.Errorf("%s: %x marked recovered %v", c.name, packet.packet, packet.recovered)
			}
		}
	}

	watermark := make(audioTimestampWatermark)
	if watermark.behind(r1) {
		t.Fatal("audio is behind a stream nothing was handed on from")
	}
	watermark.observe(ssrc, 1920)
	watermark.observe(ssrc, 960) // older: the watermark stays
	if !watermark.behind(r1) || !watermark.behind(plainAudioPacket(ssrc, 2, 1920, nil)) {
		t.Fatal("audio at or before the newest handed on is not behind")
	}
	if watermark.behind(r2) || watermark.behind(plainAudioPacket(ssrc^1, 1, 0, nil)) {
		t.Fatal("newer audio, or another stream's, is behind")
	}
}

package meowcaller

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/purpshell/meowcaller/diag"
	"github.com/purpshell/meowcaller/rtp"
)

func TestVideoRtpDurationSamples(t *testing.T) {
	tests := []struct {
		name     string
		duration time.Duration
		want     uint32
	}{
		{name: "zero uses fallback", duration: 0, want: defaultVideoRtpStepSamples},
		{name: "negative uses fallback", duration: -time.Millisecond, want: defaultVideoRtpStepSamples},
		{name: "30 fps", duration: time.Second / 30, want: 3000},
		{name: "60 fps", duration: time.Second / 60, want: 1500},
		{name: "sub sample uses fallback", duration: time.Nanosecond, want: defaultVideoRtpStepSamples},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := videoRtpDurationSamples(tt.duration); got != tt.want {
				t.Fatalf("videoRtpDurationSamples(%s) = %d, want %d", tt.duration, got, tt.want)
			}
		})
	}
}

func TestVideoKeyframeRequestsAreSpacedPerStream(t *testing.T) {
	requests := newVideoKeyframeRequests()
	now := time.Unix(100, 0)
	if !requests.request(1, now) {
		t.Fatal("first request was held back")
	}
	if requests.request(1, now.Add(videoPLIInterval-time.Millisecond)) {
		t.Fatal("repeated request inside the interval was sent")
	}
	if !requests.request(2, now.Add(time.Millisecond)) {
		t.Fatal("another participant's first request was held back")
	}
	if !requests.request(1, now.Add(videoPLIInterval)) {
		t.Fatal("request at the interval boundary was held back")
	}
}

func TestVideoKeyframeRequestInsideTheIntervalIsSentWhenItEnds(t *testing.T) {
	requests := newVideoKeyframeRequests()
	now := time.Unix(100, 0)
	requests.request(1, now)
	if _, kept := requests.deadline(); kept {
		t.Fatal("a sent request left a deadline")
	}
	// A burst of losses is one kept request, not one per loss.
	requests.request(1, now.Add(100*time.Millisecond))
	requests.request(1, now.Add(200*time.Millisecond))
	at, kept := requests.deadline()
	if !kept || !at.Equal(now.Add(videoPLIInterval)) {
		t.Fatalf("deadline = %v, %v, want the end of the interval", at, kept)
	}
	if due := requests.due(at.Add(-time.Millisecond)); len(due) != 0 {
		t.Fatalf("due before the deadline = %v", due)
	}
	if due := requests.due(at); len(due) != 1 || due[0] != 1 {
		t.Fatalf("due at the deadline = %v, want stream 1", due)
	}
	if due := requests.due(at.Add(time.Hour)); len(due) != 0 {
		t.Fatalf("the kept request was sent twice: %v", due)
	}
	// Sending it starts a new interval.
	if requests.request(1, at.Add(time.Millisecond)) {
		t.Fatal("the kept request did not start a new interval")
	}
}

func TestVideoKeyframeRequestIsDroppedOnceAnsweredOrTheStreamLeaves(t *testing.T) {
	now := time.Unix(100, 0)
	for name, drop := range map[string]func(*videoKeyframeRequests){
		"answered": func(r *videoKeyframeRequests) { r.answered(1) },
		"left":     func(r *videoKeyframeRequests) { r.forget(1) },
	} {
		requests := newVideoKeyframeRequests()
		requests.request(1, now)
		requests.request(1, now.Add(time.Millisecond))
		drop(requests)
		if _, kept := requests.deadline(); kept {
			t.Errorf("%s: a deadline remained", name)
		}
		if due := requests.due(now.Add(time.Hour)); len(due) != 0 {
			t.Errorf("%s: due = %v, want none", name, due)
		}
	}
}

// What the peer sent us is reported to it whether or not we send video of our own.
func TestVideoReportGoesOutWithoutVideoOfOurOwn(t *testing.T) {
	const ours, theirs = 0x11111111, 0x22222222
	report := &rtp.RtcpReceptionReport{Ssrc: theirs, FractionLost: 12, BytesReceived: 9000, ReceiveRateBps: 800_000}
	for _, tt := range []struct {
		name       string
		packets    uint32
		group      bool
		packetType uint8
	}{
		{"1:1, receiving only", 0, false, rtp.RtcpPtRr},
		{"1:1, sending too", 5, false, rtp.RtcpPtSr},
		{"group, receiving only", 0, true, rtp.RtcpPtRr},
		{"group, sending too", 5, true, rtp.RtcpPtSr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sender, err := newMediaSrtcpSender(iota32(), "111111111111111:0@lid", ours, true)
			if err != nil {
				t.Fatal(err)
			}
			receiver, err := newMediaSrtcpReceiver(iota32(), "111111111111111:0@lid")
			if err != nil {
				t.Fatal(err)
			}
			var packets [][]byte
			sent, err := sendMediaSrtcpReceptionReports(
				sender, rtp.RtcpSenderStats{PacketsSent: tt.packets}, 1_000,
				[]*rtp.RtcpReceptionReport{report}, tt.group,
				func(packet []byte) error { packets = append(packets, packet); return nil },
			)
			if err != nil || sent != 1 || len(packets) != 1 {
				t.Fatalf("sent %d packets %d, %v", sent, len(packets), err)
			}
			plain, _, ok := receiver.unprotect(ours, packets[0])
			if !ok {
				t.Fatal("report did not decrypt")
			}
			if plain[1] != tt.packetType {
				t.Fatalf("packet type = %d, want %d", plain[1], tt.packetType)
			}
			got, ok := rtp.ParseReceptionReportFor(plain, theirs)
			if !ok || got.FractionLost != 12 {
				t.Fatalf("report = %+v, %v", got, ok)
			}
			if tt.group {
				block := 28
				if tt.packetType == rtp.RtcpPtRr {
					block = 8
				}
				if bytes := binary.BigEndian.Uint32(plain[block+24:]); bytes != 9000 {
					t.Fatalf("group report bytes received = %d, want 9000", bytes)
				}
			} else if got.BytesReceived != 9000 || got.ReceiveRateBps != 800_000 {
				t.Fatalf("1:1 report = %+v", got)
			}
		})
	}
}

func TestVideoSenderStartsAtIDRAndUsesWhatsappHeaders(t *testing.T) {
	callKey := iota32()
	pipe, err := NewMediaPipeline(callKey, "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	sender := &videoSender{
		pipe:             pipe,
		stream:           rtp.NewVideoRtpStream(0x55667788, 4500),
		active:           true,
		keyframeRequired: true,
	}

	delta := []byte{0, 0, 0, 1, 0x41, 1, 2, 3}
	if packets := sender.protectAccessUnit(delta, 50*time.Millisecond); len(packets) != 0 {
		t.Fatalf("dependent frame produced %d packets before an IDR", len(packets))
	}

	idr := []byte{
		0, 0, 0, 1, 0x67, 0x42, 0, 0x1f,
		0, 0, 0, 1, 0x68, 0xce, 6, 0xe2,
		0, 0, 0, 1, 0x65, 1, 2, 3,
	}
	packets := sender.protectAccessUnit(idr, 50*time.Millisecond)
	if len(packets) != 1 {
		t.Fatalf("IDR produced %d packets, want one packed access-unit packet", len(packets))
	}
	receiver, err := NewMediaPipeline(callKey, "222222222222222:0@lid", "111111111111111:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("receiver pipe: %v", err)
	}
	var depack rtp.H264Depacketizer
	var reconstructed []byte
	for i, packet := range packets {
		header, ok := rtp.ParseRtpHeader(packet)
		if !ok {
			t.Fatalf("packet %d has no RTP header", i)
		}
		wantHeaderSize := rtp.WhatsappVideoRtpHeaderSize
		if i == 0 {
			wantHeaderSize += 4
		}
		if n, ok := rtp.RtpHeaderByteLength(packet); !ok || n != wantHeaderSize {
			t.Fatalf("packet %d header length = (%d, %v), want (%d, true)", i, n, ok, wantHeaderSize)
		}
		if header.VideoExtension == nil || header.VideoExtension.MediaFrameInfo != rtp.VideoMediaFrameInfoIDR {
			t.Fatalf("packet %d video extension = %+v", i, header.VideoExtension)
		}
		_, payload, ok := receiver.UnprotectAudio(packet)
		if !ok {
			t.Fatalf("packet %d did not unprotect", i)
		}
		for _, nalu := range depack.Depacketize(payload) {
			reconstructed = append(reconstructed, 0, 0, 0, 1)
			reconstructed = append(reconstructed, nalu...)
		}
	}
	if !bytes.Equal(reconstructed, idr) {
		t.Fatalf("reconstructed access unit = %x, want %x", reconstructed, idr)
	}
}

func TestVideoSenderRecordsWireDiagnostics(t *testing.T) {
	dir := t.TempDir()
	rec, err := diag.NewRecorder(dir)
	if err != nil {
		t.Fatalf("recorder: %v", err)
	}
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	sender := &videoSender{
		pipe: pipe, stream: rtp.NewVideoRtpStream(0x55667788, 4500),
		callID: "test-call", active: true, keyframeRequired: true, diag: rec,
	}
	idr := []byte{0, 0, 0, 1, 0x65, 1, 2, 3}
	if packets := sender.protectAccessUnit(idr, 50*time.Millisecond); len(packets) != 1 {
		t.Fatalf("IDR produced %d packets, want 1", len(packets))
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("close recorder: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "video_wire.jsonl"))
	if err != nil {
		t.Fatalf("read video wire diagnostics: %v", err)
	}
	text := string(data)
	for _, want := range []string{`"event":"access_unit"`, `"event":"packet"`, `"direction":"out"`, `"call_id":"test-call"`, `"header_hex":`, `"payload_bytes":`, `"protected_bytes":`} {
		if !strings.Contains(text, want) {
			t.Errorf("video wire diagnostics missing %s: %s", want, text)
		}
	}
	for _, forbidden := range []string{`"payload_hex":`, `"protected_hex":`, `"annexb_hex":`} {
		if strings.Contains(text, forbidden) {
			t.Errorf("video wire diagnostics exposed sensitive media in %s", text)
		}
	}
}

func TestVideoSenderGatesUpgradeUntilPeerAcceptance(t *testing.T) {
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	sender := &videoSender{pipe: pipe, stream: rtp.NewVideoRtpStream(0x55667788, 4500)}
	idr := []byte{0, 0, 0, 1, 0x65, 1, 2, 3}
	delta := []byte{0, 0, 0, 1, 0x41, 1, 2, 3}

	if packets := sender.protectAccessUnit(idr, 50*time.Millisecond); len(packets) != 0 {
		t.Fatalf("inactive sender produced %d packets", len(packets))
	}
	sender.enable(true)
	if packets := sender.protectAccessUnit(idr, 50*time.Millisecond); len(packets) != 0 {
		t.Fatalf("send-gated sender produced %d packets", len(packets))
	}
	sender.enable(false)
	if packets := sender.protectAccessUnit(delta, 50*time.Millisecond); len(packets) != 0 {
		t.Fatalf("ungated sender sent dependent frame before recovery IDR: %d packets", len(packets))
	}
	if packets := sender.protectAccessUnit(idr, 50*time.Millisecond); len(packets) == 0 {
		t.Fatal("ungated sender did not send recovery IDR")
	}
	sender.disable()
	if packets := sender.protectAccessUnit(idr, 50*time.Millisecond); len(packets) != 0 {
		t.Fatalf("disabled sender produced %d packets", len(packets))
	}
}

func TestMediaSrtcpSenderProtectsVideoReport(t *testing.T) {
	sender, err := newMediaSrtcpSender(iota32(), "111111111111111:0@lid", 0x55667788, true)
	if err != nil {
		t.Fatalf("sender: %v", err)
	}
	packet, err := sender.senderReport(rtp.RtcpSenderStats{
		PacketsSent:  3,
		OctetsSent:   400,
		RtpTimestamp: 90000,
	}, 1700000000000, nil)
	if err != nil {
		t.Fatalf("sender report: %v", err)
	}
	if kind := rtp.IsRtcpPacket(packet); !kind {
		t.Fatal("protected sender report is not classified as RTCP")
	}
	if len(packet) != 60+14 {
		t.Fatalf("protected report length = %d, want 74", len(packet))
	}
}

func TestMediaSrtcpReceiverRekeysForAnsweringDevice(t *testing.T) {
	callKey := iota32()
	const ssrc = 0x55667788
	receiver, err := newMediaSrtcpReceiver(callKey, "222222222222222:0@lid")
	if err != nil {
		t.Fatalf("receiver: %v", err)
	}
	sender, err := newMediaSrtcpSender(callKey, "222222222222222:7@lid", ssrc, true)
	if err != nil {
		t.Fatalf("sender: %v", err)
	}
	packet, err := sender.senderReport(rtp.RtcpSenderStats{PacketsSent: 1}, 1700000000000, nil)
	if err != nil {
		t.Fatalf("sender report: %v", err)
	}

	if err = receiver.rekey(callKey, "222222222222222:7@lid"); err != nil {
		t.Fatalf("rekey: %v", err)
	}
	if _, _, ok := receiver.unprotect(ssrc, packet); !ok {
		t.Fatal("rekeyed SRTCP receiver rejected answering-device report")
	}
}

func TestPeerKeyframeRequestAsksForIDRWithoutGatingDeltas(t *testing.T) {
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	asked := 0
	sender := &videoSender{
		pipe: pipe, stream: rtp.NewVideoRtpStream(0x55667788, 4500),
		active: true, keyframeRequired: true, requestIDR: func() { asked++ },
	}
	idr := []byte{0, 0, 0, 1, 0x65, 1, 2, 3}
	delta := []byte{0, 0, 0, 1, 0x41, 1, 2, 3}
	if packets := sender.protectAccessUnit(idr, 50*time.Millisecond); len(packets) == 0 {
		t.Fatal("first IDR was not sent")
	}

	sender.peerRequestedKeyframe()
	if asked != 1 {
		t.Fatalf("source asked for %d IDRs, want 1", asked)
	}
	if packets := sender.protectAccessUnit(delta, 50*time.Millisecond); len(packets) == 0 {
		t.Fatal("a peer PLI held back the delta that follows it")
	}
}

type fakeVideoChannel struct {
	buffered uint64
	sent     int
}

func (c *fakeVideoChannel) Send(packet []byte) (int, error) {
	c.sent++
	return len(packet), nil
}

func (c *fakeVideoChannel) BufferedAmount() uint64 { return c.buffered }

func TestVideoSenderDropsWholeAccessUnitsWhileTheRelayIsCongested(t *testing.T) {
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	ch := &fakeVideoChannel{}
	asked := 0
	sender := &videoSender{
		pipe: pipe, stream: rtp.NewVideoRtpStream(0x55667788, 4500), ch: ch,
		active: true, keyframeRequired: true, requestIDR: func() { asked++ },
	}
	idr := []byte{0, 0, 0, 1, 0x65, 1, 2, 3}
	delta := []byte{0, 0, 0, 1, 0x41, 1, 2, 3}
	sender.send(idr, 50*time.Millisecond)
	sender.send(delta, 50*time.Millisecond)
	if ch.sent != 2 || asked != 0 {
		t.Fatalf("uncongested: sent %d packets, asked %d IDRs; want 2 and 0", ch.sent, asked)
	}

	ch.buffered = videoCongestionBufferedBytes + 1
	sender.send(delta, 50*time.Millisecond)
	sender.send(delta, 50*time.Millisecond)
	if ch.sent != 2 {
		t.Fatalf("congested channel was handed %d more packets", ch.sent-2)
	}
	if asked != 1 {
		t.Fatalf("congestion asked for %d IDRs, want 1", asked)
	}
	sender.send(idr, 50*time.Millisecond)
	if ch.sent != 2 || asked != 2 {
		t.Fatalf("an IDR dropped to congestion: sent %d, asked %d; want 2 and 2", ch.sent, asked)
	}

	ch.buffered = 0
	sender.send(delta, 50*time.Millisecond)
	if ch.sent != 2 {
		t.Fatal("a delta went out after a congestion drop, before an IDR")
	}
	sender.send(idr, 50*time.Millisecond)
	sender.send(delta, 50*time.Millisecond)
	if ch.sent != 4 {
		t.Fatalf("after the recovery IDR sent %d packets, want 4", ch.sent)
	}
}

func TestVideoSenderWaitsForAnIDRAfterARelayReconnect(t *testing.T) {
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	asked := 0
	sender := &videoSender{
		pipe: pipe, stream: rtp.NewVideoRtpStream(0x55667788, 4500),
		active: true, requestIDR: func() { asked++ },
	}
	delta := []byte{0, 0, 0, 1, 0x41, 1, 2, 3}
	sender.relayReconnected()
	if asked != 1 {
		t.Fatalf("source asked for %d IDRs after a reconnect, want 1", asked)
	}
	if packets := sender.protectAccessUnit(delta, 50*time.Millisecond); len(packets) != 0 {
		t.Fatal("a delta went to the new relay before an IDR")
	}
}

func TestVideoSenderFollowsItsVideoWithFECOnItsOwnStream(t *testing.T) {
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	sender := &videoSender{
		pipe:             pipe,
		stream:           rtp.NewVideoRtpStream(0x55667788, 4500),
		active:           true,
		keyframeRequired: true,
		fec:              newVideoFECStream(0x0badf00d, rtp.DefaultVideoFECConfig()),
	}
	// A 40 KB keyframe: a few dozen packets, cut into spans of two interleaved groups.
	idr := append([]byte{0, 0, 0, 1, 0x67, 0x42, 0, 0x1f, 0, 0, 0, 1, 0x68, 0xce, 6, 0xe2, 0, 0, 0, 1, 0x65}, make([]byte, 40_000)...)
	packets := sender.protectAccessUnit(idr, 50*time.Millisecond)
	video, repair := 0, 0
	lastRepairSeq := uint16(0)
	for i, packet := range packets {
		header, ok := rtp.ParseRtpHeader(packet)
		if !ok {
			t.Fatalf("packet %d is not RTP", i)
		}
		switch header.PayloadType {
		case rtp.RtpPayloadTypeH264:
			video++
		case rtp.RtpPayloadTypeVideoFEC:
			repair++
			if header.Ssrc != 0x0badf00d || !header.Marker {
				t.Fatalf("repair packet %d: ssrc %#x marker %v", i, header.Ssrc, header.Marker)
			}
			if header.SequenceNumber != lastRepairSeq+1 {
				t.Fatalf("repair packet %d has sequence %d after %d", i, header.SequenceNumber, lastRepairSeq)
			}
			lastRepairSeq = header.SequenceNumber
		default:
			t.Fatalf("packet %d has payload type %d", i, header.PayloadType)
		}
	}
	if video < 16 || repair == 0 || repair*2 > video {
		t.Fatalf("%d video packets and %d repair packets", video, repair)
	}
}

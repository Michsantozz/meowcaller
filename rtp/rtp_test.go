package rtp

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

type rtpKat struct {
	Inputs struct {
		SSRC    uint32 `json:"ssrc"`
		Payload string `json:"payload"`
	} `json:"inputs"`
	Rtp struct {
		SpeechHeader16       string `json:"speechHeader16"`
		DtxHeader20          string `json:"dtxHeader20"`
		AndroidVideoHeader28 string `json:"androidVideoHeader28"`
		EstimateSpeech12     uint64 `json:"estimateSpeech12"`
		EstimateDtx1         uint64 `json:"estimateDtx1"`
		EstimatePriming2     uint64 `json:"estimatePriming2"`
	} `json:"rtp"`
	Rtcp struct {
		NowMs      uint64 `json:"nowMs"`
		RemoteSsrc uint32 `json:"remoteSsrc"`
		Stats      struct {
			PacketsSent  uint32 `json:"packetsSent"`
			OctetsSent   uint32 `json:"octetsSent"`
			RtpTimestamp uint32 `json:"rtpTimestamp"`
		} `json:"stats"`
		Compact208   string `json:"compact208"`
		Compact209   string `json:"compact209"`
		SenderReport string `json:"senderReport"`
	} `json:"rtcp"`
}

func loadKat(t *testing.T) rtpKat {
	t.Helper()
	raw, err := os.ReadFile("testdata/kats.json")
	if err != nil {
		t.Fatalf("read kats.json: %v", err)
	}
	var k rtpKat
	if err := json.Unmarshal(raw, &k); err != nil {
		t.Fatalf("parse kats.json: %v", err)
	}
	return k
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func u32ptr(v uint32) *uint32 { return &v }

// TestEncodeHeadersMatchKAT checks the 16-byte speech and 20-byte DTX header encodings.
func TestEncodeHeadersMatchKAT(t *testing.T) {
	k := loadKat(t)
	speech := RtpHeader{Marker: true, PayloadType: 120, SequenceNumber: 1, Timestamp: 0, Ssrc: k.Inputs.SSRC}
	if got := hex.EncodeToString(EncodeRtpHeader(&speech)); got != k.Rtp.SpeechHeader16 {
		t.Errorf("speechHeader16 = %s, want %s", got, k.Rtp.SpeechHeader16)
	}
	dtx := RtpHeader{Marker: false, PayloadType: 120, SequenceNumber: 2, Timestamp: 320, Ssrc: k.Inputs.SSRC, ExtensionWord: u32ptr(0x30010000)}
	if got := hex.EncodeToString(EncodeRtpHeader(&dtx)); got != k.Rtp.DtxHeader20 {
		t.Errorf("dtxHeader20 = %s, want %s", got, k.Rtp.DtxHeader20)
	}
}

// TestParseRoundTripsFixedFields encodes then parses a header and compares the fixed fields.
func TestParseRoundTripsFixedFields(t *testing.T) {
	h := RtpHeader{Marker: true, PayloadType: 120, SequenceNumber: 0x1234, Timestamp: 0xdeadbeef, Ssrc: 0x01020304}
	b := EncodeRtpHeader(&h)
	if n, ok := RtpHeaderByteLength(b); !ok || n != 16 {
		t.Errorf("RtpHeaderByteLength = (%d, %v), want (16, true)", n, ok)
	}
	got, ok := ParseRtpHeader(b)
	if !ok || got != h {
		t.Errorf("ParseRtpHeader = (%+v, %v), want (%+v, true)", got, ok, h)
	}
}

func TestVideoHeaderMatchesAndroidCapture(t *testing.T) {
	k := loadKat(t)
	header := RtpHeader{
		Marker:         true,
		PayloadType:    RtpPayloadTypeH264,
		SequenceNumber: 1,
		Timestamp:      114120,
		Ssrc:           0x49c5fb8c,
		VideoExtension: &VideoRtpExtension{
			MediaFrameInfo:    0x09,
			InitialBandwidth:  0,
			ShortOffset:       29,
			TransportSequence: 0x0c3f,
		},
	}
	if got := hex.EncodeToString(EncodeRtpHeader(&header)); got != k.Rtp.AndroidVideoHeader28 {
		t.Errorf("androidVideoHeader28 = %s, want %s", got, k.Rtp.AndroidVideoHeader28)
	}
	if n, ok := RtpHeaderByteLength(EncodeRtpHeader(&header)); !ok || n != WhatsappVideoRtpHeaderSize {
		t.Errorf("video header length = (%d, %v), want (%d, true)", n, ok, WhatsappVideoRtpHeaderSize)
	}
}

func TestVideoStreamUsesOneTimestampPerAccessUnit(t *testing.T) {
	stream := NewVideoRtpStream(0x11223344, 4500)
	first := stream.NextPacket(false, VideoMediaFrameInfoIDR)
	second := stream.NextPacket(true, VideoMediaFrameInfoIDR)
	third := stream.NextPacket(true, VideoMediaFrameInfoDelta)

	if first.Timestamp != 0 || second.Timestamp != 0 || third.Timestamp != 4500 {
		t.Errorf("timestamps = (%d, %d, %d), want (0, 0, 4500)", first.Timestamp, second.Timestamp, third.Timestamp)
	}
	if first.SequenceNumber != 1 || second.SequenceNumber != 2 || third.SequenceNumber != 3 {
		t.Errorf("sequences = (%d, %d, %d), want (1, 2, 3)", first.SequenceNumber, second.SequenceNumber, third.SequenceNumber)
	}
	if first.Marker || !second.Marker || !third.Marker {
		t.Errorf("markers = (%v, %v, %v), want (false, true, true)", first.Marker, second.Marker, third.Marker)
	}
	if first.VideoExtension == nil || second.VideoExtension == nil || third.VideoExtension == nil {
		t.Fatal("video extension missing")
	}
	if first.VideoExtension.TransportSequence != 0 ||
		second.VideoExtension.TransportSequence != 1 ||
		third.VideoExtension.TransportSequence != 2 {
		t.Errorf("transport sequences = (%d, %d, %d), want (0, 1, 2)",
			first.VideoExtension.TransportSequence,
			second.VideoExtension.TransportSequence,
			third.VideoExtension.TransportSequence)
	}
	if stream.RtpTimestamp() != 4500 {
		t.Errorf("last RTP timestamp = %d, want 4500", stream.RtpTimestamp())
	}
}

func TestVideoRtpExtensionDisplayOrientationUsesCVOReceiverRotation(t *testing.T) {
	tests := []struct {
		frameInfo uint8
		want      int
	}{
		{frameInfo: 0x20, want: 0},
		{frameInfo: 0x21, want: 1},
		{frameInfo: 0x22, want: 2},
		{frameInfo: 0x23, want: 3},
		{frameInfo: 0x33, want: 3},
		{frameInfo: 0x0b, want: 3},
	}
	for _, test := range tests {
		extension := VideoRtpExtension{MediaFrameInfo: test.frameInfo}
		if got := extension.DisplayOrientation(); got != test.want {
			t.Errorf("frame info %#02x orientation = %d, want %d", test.frameInfo, got, test.want)
		}
	}
}

func TestParseCapturedVideoOrientationWithoutTransportSequence(t *testing.T) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/2af70f9b5f88de1ab3b9ba5e9ecda8687810f498/datasheets/group-video-reactions.md#L109-L117
	packet := mustHex(t, "906100010003e77e0ba3152bdebe0002300b510000610002")
	header, ok := ParseRtpHeader(packet)
	if !ok {
		t.Fatal("captured RTP header was rejected")
	}
	if header.VideoExtension == nil {
		t.Fatal("captured orientation metadata was discarded")
	}
	if got := header.VideoExtension.DisplayOrientation(); got != 3 {
		t.Fatalf("captured display orientation = %d, want 3", got)
	}
}

func TestVideoStreamMatchesCapturedWebFrameMetadata(t *testing.T) {
	stream := NewVideoRtpStream(0x11223344, 4500)
	first := EncodeRtpHeader(ptrRtpHeader(stream.NextPacket(false, 0x08)))
	second := EncodeRtpHeader(ptrRtpHeader(stream.NextPacket(true, 0x08)))
	third := EncodeRtpHeader(ptrRtpHeader(stream.NextPacket(true, 0x20)))

	_, firstExtension, ok := RtpExtensionProfileAndData(first)
	if !ok {
		t.Fatal("first packet has no RTP extension")
	}
	_, secondExtension, ok := RtpExtensionProfileAndData(second)
	if !ok {
		t.Fatal("second packet has no RTP extension")
	}
	_, thirdExtension, ok := RtpExtensionProfileAndData(third)
	if !ok {
		t.Fatal("third packet has no RTP extension")
	}

	if got, want := hex.EncodeToString(firstExtension), "32080001510000610000910000000000"; got != want {
		t.Errorf("first extension = %s, want %s", got, want)
	}
	if got, want := hex.EncodeToString(secondExtension), "300851000061000091000100"; got != want {
		t.Errorf("second extension = %s, want %s", got, want)
	}
	if got, want := hex.EncodeToString(thirdExtension), "32200002510000610000910002000000"; got != want {
		t.Errorf("third extension = %s, want %s", got, want)
	}
}

func ptrRtpHeader(header RtpHeader) *RtpHeader {
	return &header
}

// TestEstimateWireBytesMatchKAT checks the on-wire size estimator for speech/DTX/priming.
func TestEstimateWireBytesMatchKAT(t *testing.T) {
	k := loadKat(t)
	payload := mustHex(t, k.Inputs.Payload)
	if got := EstimateSrtpRtpWireBytes(payload); uint64(got) != k.Rtp.EstimateSpeech12 {
		t.Errorf("estimateSpeech12 = %d, want %d", got, k.Rtp.EstimateSpeech12)
	}
	if got := EstimateSrtpRtpWireBytes([]byte{0x10}); uint64(got) != k.Rtp.EstimateDtx1 {
		t.Errorf("estimateDtx1 = %d, want %d", got, k.Rtp.EstimateDtx1)
	}
	if got := EstimateSrtpRtpWireBytes(OpusPrimingFrame2[:]); uint64(got) != k.Rtp.EstimatePriming2 {
		t.Errorf("estimatePriming2 = %d, want %d", got, k.Rtp.EstimatePriming2)
	}
}

// TestClassifiers exercises the DTX/priming/mlow/payload-type classifiers.
func TestClassifiers(t *testing.T) {
	if !IsOpusDtxPayload([]byte{0x10}) || !IsOpusDtxPayload([]byte{0x90}) || IsOpusDtxPayload(nil) {
		t.Error("dtx classification wrong")
	}
	if !IsOpusPrimingPayload(OpusPrimingFrame1[:]) || !IsOpusPrimingPayload(OpusPrimingFrame2[:]) || IsOpusPrimingPayload([]byte{0x12, 0x36}) {
		t.Error("priming classification wrong")
	}
	if !IsOpusMlowSpeechPayload(bytes.Repeat([]byte{0x48}, 20)) || IsOpusMlowSpeechPayload(bytes.Repeat([]byte{0x48}, 4)) {
		t.Error("mlow speech classification wrong")
	}
	if !IsWhatsappOpusRtpPayload(120) || !IsWhatsappOpusRtpPayload(121) || IsWhatsappOpusRtpPayload(96) {
		t.Error("payload-type classification wrong")
	}
}

// TestStreamSequenceAndMarker exercises the sequencer's seq/timestamp/marker latch.
func TestStreamSequenceAndMarker(t *testing.T) {
	s := NewRtpStream(0xabcd, 320, false)
	p0 := s.NextPacket(OpusPrimingFrame2[:], false)
	if p0.SequenceNumber != 1 || p0.Timestamp != 0 || p0.Marker {
		t.Errorf("p0 = (%d, %d, %v), want (1, 0, false)", p0.SequenceNumber, p0.Timestamp, p0.Marker)
	}
	d1 := s.NextPacket([]byte{0x10}, false)
	if d1.SequenceNumber != 2 || d1.Timestamp != 320 || d1.Marker {
		t.Errorf("d1 = (%d, %d, %v), want (2, 320, false)", d1.SequenceNumber, d1.Timestamp, d1.Marker)
	}
	if d1.ExtensionWord == nil || *d1.ExtensionWord != WhatsappRtpExtensionDtxWord {
		t.Errorf("d1 extension word = %v, want %#x", d1.ExtensionWord, WhatsappRtpExtensionDtxWord)
	}
	sp := s.NextPacket(bytes.Repeat([]byte{0x48}, 40), false)
	if sp.SequenceNumber != 3 || sp.Timestamp != 640 || !sp.Marker {
		t.Errorf("sp = (%d, %d, %v), want (3, 640, true)", sp.SequenceNumber, sp.Timestamp, sp.Marker)
	}
	sp2 := s.NextPacket(bytes.Repeat([]byte{0x48}, 40), false)
	if sp2.Marker {
		t.Error("second speech frame must not latch the marker")
	}
}

// TestCompactReportsMatchKAT checks the 208/209 compact RTCP reports.
func TestCompactReportsMatchKAT(t *testing.T) {
	k := loadKat(t)
	r208 := BuildCompactRtcp208(k.Inputs.SSRC, k.Rtcp.RemoteSsrc)
	if got := hex.EncodeToString(r208[:]); got != k.Rtcp.Compact208 {
		t.Errorf("compact208 = %s, want %s", got, k.Rtcp.Compact208)
	}
	r209 := BuildCompactRtcp209(k.Inputs.SSRC)
	if got := hex.EncodeToString(r209[:]); got != k.Rtcp.Compact209 {
		t.Errorf("compact209 = %s, want %s", got, k.Rtcp.Compact209)
	}
}

// TestSenderReportMatchesKAT checks the 28-byte Sender Report.
func TestSenderReportMatchesKAT(t *testing.T) {
	k := loadKat(t)
	stats := RtcpSenderStats{PacketsSent: k.Rtcp.Stats.PacketsSent, OctetsSent: k.Rtcp.Stats.OctetsSent, RtpTimestamp: k.Rtcp.Stats.RtpTimestamp}
	sr := BuildSenderReport(k.Inputs.SSRC, &stats, k.Rtcp.NowMs)
	if got := hex.EncodeToString(sr[:]); got != k.Rtcp.SenderReport {
		t.Errorf("senderReport = %s, want %s", got, k.Rtcp.SenderReport)
	}
}

func TestWhatsappVideoSenderReportCarriesProfileAndSdes(t *testing.T) {
	cname := BuildWhatsappRtcpCname([12]byte{0, 1, 2, 3, 4, 5, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb})
	if string(cname[:]) != "66778@pj899aab.org" {
		t.Fatalf("cname = %q", cname)
	}
	stats := RtcpSenderStats{PacketsSent: 3, OctetsSent: 400, RtpTimestamp: 90000}
	compound := BuildSenderReportWithSdes(0x11112222, &stats, 1700000000000, &cname, true)
	if len(compound) != 60 {
		t.Fatalf("compound length = %d, want 60", len(compound))
	}
	if compound[0] != 0x90 || compound[1] != RtcpPtSr {
		t.Errorf("video SR header = %x, want 90c8", compound[:2])
	}
	if compound[28] != 0x91 || compound[29] != RtcpPtSdes {
		t.Errorf("video SDES header = %x, want 91ca", compound[28:30])
	}
}

func TestWhatsappSenderReportCarriesReceptionState(t *testing.T) {
	cname := BuildWhatsappRtcpCname([12]byte{0, 1, 2, 3, 4, 5, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb})
	stats := RtcpSenderStats{PacketsSent: 3, OctetsSent: 400, RtpTimestamp: 90000}
	report := &RtcpReceptionReport{
		Ssrc: 0x33334444, FractionLost: 5, CumulativeLost: -2,
		ExtendedHighestSequence: 91, Jitter: 7,
		LastSenderReport: 8, DelaySinceLastSenderReport: 9,
	}
	compound := BuildSenderReportWithSdesAndReception(0x11112222, &stats, 1700000000000, &cname, report, true)
	if len(compound) != 108 {
		t.Fatalf("compound length = %d, want 108", len(compound))
	}
	if got := compound[:4]; !bytes.Equal(got, []byte{0x91, RtcpPtSr, 0, 18}) {
		t.Fatalf("SR header = %x, want 91c80012", got)
	}
	if got := binary.BigEndian.Uint32(compound[28:32]); got != report.Ssrc {
		t.Fatalf("reported SSRC = %#x, want %#x", got, report.Ssrc)
	}
	if !bytes.Equal(compound[52:76], make([]byte, 24)) {
		t.Fatalf("WhatsApp report extension is not zero-filled: %x", compound[52:76])
	}
	if got := compound[76:80]; !bytes.Equal(got, []byte{0x91, RtcpPtSdes, 0, 7}) {
		t.Fatalf("SDES header = %x, want 91ca0007", got)
	}
}

func TestGroupSenderReportMatchesAuthenticatedCapturePlaintext(t *testing.T) {
	captured := mustHex(t, "81c8000e59754a60ee0e4948176163a50007d6ca000001310000bbe266fde7f100000000000000310000000000000000000000000000019000004650")
	var sender [28]byte
	copy(sender[:], captured[:28])
	report := &RtcpReceptionReport{
		Ssrc:                    0x66fde7f1,
		ExtendedHighestSequence: 0x31,
	}
	var extension RTCPGroupReportExtension
	copy(extension[:], captured[52:60])

	got := buildGroupSenderReportFromSenderSection(sender, report, extension)
	if !bytes.Equal(got, captured) {
		t.Fatalf("group sender report = %x, want authenticated capture %x", got, captured)
	}
}

func TestGroupSenderReportTreatsNilStatsAsZero(t *testing.T) {
	report := &RtcpReceptionReport{Ssrc: 0x66fde7f1}

	got := BuildGroupSenderReport(0x59754a60, nil, 0, report, RTCPGroupReportExtension{})

	if len(got) != 60 {
		t.Fatalf("group sender report length = %d, want 60", len(got))
	}
	if packets := binary.BigEndian.Uint32(got[20:24]); packets != 0 {
		t.Fatalf("group sender report packets = %d, want 0", packets)
	}
	if octets := binary.BigEndian.Uint32(got[24:28]); octets != 0 {
		t.Fatalf("group sender report octets = %d, want 0", octets)
	}
}

func TestRtcpReceptionStatsTrackLossWrapAndSenderReport(t *testing.T) {
	var reception RtcpReceptionStats
	reception.Observe(0x12345678, 65534, 90000, 1000, 90000)
	reception.Observe(0x12345678, 65535, 95400, 1060, 90000)
	reception.Observe(0x12345678, 1, 106200, 1180, 90000)
	reception.ObserveSenderReport(0x12345678, 0x11223344, 0x55667788, 1200)
	report := reception.Report(1700)
	if report == nil {
		t.Fatal("missing reception report")
	}
	if report.ExtendedHighestSequence != 0x00010001 || report.CumulativeLost != 1 {
		t.Fatalf("sequence/loss = (%#x, %d), want (0x10001, 1)", report.ExtendedHighestSequence, report.CumulativeLost)
	}
	if report.LastSenderReport != 0x33445566 || report.DelaySinceLastSenderReport != 32768 {
		t.Fatalf("LSR/DLSR = (%#x, %d), want (0x33445566, 32768)", report.LastSenderReport, report.DelaySinceLastSenderReport)
	}
}

func TestParseSenderReportTiming(t *testing.T) {
	stats := RtcpSenderStats{}
	sr := BuildSenderReport(0x12345678, &stats, 1700000000123)
	ssrc, sec, frac, ok := ParseSenderReportTiming(sr[:])
	if !ok || ssrc != 0x12345678 || sec == 0 || frac == 0 {
		t.Fatalf("timing = (%#x, %#x, %#x, %v)", ssrc, sec, frac, ok)
	}
}

func TestRtcpRequestsVideoKeyframe(t *testing.T) {
	const localVideo = 0x55556666
	pli := []byte{0x91, RtcpPtPsfb, 0, 2, 0x11, 0x11, 0x22, 0x22, 0x55, 0x55, 0x66, 0x66}
	if !RtcpRequestsKeyframe(pli, localVideo) {
		t.Fatal("PLI for local video SSRC was not recognized")
	}
	if RtcpRequestsKeyframe(pli, 0x99990000) {
		t.Fatal("PLI for another SSRC was accepted")
	}
}

func TestBuildPictureLossIndication(t *testing.T) {
	got := BuildPictureLossIndication(0x11112222, 0x55556666, true)
	want := [12]byte{0x91, RtcpPtPsfb, 0, 2, 0x11, 0x11, 0x22, 0x22, 0x55, 0x55, 0x66, 0x66}
	if got != want {
		t.Fatalf("PLI = %x, want %x", got, want)
	}
	if !RtcpRequestsKeyframe(got[:], 0x55556666) {
		t.Fatal("built PLI does not request its media SSRC")
	}
}

// TestRtcpClassification checks the RTCP/RTP discriminator.
func TestRtcpClassification(t *testing.T) {
	k := loadKat(t)
	sr := mustHex(t, k.Rtcp.SenderReport)
	if !IsRtcpPacket(sr) {
		t.Error("sender report not classified as RTCP")
	}
	if pt, ok := RtcpPayloadType(sr); !ok || pt != 200 {
		t.Errorf("rtcp PT = (%d, %v), want (200, true)", pt, ok)
	}
	rtpHdr := mustHex(t, k.Rtp.SpeechHeader16)
	padded := make([]byte, 40)
	copy(padded, rtpHdr)
	if IsRtcpPacket(padded) {
		t.Error("RTP speech header must not classify as RTCP")
	}
	video := make([]byte, 28+20)
	video[0], video[1] = 0x90, 0xe1
	if IsRtcpPacket(video) {
		t.Error("marker-set H.264 RTP must not classify as RTCP")
	}
}

// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1045-L1090
func TestParseWhatsappMediaTimeOffsetReadsElementSixAlone(t *testing.T) {
	header := func(extension []byte) []byte {
		packet := []byte{0x90, RtpPayloadTypeH264, 0, 1, 0, 0, 0x2a, 0xf8, 0, 0, 0, 1}
		packet = binary.BigEndian.AppendUint16(packet, WhatsappRtpExtensionProfile)
		packet = binary.BigEndian.AppendUint16(packet, uint16(len(extension)/4))
		return append(packet, extension...)
	}
	for _, c := range []struct {
		name      string
		extension []byte
		want      int16
		ok        bool
	}{
		{"only the offset, after padding, negative", []byte{0x00, 0x61, 0xff, 0x9c}, -100, true},
		{"behind the frame info, with none of the other elements", []byte{0x30, 0x08, 0x61, 0x00, 0x4f, 0, 0, 0}, 79, true},
		{"no offset", []byte{0x30, 0x08, 0, 0}, 0, false},
		{"truncated: the value runs past the block", []byte{0x00, 0x00, 0x61, 0x00}, 0, false},
	} {
		if got, ok := ParseWhatsappMediaTimeOffset(header(c.extension)); got != c.want || ok != c.ok {
			t.Errorf("%s: (%d, %v), want (%d, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
	plain := header(nil)
	plain[0] = 0x80
	if _, ok := ParseWhatsappMediaTimeOffset(plain[:12]); ok {
		t.Error("an offset read from a packet without an extension")
	}
}

// videoHeaderWithPiggyback is a video header as WhatsApp's sender writes it when the packet carries
// an audio packet: the four elements the Android capture has, with the audio piggyback element
// (id 7, two bytes) among them.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1189-L1215
func videoHeaderWithPiggyback(offset uint16, padded bool) []byte {
	first := byte(0x90)
	if padded {
		first = 0xb0
	}
	header := []byte{first, 0xe1, 0, 7, 0, 0x02, 0x2e, 0xa2, 0x9b, 0x19, 0x59, 0xf0, 0xde, 0xbe, 0, 4}
	return append(header, 0x30, 0x01, 0x51, 0, 0, 0x61, 0, 0x24, 0x71, byte(offset>>8), byte(offset), 0x91, 0x0a, 0x6a, 0, 0)
}

// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1217-L1233
func TestParseWhatsappAudioPiggybackOffsetReadsTheElementAmongTheVideoElements(t *testing.T) {
	if got, ok := ParseWhatsappAudioPiggybackOffset(videoHeaderWithPiggyback(321, false)); got != 321 || !ok {
		t.Fatalf("offset = (%d, %v), want (321, true)", got, ok)
	}
	// A captured video header with no audio in it says so.
	if got, ok := ParseWhatsappAudioPiggybackOffset(mustHex(t, loadKat(t).Rtp.AndroidVideoHeader28)); ok {
		t.Fatalf("offset %d read from a captured video header with no audio piggyback", got)
	}
}

// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1235-L1260
func TestParseWhatsappAudioPiggybackOffsetBelievesOnlyAWellFormedElement(t *testing.T) {
	// RFC 8285's own profile is read the same way.
	rfc := videoHeaderWithPiggyback(40, false)
	binary.BigEndian.PutUint16(rfc[12:14], RFC8285OneByteExtensionProfile)
	if got, ok := ParseWhatsappAudioPiggybackOffset(rfc); got != 40 || !ok {
		t.Errorf("RFC 8285 profile: (%d, %v), want (40, true)", got, ok)
	}

	for _, c := range []struct {
		name   string
		mutate func([]byte) []byte
	}{
		// Any other profile is someone else's extension.
		{"another profile", func(h []byte) []byte {
			binary.BigEndian.PutUint16(h[12:14], 0x1000)
			return h
		}},
		// Id 7 with a length other than two bytes is not the piggyback element.
		{"id 7 of the wrong length", func(h []byte) []byte {
			h[24] = 0x72
			return h
		}},
		// The reserved id 15 ends the element list before the piggyback element is reached.
		{"reserved id 15 first", func(h []byte) []byte {
			h[21] = 0xf0
			return h
		}},
		// The element's value runs past the extension block.
		{"truncated element", func(h []byte) []byte {
			h = append(h[:14:14], 0, 1)
			return append(h, 0, 0, 0x71, 0)
		}},
		// The header is cut short inside the extension block.
		{"header cut short", func(h []byte) []byte { return h[:24] }},
	} {
		header := c.mutate(videoHeaderWithPiggyback(40, false))
		if got, ok := ParseWhatsappAudioPiggybackOffset(header); ok {
			t.Errorf("%s: offset %d believed", c.name, got)
		}
	}

	// No extension at all.
	if got, ok := ParseWhatsappAudioPiggybackOffset([]byte{0x80, 0xe1, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}); ok {
		t.Errorf("offset %d read from a packet with no extension", got)
	}
}

// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1262-L1286
func TestSplitWhatsappAudioPiggybackSplitsTheAudioOffTheMediaItRodeWith(t *testing.T) {
	media := []byte{0x41, 1, 2, 3, 4}
	audio := []byte{0x80, 0xfa, 0, 9, 0, 0, 0x21, 0xc0, 0x12, 0x34, 0x56, 0x78, 0x50, 7, 7}
	payload := append(bytes.Clone(media), audio...)
	gotMedia, gotAudio, ok := SplitWhatsappAudioPiggyback(videoHeaderWithPiggyback(5, false), payload)
	if !ok || !bytes.Equal(gotAudio, audio) {
		t.Fatalf("audio = (%x, %v), want (%x, true)", gotAudio, ok, audio)
	}
	if !bytes.Equal(gotMedia, media) {
		t.Fatalf("media = %x, want only the media %x", gotMedia, media)
	}
	if cap(gotMedia) != len(gotMedia) {
		t.Fatal("the media part can grow into the audio behind it")
	}

	// An offset that leaves nothing behind it, or none at all, splits nothing.
	for _, offset := range []uint16{0, 20, 21} {
		payload := append(bytes.Clone(media), audio...)
		gotMedia, gotAudio, ok := SplitWhatsappAudioPiggyback(videoHeaderWithPiggyback(offset, false), payload)
		if ok || gotAudio != nil || !bytes.Equal(gotMedia, payload) {
			t.Errorf("offset %d: (%x, %x, %v), want the payload whole and no audio", offset, gotMedia, gotAudio, ok)
		}
	}
}

// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1303-L1318
func TestSplitWhatsappAudioPiggybackStripsPaddingFromTheMediaPart(t *testing.T) {
	// P set: the sender's stack strips the count in the last byte of the media part, which precedes
	// the audio rather than ending the packet.
	audio := []byte{0x80, 0xfa, 0, 9, 0, 0, 0x21, 0xc0, 0x12, 0x34, 0x56, 0x78, 0x50}
	payload := append([]byte{0x41, 1, 2, 3, 0, 0, 3}, audio...)
	media, gotAudio, ok := SplitWhatsappAudioPiggyback(videoHeaderWithPiggyback(7, true), payload)
	if !ok || !bytes.Equal(gotAudio, audio) {
		t.Fatalf("audio = (%x, %v), want (%x, true)", gotAudio, ok, audio)
	}
	if want := []byte{0x41, 1, 2, 3}; !bytes.Equal(media, want) {
		t.Fatalf("media = %x, want %x", media, want)
	}
}

// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1320-L1350
func TestPlainRtpPayloadSkipsTheHeaderExtensionAndPadding(t *testing.T) {
	// The 16-byte speech header: fixed header plus an empty 0xdebe block.
	packet := []byte{0x90, RtpPayloadTypeOpus, 0, 9, 0, 0, 0x03, 0xc0, 0x12, 0x34, 0x56, 0x78, 0xde, 0xbe, 0, 0}
	if len(packet) != WhatsappRtpHeaderSize {
		t.Fatalf("speech header is %d bytes", len(packet))
	}
	packet = append(packet, 0x50, 1, 2)
	if got, ok := PlainRtpPayload(packet); !ok || !bytes.Equal(got, []byte{0x50, 1, 2}) {
		t.Fatalf("payload = (%x, %v), want (500102, true)", got, ok)
	}

	packet[0] |= 0x20
	packet = append(packet, 0, 2)
	if got, ok := PlainRtpPayload(packet); !ok || !bytes.Equal(got, []byte{0x50, 1, 2}) {
		t.Fatalf("padded payload = (%x, %v), want (500102, true)", got, ok)
	}

	headerOnly := bytes.Clone(packet[:WhatsappRtpHeaderSize])
	headerOnly[0] &^= 0x20
	if got, ok := PlainRtpPayload(headerOnly); ok {
		t.Fatalf("payload %x read from a header with nothing behind it", got)
	}
}

// A native Opus stream sends no start-of-speech marker, before or after DTX, and classifies its
// frames by libopus's rule: a two-byte packet is DTX and carries the DTX extension word. The
// timestamp step is the MLow one.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L1410-L1418
func TestNativeOpusStreamSendsNoSpeechMarker(t *testing.T) {
	s := NewRtpStream(0xabcd, 960, false)
	s.SetMlowProfile(false)

	sp := s.NextPacket(bytes.Repeat([]byte{0x58}, 80), false)
	if sp.SequenceNumber != 1 || sp.Timestamp != 0 || sp.Marker || sp.ExtensionWord != nil {
		t.Fatalf("first speech = (%d, %d, %v, %v), want (1, 0, false, nil)", sp.SequenceNumber, sp.Timestamp, sp.Marker, sp.ExtensionWord)
	}
	dtx := s.NextPacket([]byte{0x58, 0x01}, false)
	if dtx.SequenceNumber != 2 || dtx.Timestamp != 960 || dtx.Marker {
		t.Fatalf("dtx = (%d, %d, %v), want (2, 960, false)", dtx.SequenceNumber, dtx.Timestamp, dtx.Marker)
	}
	if dtx.ExtensionWord == nil || *dtx.ExtensionWord != WhatsappRtpExtensionDtxWord {
		t.Fatalf("two-byte native Opus DTX extension word = %v, want %#x", dtx.ExtensionWord, WhatsappRtpExtensionDtxWord)
	}
	resumed := s.NextPacket(bytes.Repeat([]byte{0x58}, 80), false)
	if resumed.SequenceNumber != 3 || resumed.Timestamp != 1920 || resumed.Marker {
		t.Fatalf("speech after DTX = (%d, %d, %v), want (3, 1920, false)", resumed.SequenceNumber, resumed.Timestamp, resumed.Marker)
	}
	if explicit := s.NextPacket(bytes.Repeat([]byte{0x58}, 80), true); !explicit.Marker {
		t.Fatal("a marker the caller asks for was dropped on native Opus")
	}
}

// The MLow profile keeps its own rules: a two-byte frame that is not one of MLow's DTX shapes
// is speech and latches the marker. Moving the stream to native Opus mid-call changes neither
// the payload type, the sequence nor the timestamp step.
func TestStreamProfileSwitchKeepsHeaderContinuity(t *testing.T) {
	s := NewRtpStream(0xabcd, 960, false)
	first := s.NextPacket([]byte{0x58, 0x01}, false)
	if !first.Marker || first.ExtensionWord != nil {
		t.Fatalf("MLow two-byte speech = (marker %v, ext %v), want (true, nil)", first.Marker, first.ExtensionWord)
	}

	s.SetMlowProfile(false)
	next := s.NextPacket([]byte{0x58, 0x01}, false)
	if next.PayloadType != first.PayloadType || next.SequenceNumber != first.SequenceNumber+1 || next.Timestamp != first.Timestamp+960 {
		t.Fatalf("after the switch = (pt %d, seq %d, ts %d), want (pt %d, seq %d, ts %d)",
			next.PayloadType, next.SequenceNumber, next.Timestamp, first.PayloadType, first.SequenceNumber+1, first.Timestamp+960)
	}
	if next.Marker || next.ExtensionWord == nil {
		t.Fatalf("native Opus two-byte frame = (marker %v, ext %v), want DTX without a marker", next.Marker, next.ExtensionWord)
	}
}

// libopus's DTX rule: every packet of one or two bytes, plus the short comfort-noise shapes.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/rtp.rs#L135-L150
func TestIsNativeOpusDtxPayload(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		want    bool
	}{
		{"empty", nil, false},
		{"one byte", []byte{0x78}, true},
		{"two bytes", []byte{0x58, 0x01}, true},
		{"three bytes of speech", []byte{0x78, 1, 2}, false},
		{"0x08 shape at 15 bytes", append([]byte{0x08}, make([]byte, 14)...), true},
		{"0x08 shape at 16 bytes", append([]byte{0x08}, make([]byte, 15)...), false},
		{"0x0a shape", append([]byte{0x0a}, make([]byte, 9)...), true},
		{"0x30 shape at 6 bytes", []byte{0x30, 1, 2, 3, 4, 5}, true},
		{"0x30 shape at 7 bytes", []byte{0x30, 1, 2, 3, 4, 5, 6}, false},
		{"speech", bytes.Repeat([]byte{0x58}, 80), false},
	}
	for _, tc := range cases {
		if got := IsNativeOpusDtxPayload(tc.payload); got != tc.want {
			t.Errorf("%s: IsNativeOpusDtxPayload(%x) = %v, want %v", tc.name, tc.payload, got, tc.want)
		}
	}
	if IsOpusDtxPayload([]byte{0x58, 0x01}) {
		t.Error("the MLow rule now reads a two-byte frame as DTX; the MLow profile must not change")
	}
}

// Native Opus has payload type 120 only; MLow's RED type is audio only on the MLow profile.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/audio_format.rs#L156-L161
func TestAcceptsAudioPayloadType(t *testing.T) {
	cases := []struct {
		payloadType uint8
		mlow, opus  bool
	}{
		{RtpPayloadTypeOpus, true, true},
		{RtpPayloadTypeMlowRed, true, false},
		{122, false, false},
		{111, false, false},
		{RtpPayloadTypeH264, false, false},
	}
	for _, tc := range cases {
		if got := AcceptsAudioPayloadType(tc.payloadType, false); got != tc.mlow {
			t.Errorf("PT %d on MLow = %v, want %v", tc.payloadType, got, tc.mlow)
		}
		if got := AcceptsAudioPayloadType(tc.payloadType, true); got != tc.opus {
			t.Errorf("PT %d on native Opus = %v, want %v", tc.payloadType, got, tc.opus)
		}
	}
}

package meowcaller

import (
	"math"
	"reflect"
	"testing"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"github.com/purpshell/meowcaller/mlow"
	"github.com/purpshell/meowcaller/rtp"
	"github.com/purpshell/meowcaller/signaling"
	"github.com/rs/zerolog"
)

// codecTestTone is frame n of a continuous 440 Hz tone at half scale, 16 kHz mono.
func codecTestTone(n int) []float32 {
	pcm := make([]float32, FrameSamples)
	for i := range pcm {
		at := float64(n*FrameSamples+i) / SampleRate
		pcm[i] = float32(0.5 * math.Sin(2*math.Pi*440*at))
	}
	return pcm
}

// An Opus frame survives the encoder and decoder at WhatsApp's operating point: every packet
// fits libopus's limit, every decode is one 60 ms frame, and the tone comes back with its
// energy once the codec has settled.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/audio.rs#L71-L162
func TestOpusRoundTripAt16kHz(t *testing.T) {
	enc, err := newOpusEncoder()
	if err != nil {
		t.Fatalf("new opus encoder: %v", err)
	}
	dec, err := newOpusDecoder(zerolog.Nop())
	if err != nil {
		t.Fatalf("new opus decoder: %v", err)
	}
	const warmup = 5
	var energy float64
	var counted int
	for n := 0; n < 50; n++ {
		packet, err := enc.Encode(codecTestTone(n))
		if err != nil {
			t.Fatalf("encode frame %d: %v", n, err)
		}
		if len(packet) < 1 || len(packet) > opusMaxPacketBytes {
			t.Fatalf("frame %d packet is %d bytes, want 1..%d", n, len(packet), opusMaxPacketBytes)
		}
		pcm := dec.Decode(packet)
		if len(pcm) != FrameSamples {
			t.Fatalf("frame %d decoded to %d samples, want %d", n, len(pcm), FrameSamples)
		}
		if n < warmup {
			continue
		}
		for _, s := range pcm {
			energy += float64(s) * float64(s)
		}
		counted += len(pcm)
	}
	// A half-scale sine has an RMS of about 0.35; a lossy codec at 24 kbit/s keeps most of it.
	if rms := math.Sqrt(energy / float64(counted)); rms < 0.1 {
		t.Fatalf("decoded tone RMS = %.3f, want at least 0.1", rms)
	}
	stats := dec.Stats()
	if stats.Malformed != 0 || stats.Active == 0 {
		t.Fatalf("decoder stats = %+v, want active frames and none malformed", stats)
	}
}

// The encoder takes exactly one 60 ms frame, and sanitizes samples a real-time source can hand
// it instead of failing on them.
func TestOpusEncoderFrameContract(t *testing.T) {
	enc, err := newOpusEncoder()
	if err != nil {
		t.Fatalf("new opus encoder: %v", err)
	}
	if _, err = enc.Encode(make([]float32, FrameSamples/3)); err == nil {
		t.Fatal("a 20 ms frame was accepted by the 60 ms encoder")
	}
	wild := codecTestTone(0)
	wild[0], wild[1], wild[2] = float32(math.NaN()), 7, -7
	if _, err = enc.Encode(wild); err != nil {
		t.Fatalf("a frame with NaN and out-of-range samples failed: %v", err)
	}
}

// With DTX on, sustained silence turns into libopus's one- or two-byte DTX packets, the ones
// the native Opus RTP rules carry with the DTX extension word.
func TestOpusEncoderEntersDTXOnSilence(t *testing.T) {
	enc, err := newOpusEncoder()
	if err != nil {
		t.Fatalf("new opus encoder: %v", err)
	}
	silence := make([]float32, FrameSamples)
	for n := 0; n < 50; n++ {
		packet, err := enc.Encode(silence)
		if err != nil {
			t.Fatalf("encode silent frame %d: %v", n, err)
		}
		if len(packet) <= 2 {
			if !rtp.IsNativeOpusDtxPayload(packet) {
				t.Fatalf("DTX packet %x is not native Opus DTX", packet)
			}
			return
		}
	}
	t.Fatal("50 silent frames (3 s) produced no DTX packet")
}

// An empty or unreadable payload becomes one 60 ms slot of silence, so the playout keeps its
// timing, and is counted.
func TestOpusDecoderTurnsBadPayloadsIntoSilence(t *testing.T) {
	dec, err := newOpusDecoder(zerolog.Nop())
	if err != nil {
		t.Fatalf("new opus decoder: %v", err)
	}
	if pcm := dec.Decode(nil); len(pcm) != FrameSamples {
		t.Fatalf("empty payload decoded to %d samples, want %d", len(pcm), FrameSamples)
	}
	// A code-3 packet whose frame count byte is missing.
	if pcm := dec.Decode([]byte{0x5b}); len(pcm) != FrameSamples {
		t.Fatalf("malformed payload decoded to %d samples, want %d", len(pcm), FrameSamples)
	}
	if stats := dec.Stats(); stats.Malformed != 1 {
		t.Fatalf("malformed count = %d, want 1", stats.Malformed)
	}
}

func TestAudioCodecBuildsTheMatchingEncoderAndDecoder(t *testing.T) {
	log := zerolog.Nop()
	if dec, ok := newAudioDecoder(AudioCodecOpus, log).(*opusDecoder); !ok || dec == nil {
		t.Fatalf("opus decoder = %T, want *opusDecoder", newAudioDecoder(AudioCodecOpus, log))
	}
	if _, ok := newAudioDecoder(AudioCodecMlow, log).(*mlow.MlowDecoder); !ok {
		t.Fatalf("mlow decoder = %T, want *mlow.MlowDecoder", newAudioDecoder(AudioCodecMlow, log))
	}
	opusEnc, err := newAudioEncoder(AudioCodecOpus, log)
	if _, ok := opusEnc.(*opusEncoder); err != nil || !ok {
		t.Fatalf("opus encoder = (%T, %v), want *opusEncoder", opusEnc, err)
	}
	mlowEnc, err := newAudioEncoder(AudioCodecMlow, log)
	if _, ok := mlowEnc.(*mlow.MlowEncoder); err != nil || !ok {
		t.Fatalf("mlow encoder = (%T, %v), want *mlow.MlowEncoder", mlowEnc, err)
	}
}

// On native Opus, MLow's RED payload type is not audio; on MLow it still is.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/audio_format.rs#L156-L161
func TestClassifyCallMediaPayloadPerCodec(t *testing.T) {
	red := rtp.RtpHeader{PayloadType: rtp.RtpPayloadTypeMlowRed}
	if got := classifyCallMediaPayload(red, AudioCodecMlow); got != classifyMediaPayload(red) {
		t.Fatalf("PT 121 on MLow = %v, want the codec-blind %v", got, classifyMediaPayload(red))
	}
	if got := classifyCallMediaPayload(red, AudioCodecOpus); got != mediaPayloadUnknown {
		t.Fatalf("PT 121 on native Opus = %v, want unknown", got)
	}
	opus := rtp.RtpHeader{PayloadType: rtp.RtpPayloadTypeOpus}
	if got := classifyCallMediaPayload(opus, AudioCodecOpus); got != mediaPayloadAudio {
		t.Fatalf("PT 120 on native Opus = %v, want audio", got)
	}
}

// receiverDecoders returns the decoder of every participant the registry tracks.
func receiverDecoders(r *participantReceiveRegistry) []participantAudioDecoder {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []participantAudioDecoder
	for _, receiver := range r.byDeviceID {
		receiver.mu.Lock()
		out = append(out, receiver.decoder)
		receiver.mu.Unlock()
	}
	return out
}

// A mid-call switch drops the frame encoded before it, keeps the stream's header continuity,
// moves the send rules to native Opus, and gives every participant a fresh Opus decoder.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/engine.rs#L2853-L2900
func TestCallAudioCodecSwitchDropsTheQueuedFrameAndKeepsTheStream(t *testing.T) {
	callKey := iota32()
	self := mediaTestJID("111111111111111", 14)
	peer := mediaTestJID("222222222222222", 0)
	codec, err := newCallAudioCodec(AudioCodecMlow, zerolog.Nop())
	if err != nil {
		t.Fatalf("new call audio codec: %v", err)
	}
	registry, err := newParticipantReceiveRegistry("CID", callKey, self.String(), peer.String(), codec.newDecoder)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	const selfSSRC = 0x10203040
	tx, err := NewMediaPipeline(callKey, self.String(), peer.String(), selfSSRC, FrameSamples)
	if err != nil {
		t.Fatalf("send pipeline: %v", err)
	}
	remote, err := NewMediaPipeline(callKey, peer.String(), self.String(), selfSSRC, FrameSamples)
	if err != nil {
		t.Fatalf("remote pipeline: %v", err)
	}
	codec.bind(tx, registry)
	if got := registry.AudioCodec(); got != AudioCodecMlow {
		t.Fatalf("registry codec after an MLow bind = %v, want mlow", got)
	}

	queued, _, queuedGeneration, err := codec.encodeAndProtect(codecTestTone(0))
	if err != nil {
		t.Fatalf("encode MLow frame: %v", err)
	}
	queuedHeader, _, ok := remote.UnprotectAudio(queued)
	if !ok {
		t.Fatal("MLow packet did not authenticate")
	}

	switched, err := codec.switchTo(AudioCodecOpus)
	if err != nil || !switched {
		t.Fatalf("switch to opus = (%v, %v), want (true, nil)", switched, err)
	}
	if codec.sendable(queuedGeneration) {
		t.Fatal("an MLow packet encoded before the switch may still go out")
	}

	packet, payloadBytes, generation, err := codec.encodeAndProtect(codecTestTone(1))
	if err != nil {
		t.Fatalf("encode opus frame: %v", err)
	}
	if !codec.sendable(generation) {
		t.Fatal("the first Opus packet is not sendable")
	}
	header, payload, ok := remote.UnprotectAudio(packet)
	if !ok {
		t.Fatal("Opus packet did not authenticate")
	}
	if header.PayloadType != rtp.RtpPayloadTypeOpus ||
		header.SequenceNumber != queuedHeader.SequenceNumber+1 ||
		header.Timestamp != queuedHeader.Timestamp+FrameSamples {
		t.Fatalf("after the switch = (pt %d, seq %d, ts %d), want (pt %d, seq %d, ts %d)",
			header.PayloadType, header.SequenceNumber, header.Timestamp,
			rtp.RtpPayloadTypeOpus, queuedHeader.SequenceNumber+1, queuedHeader.Timestamp+FrameSamples)
	}
	if header.Marker {
		t.Fatal("native Opus speech carried a start-of-speech marker")
	}
	if len(payload) != payloadBytes {
		t.Fatalf("payload is %d bytes, encodeAndProtect reported %d", len(payload), payloadBytes)
	}
	peerDecoder, err := newOpusDecoder(zerolog.Nop())
	if err != nil {
		t.Fatalf("new opus decoder: %v", err)
	}
	if pcm := peerDecoder.Decode(payload); len(pcm) != FrameSamples || peerDecoder.Stats().Malformed != 0 {
		t.Fatalf("the peer's Opus decoder read %d samples, malformed %d", len(pcm), peerDecoder.Stats().Malformed)
	}

	if got := registry.AudioCodec(); got != AudioCodecOpus {
		t.Fatalf("registry codec = %v, want opus", got)
	}
	decoders := receiverDecoders(registry)
	if len(decoders) == 0 {
		t.Fatal("registry has no participant")
	}
	for _, decoder := range decoders {
		if _, ok := decoder.(*opusDecoder); !ok {
			t.Fatalf("participant decoder after the switch = %T, want *opusDecoder", decoder)
		}
	}

	switched, err = codec.switchTo(AudioCodecOpus)
	if err != nil || switched {
		t.Fatalf("switch to the codec in use = (%v, %v), want a no-op", switched, err)
	}
	if !codec.sendable(generation) {
		t.Fatal("a no-op switch dropped the packet in flight")
	}
}

// A call that starts on native Opus has its send rules and decoders on Opus from the first
// packet.
func TestCallAudioCodecBindStartsOnOpus(t *testing.T) {
	callKey := iota32()
	self := mediaTestJID("111111111111111", 14)
	peer := mediaTestJID("222222222222222", 0)
	codec, err := newCallAudioCodec(AudioCodecOpus, zerolog.Nop())
	if err != nil {
		t.Fatalf("new call audio codec: %v", err)
	}
	registry, err := newParticipantReceiveRegistry("CID", callKey, self.String(), peer.String(), codec.newDecoder)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	const selfSSRC = 0x10203040
	tx, err := NewMediaPipeline(callKey, self.String(), peer.String(), selfSSRC, FrameSamples)
	if err != nil {
		t.Fatalf("send pipeline: %v", err)
	}
	remote, err := NewMediaPipeline(callKey, peer.String(), self.String(), selfSSRC, FrameSamples)
	if err != nil {
		t.Fatalf("remote pipeline: %v", err)
	}
	codec.bind(tx, registry)

	if got := registry.AudioCodec(); got != AudioCodecOpus {
		t.Fatalf("registry codec = %v, want opus", got)
	}
	for _, decoder := range receiverDecoders(registry) {
		if _, ok := decoder.(*opusDecoder); !ok {
			t.Fatalf("participant decoder = %T, want *opusDecoder", decoder)
		}
	}
	packet, _, _, err := codec.encodeAndProtect(codecTestTone(0))
	if err != nil {
		t.Fatalf("encode opus frame: %v", err)
	}
	header, payload, ok := remote.UnprotectAudio(packet)
	if !ok {
		t.Fatal("Opus packet did not authenticate")
	}
	// The first frame of a tone is speech under either rule; only the MLow profile marks it.
	if rtp.IsNativeOpusDtxPayload(payload) || header.Marker {
		t.Fatalf("first Opus packet = (%d bytes, marker %v), want unmarked speech", len(payload), header.Marker)
	}
}

// The callee's MLow preaccept and accept are byte for byte what this client sent before native
// Opus existed; the Opus ones carry the cleared capability and, on the accept, voip_settings.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip_control/signaling_plan.rs#L126-L192
func TestCalleeStanzasPerCodec(t *testing.T) {
	peer, creator := peerJID(), creatorJID()
	for _, video := range []bool{false, true} {
		wantPre := signaling.BuildPreaccept("CID", peer, creator, "WRAP", []string{"16000"}, video)
		if got := calleePreaccept("CID", peer, creator, "WRAP", video, AudioCodecMlow); !reflect.DeepEqual(got, wantPre) {
			t.Fatalf("MLow preaccept (video %v) changed:\n got %+v\nwant %+v", video, got, wantPre)
		}
		wantAccept := signaling.BuildAccept(&signaling.AcceptParams{
			CallID: "CID", To: peer, CallCreator: creator,
			AudioRates: []string{"16000"},
			Metadata:   waBinary.Attrs{"peer_abtest_bucket_id_list": "125208,94276"},
			Video:      video,
		})
		if got := calleeAccept("CID", peer, creator, video, AudioCodecMlow); !reflect.DeepEqual(got, wantAccept) {
			t.Fatalf("MLow accept (video %v) changed:\n got %+v\nwant %+v", video, got, wantAccept)
		}
	}

	pre := calleePreaccept("CID", peer, creator, "WRAP", false, AudioCodecOpus)
	if got := announcedCapabilityBit(actionNode(t, pre), capabilityIndexMlowV1); got != CapabilityBitClear {
		t.Fatalf("Opus preaccept MLow bit = %v, want clear", got)
	}
	videoPre := calleePreaccept("CID", peer, creator, "WRAP", true, AudioCodecOpus)
	if got := announcedCapabilityBit(actionNode(t, videoPre), capabilityIndexMlowV1); got != CapabilityBitClear {
		t.Fatalf("Opus video preaccept MLow bit = %v, want clear", got)
	}

	accept := actionNode(t, calleeAccept("CID", peer, creator, false, AudioCodecOpus))
	if got := announcedCapabilityBit(accept, capabilityIndexMlowV1); got != CapabilityBitClear {
		t.Fatalf("Opus accept MLow bit = %v, want clear", got)
	}
	if got := childTagsOf(accept); !reflect.DeepEqual(got, []string{"audio", "net", "encopt", "metadata", "capability", "voip_settings"}) {
		t.Fatalf("Opus accept tags = %v", got)
	}
	settings := findChild(accept, "voip_settings")
	if settings == nil {
		t.Fatal("Opus accept has no voip_settings")
	}
	raw, _ := settings.Content.([]byte)
	if parsed, err := signaling.ParseVoipSettings(raw); err != nil || selectAudioCodec(parsed) != AudioCodecOpus {
		t.Fatalf("Opus accept voip_settings select %v (%v), want opus", parsed, err)
	}

	videoAccept := actionNode(t, calleeAccept("CID", peer, creator, true, AudioCodecOpus))
	if got := childTagsOf(videoAccept); !reflect.DeepEqual(got, []string{"audio", "video", "net", "encopt", "metadata", "voip_settings"}) {
		t.Fatalf("Opus video accept tags = %v", got)
	}
}

// actionNode is the call action (<offer>, <preaccept>, <accept>) inside a <call> stanza.
func actionNode(t *testing.T, call waBinary.Node) *waBinary.Node {
	t.Helper()
	children, ok := call.Content.([]waBinary.Node)
	if !ok || len(children) == 0 {
		t.Fatalf("call stanza has no action: %T", call.Content)
	}
	return &children[0]
}

func childTagsOf(action *waBinary.Node) []string {
	children, _ := action.Content.([]waBinary.Node)
	tags := make([]string, 0, len(children))
	for _, child := range children {
		tags = append(tags, child.Tag)
	}
	return tags
}

// The answering device's first <accept> that clears index 31 moves running media to Opus,
// before the media is rekeyed to that device; a repeated accept switches nothing.
// Ported from whatsapp-rust: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/driver.rs#L1348-L1362
func TestOutgoingAcceptClearingMlowSwitchesRunningMedia(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	answering := calleeDevice(7)
	var steps []string
	m.switchAudioCodec = func(codec AudioCodec) error {
		steps = append(steps, "switch:"+codec.String())
		return nil
	}
	m.rekeyPeer = func(string) error {
		steps = append(steps, "rekey")
		return nil
	}
	cleared := &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityOffer))}}

	eng.onAccept(&events.CallAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering}, Data: cleared})

	if want := []string{"switch:" + AudioCodecOpus.String(), "rekey"}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("accept steps = %v, want %v", steps, want)
	}
	if got := call.NegotiatedAudioCodec(); got != AudioCodecOpus {
		t.Fatalf("negotiated codec = %v, want opus", got)
	}

	steps = nil
	eng.onAccept(&events.CallAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering}, Data: cleared})
	if len(steps) != 0 {
		t.Fatalf("a repeated accept ran %v, want nothing", steps)
	}
}

// An accept that announces MLow, or says nothing, keeps the call on MLow: the hook is not
// called and the decision is not reopened by a later accept.
func TestOutgoingAcceptKeepsMlowUnlessCleared(t *testing.T) {
	for name, data := range map[string]*waBinary.Node{
		"set":     {Tag: "accept", Content: []waBinary.Node{capabilityChild("1", signaling.CapabilityOffer)}},
		"unknown": {Tag: "accept"},
	} {
		eng, call := testEngineWithOutgoingCall()
		m := eng.calls[call.ID()]
		switches := 0
		m.switchAudioCodec = func(AudioCodec) error {
			switches++
			return nil
		}
		answering := calleeDevice(3)

		eng.onAccept(&events.CallAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering}, Data: data})
		eng.onAccept(&events.CallAccept{
			BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering},
			Data:          &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityOffer))}},
		})

		if switches != 0 {
			t.Fatalf("%s: the codec hook ran %d times, want none", name, switches)
		}
		if got := call.NegotiatedAudioCodec(); got != AudioCodecMlow {
			t.Fatalf("%s: negotiated codec = %v, want mlow", name, got)
		}
	}
}

// Our <offer> announced MLow, so a server voip_settings that turns MLow off, learned after it,
// does not move an outgoing call whose peer announced MLow.
func TestOutgoingCallCodecIgnoresLateVoipSettings(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.codec = AudioCodecOpus
	switches := 0
	m.switchAudioCodec = func(AudioCodec) error {
		switches++
		return nil
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: calleeDevice(3)},
		Data: &waBinary.Node{Tag: "accept", Content: []waBinary.Node{
			capabilityChild("1", signaling.CapabilityOffer),
			{Tag: "voip_settings", Content: signaling.StandardOpusVoipSettings},
		}},
	})

	if switches != 0 {
		t.Fatalf("the codec hook ran %d times, want none", switches)
	}
	if got := call.NegotiatedAudioCodec(); got != AudioCodecMlow {
		t.Fatalf("negotiated codec = %v, want mlow", got)
	}
}

// An accept that lands before media starts leaves the start codec for media to pick up.
func TestOutgoingAcceptBeforeMediaSetsTheStartCodec(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: calleeDevice(3)},
		Data:          &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityOffer))}},
	})

	eng.mu.Lock()
	m := eng.calls[call.ID()]
	codec, decided := m.mediaCodec, m.audioCodecDecided
	eng.mu.Unlock()
	if codec != AudioCodecOpus || !decided {
		t.Fatalf("start codec = (%v, decided %v), want (opus, true)", codec, decided)
	}
}

// A group call stays on MLow whatever its participants announce.
func TestGroupAcceptDecidesNoCodec(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.group = true
	switches := 0
	m.switchAudioCodec = func(AudioCodec) error {
		switches++
		return nil
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: calleeDevice(3)},
		Data:          &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityOffer))}},
	})

	eng.mu.Lock()
	decided := m.audioCodecDecided
	eng.mu.Unlock()
	if switches != 0 || decided {
		t.Fatalf("group accept: hook ran %d times, decided %v; want neither", switches, decided)
	}
	if got := call.NegotiatedAudioCodec(); got != AudioCodecMlow {
		t.Fatalf("group negotiated codec = %v, want mlow", got)
	}
}

// The codec choice reads a blob that cannot be read as no statement, where the peer's own
// parser reads it Clear: the call keeps MLow on it.
func TestAnnouncedCodecCapabilityBit(t *testing.T) {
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
		{"offer blob", action(capabilityChild("1", signaling.CapabilityOffer)), CapabilityBitSet},
		{"blob without MLow", action(capabilityChild("1", withoutMlow(signaling.CapabilityOffer))), CapabilityBitClear},
		{"missing ver", action(capabilityChild("", withoutMlow(signaling.CapabilityOffer))), CapabilityBitUnknown},
		{"ver 0", action(capabilityChild("0", withoutMlow(signaling.CapabilityOffer))), CapabilityBitUnknown},
		{"present but empty", action(capabilityChild("1", nil)), CapabilityBitUnknown},
		{"declared length past the content", action(capabilityChild("1", []byte{0x01, 0x40, 0xff})), CapabilityBitUnknown},
		{"mask too short for index 31", action(capabilityChild("1", []byte{0x01, 0x03, 0xff, 0xff, 0xff})), CapabilityBitUnknown},
		{"embedded version 2", action(capabilityChild("1", []byte{0x02, 0x04, 0x00, 0x00, 0x00, 0x00})), CapabilityBitUnknown},
	}
	for _, c := range cases {
		if got := announcedCodecCapabilityBit(c.node, capabilityIndexMlowV1); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
		if lenient := announcedCapabilityBit(c.node, capabilityIndexMlowV1); c.want == CapabilityBitUnknown && c.node != nil &&
			findChild(c.node, "capability") != nil && lenient != CapabilityBitClear {
			t.Errorf("%s: the peer's reading = %v, want clear", c.name, lenient)
		}
	}
}

// An answering device whose <capability> cannot be read leaves the call on MLow, though
// PeerMlowCapability reports what the peer's own parser reads: Clear. A readable statement the
// same device made in its <preaccept> still counts.
func TestOutgoingAcceptWithUnreadableCapabilityKeepsMlow(t *testing.T) {
	unreadable := &waBinary.Node{Tag: "accept", Content: []waBinary.Node{capabilityChild("", withoutMlow(signaling.CapabilityOffer))}}

	eng, call := testEngineWithOutgoingCall()
	switches := 0
	eng.calls[call.ID()].switchAudioCodec = func(AudioCodec) error {
		switches++
		return nil
	}
	eng.onAccept(&events.CallAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: calleeDevice(3)}, Data: unreadable})
	if got := call.PeerMlowCapability(); got != CapabilityBitClear {
		t.Fatalf("peer MLow = %v, want the peer parser's clear", got)
	}
	if got := call.NegotiatedAudioCodec(); got != AudioCodecMlow || switches != 0 {
		t.Fatalf("unreadable accept: codec %v after %d switches, want mlow and none", got, switches)
	}

	eng, call = testEngineWithOutgoingCall()
	answering := calleeDevice(3)
	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering},
		Data:          &waBinary.Node{Tag: "preaccept", Content: []waBinary.Node{capabilityChild("1", []byte{0x01})}},
	})
	eng.onAccept(&events.CallAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering}, Data: &waBinary.Node{Tag: "accept"}})
	if got := call.NegotiatedAudioCodec(); got != AudioCodecMlow {
		t.Fatalf("unreadable preaccept then a bare accept: codec %v, want mlow", got)
	}

	eng, call = testEngineWithOutgoingCall()
	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering},
		Data:          &waBinary.Node{Tag: "preaccept", Content: []waBinary.Node{capabilityChild("1", withoutMlow(signaling.CapabilityPreaccept))}},
	})
	eng.onAccept(&events.CallAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: answering}, Data: unreadable})
	if got := call.NegotiatedAudioCodec(); got != AudioCodecOpus {
		t.Fatalf("readable clear preaccept then an unreadable accept: codec %v, want opus", got)
	}
}

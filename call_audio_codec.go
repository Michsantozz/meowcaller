package meowcaller

import (
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/polymorfa/hypermeow/types"
	"github.com/purpshell/meowcaller/mlow"
	"github.com/purpshell/meowcaller/rtp"
	"github.com/rs/zerolog"
	"github.com/thesyncim/gopus"
)

// The codec a 1:1 call's audio runs on. MLow is the default; a peer that clears capability
// index 31 cannot decode it and sends native Opus on the same payload type, so such a call runs
// on native Opus in both directions. One decision drives the encoder, the RTP send rules and
// every participant's decoder together. Group calls stay on MLow.

const (
	// opusBitrate, opusComplexity and opusMaxPacketBytes are WhatsApp's native Opus encoder
	// settings: 24 kbit/s, complexity 5, and libopus's largest packet.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/audio.rs#L13-L23
	opusBitrate        = 24000
	opusComplexity     = 5
	opusMaxPacketBytes = 1275
	// opusMaxDecodeSamples is the most audio one Opus packet can carry at 16 kHz (120 ms).
	opusMaxDecodeSamples = 1920
)

// audioFrameEncoder turns one 60 ms frame of 16 kHz mono PCM into one RTP audio payload.
type audioFrameEncoder interface {
	Encode(pcm []float32) ([]byte, error)
}

var errOpusNoPacket = errors.New("meowcaller: opus encoder produced no packet")

// opusEncoder is a native Opus encoder at WhatsApp's operating point: VoIP application, 16 kHz
// mono, 60 ms frames, DTX on, no in-band FEC.
type opusEncoder struct {
	enc *gopus.Encoder
	pcm []float32
	out []byte
}

func newOpusEncoder() (*opusEncoder, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/audio.rs#L71-L81
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/audio.rs#L98-L105
	enc, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: SampleRate, Channels: 1, Application: gopus.ApplicationVoIP})
	if err != nil {
		return nil, fmt.Errorf("meowcaller: create opus encoder: %w", err)
	}
	if err = enc.SetFrameSize(FrameSamples); err != nil {
		return nil, fmt.Errorf("meowcaller: set opus frame size: %w", err)
	}
	if err = enc.SetBitrate(opusBitrate); err != nil {
		return nil, fmt.Errorf("meowcaller: set opus bitrate: %w", err)
	}
	if err = enc.SetComplexity(opusComplexity); err != nil {
		return nil, fmt.Errorf("meowcaller: set opus complexity: %w", err)
	}
	enc.SetDTX(true)
	return &opusEncoder{enc: enc, pcm: make([]float32, FrameSamples), out: make([]byte, opusMaxPacketBytes)}, nil
}

// Encode encodes one frame of exactly FrameSamples samples. The samples are sanitized first, as
// the MLow encoder does (NaN to 0, clamped to [-1, 1]): the reference feeds 16-bit PCM, which is
// bounded by construction, and a frame from an application source is not. During DTX the packet
// is one or two bytes.
func (e *opusEncoder) Encode(pcm []float32) ([]byte, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/audio.rs#L108-L123
	if len(pcm) != FrameSamples {
		return nil, fmt.Errorf("meowcaller: opus encode: expected %d samples, got %d", FrameSamples, len(pcm))
	}
	for i, s := range pcm {
		switch {
		case math.IsNaN(float64(s)):
			s = 0
		case s < -1:
			s = -1
		case s > 1:
			s = 1
		}
		e.pcm[i] = s
	}
	n, err := e.enc.Encode(e.pcm, e.out)
	if err != nil {
		return nil, fmt.Errorf("meowcaller: opus encode: %w", err)
	}
	if n == 0 {
		return nil, errOpusNoPacket
	}
	return append([]byte(nil), e.out[:n]...), nil
}

// opusDecoder is a native Opus decoder, mono at 16 kHz, for one participant's audio stream. Its
// counters fill the same DecodeStats the MLow decoder reports, so the inbound decode summary
// reads the same for both codecs: Active is decoded speech, Silent a DTX frame, Malformed a
// payload the decoder refused.
type opusDecoder struct {
	dec     *gopus.Decoder
	scratch []float32
	stats   mlow.DecodeStats
	log     zerolog.Logger
}

func newOpusDecoder(log zerolog.Logger) (*opusDecoder, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/audio.rs#L136-L144
	dec, err := gopus.NewDecoder(gopus.DefaultDecoderConfig(SampleRate, 1))
	if err != nil {
		return nil, fmt.Errorf("meowcaller: create opus decoder: %w", err)
	}
	return &opusDecoder{
		dec:     dec,
		scratch: make([]float32, opusMaxDecodeSamples),
		stats:   mlow.DecodeStats{TOC: make(map[uint8]uint32)},
		log:     log,
	}, nil
}

// Decode decodes one native Opus payload into 16 kHz mono PCM. An empty payload, or one the
// decoder refuses, becomes one 60 ms slot of silence, as the MLow decoder treats a malformed
// payload, so the playout keeps its timing.
func (d *opusDecoder) Decode(payload []byte) []float32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/audio.rs#L147-L162
	if len(payload) == 0 {
		return make([]float32, FrameSamples)
	}
	d.stats.Packets++
	d.stats.TOC[payload[0]]++
	n, err := d.dec.Decode(payload, d.scratch)
	if err != nil || n <= 0 {
		d.stats.Malformed++
		if d.stats.Malformed == 1 || d.stats.Malformed%100 == 0 {
			d.log.Warn().Err(err).Int("payload_bytes", len(payload)).Uint32("malformed", d.stats.Malformed).
				Msg("opus decode failed, emitting silence")
		}
		return make([]float32, FrameSamples)
	}
	if rtp.IsNativeOpusDtxPayload(payload) {
		d.stats.Silent++
	} else {
		d.stats.Active++
	}
	return append([]float32(nil), d.scratch[:n]...)
}

// Stats returns a copy of the decoder's counters.
func (d *opusDecoder) Stats() mlow.DecodeStats {
	out := d.stats
	out.TOC = make(map[uint8]uint32, len(d.stats.TOC))
	for toc, n := range d.stats.TOC {
		out.TOC[toc] = n
	}
	return out
}

// newAudioEncoder builds the outbound encoder for codec.
func newAudioEncoder(codec AudioCodec, log zerolog.Logger) (audioFrameEncoder, error) {
	if codec == AudioCodecOpus {
		return newOpusEncoder()
	}
	return mlow.NewMlowEncoder(mlow.WithLogger(log)), nil
}

// newAudioDecoder builds one participant's decoder for codec. An Opus decoder that cannot be
// built (its configuration is fixed, so this does not happen in practice) falls back to MLow,
// loudly, since the decoder factory has no error path.
func newAudioDecoder(codec AudioCodec, log zerolog.Logger) participantAudioDecoder {
	if codec == AudioCodecOpus {
		dec, err := newOpusDecoder(log)
		if err == nil {
			return dec
		}
		log.Error().Err(err).Msg("opus decoder unavailable; decoding with MLow")
	}
	return mlow.NewMlowDecoder(mlow.WithLogger(log))
}

// callAudioCodec is the codec a call's audio runs on and the outbound encoder for it. The send
// loop encodes and protects each frame through it (encodeAndProtect); the receive registry
// mints each participant's decoder from it (newDecoder). A switch replaces the encoder, the RTP
// send rules and every decoder together.
type callAudioCodec struct {
	// switchMu serializes bind and switchTo, which reach the registry after mu is released: the
	// registry mints decoders through newDecoder, which takes mu.
	switchMu sync.Mutex
	mu       sync.Mutex
	codec    AudioCodec
	enc      audioFrameEncoder
	// generation counts switches. A packet built under an older one is in a grammar the peer
	// has said it does not read, and the send loop drops it (sendable).
	generation uint64
	pipe       *MediaPipeline
	receivers  *participantReceiveRegistry
	log        zerolog.Logger
}

func newCallAudioCodec(codec AudioCodec, log zerolog.Logger) (*callAudioCodec, error) {
	enc, err := newAudioEncoder(codec, log)
	if err != nil {
		return nil, err
	}
	return &callAudioCodec{codec: codec, enc: enc, log: log}, nil
}

// current returns the codec the call's audio runs on.
func (c *callAudioCodec) current() AudioCodec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.codec
}

// newDecoder builds a participant decoder for the current codec.
func (c *callAudioCodec) newDecoder() participantAudioDecoder {
	return newAudioDecoder(c.current(), c.log)
}

// bind attaches the call's audio send pipeline and receive registry and puts both on the
// current codec. A call that starts on MLow leaves both exactly as they were built.
func (c *callAudioCodec) bind(pipe *MediaPipeline, receivers *participantReceiveRegistry) {
	c.switchMu.Lock()
	defer c.switchMu.Unlock()
	c.mu.Lock()
	c.pipe, c.receivers = pipe, receivers
	codec := c.codec
	if codec != AudioCodecMlow && pipe != nil {
		pipe.setAudioMlowProfile(false)
	}
	c.mu.Unlock()
	if codec != AudioCodecMlow && receivers != nil {
		receivers.switchAudioCodec(codec, c.newDecoder)
	}
}

// encodeAndProtect encodes one frame on the current codec and protects it as the call's next
// audio packet, under one lock, so a switch cannot land between the encoder and the RTP rules
// that frame its payload. generation is the codec generation the packet was built under.
func (c *callAudioCodec) encodeAndProtect(frame []float32) (packet []byte, payloadBytes int, generation uint64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pipe == nil {
		return nil, 0, c.generation, errors.New("meowcaller: audio codec has no send pipeline")
	}
	payload, err := c.enc.Encode(frame)
	if err != nil {
		return nil, 0, c.generation, err
	}
	packet, err = c.pipe.ProtectAudio(payload)
	if err != nil {
		return nil, len(payload), c.generation, err
	}
	return packet, len(payload), c.generation, nil
}

// sendable reports whether a packet built under generation may still go out. One built before
// a switch is in the grammar the peer has just said it does not read: sending it would only
// put bytes its decoder cannot use in front of the audio it can.
func (c *callAudioCodec) sendable(generation uint64) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/driver.rs#L1363-L1375
	c.mu.Lock()
	defer c.mu.Unlock()
	return generation == c.generation
}

// switchTo moves the call's audio to codec: a new encoder, the RTP send rules for its payloads,
// and a fresh decoder for every participant, whose history belongs to the other codec. The RTP
// payload type (120), the sequence and the timestamp step (960 at 16 kHz) are the same for
// both codecs, so the switch changes no header field the peer tracks, and the playout, which
// holds PCM on that same clock, carries on. It reports whether anything changed; switching to
// the codec in use is a no-op.
func (c *callAudioCodec) switchTo(codec AudioCodec) (bool, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/engine.rs#L2853-L2900
	c.switchMu.Lock()
	defer c.switchMu.Unlock()
	c.mu.Lock()
	if codec == c.codec {
		c.mu.Unlock()
		return false, nil
	}
	enc, err := newAudioEncoder(codec, c.log)
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	c.codec, c.enc = codec, enc
	c.generation++
	if c.pipe != nil {
		c.pipe.setAudioMlowProfile(codec == AudioCodecMlow)
	}
	receivers := c.receivers
	c.mu.Unlock()
	if receivers != nil {
		receivers.switchAudioCodec(codec, c.newDecoder)
	}
	return true, nil
}

// classifyCallMediaPayload is classifyMediaPayload for a call whose audio runs on codec: on
// native Opus, MLow's RED payload type is not audio.
func classifyCallMediaPayload(header rtp.RtpHeader, codec AudioCodec) mediaPayloadKind {
	kind := classifyMediaPayload(header)
	if kind == mediaPayloadAudio && !rtp.AcceptsAudioPayloadType(header.PayloadType, codec == AudioCodecOpus) {
		return mediaPayloadUnknown
	}
	return kind
}

// noteCallAudioCodec logs the codec a 1:1 call's audio runs on, once, when the call decides it,
// and emits it as a diag event. stanza names the signaling node that decided it.
func (e *engine) noteCallAudioCodec(callID string, from types.JID, codec AudioCodec, peer CapabilityBit, stanza string) {
	event := e.c.log.Info().
		Str("call_id", callID).
		Str("from", from.String()).
		Str("codec", codec.String()).
		Str("peer_mlow", peer.String()).
		Str("stanza", stanza)
	switch {
	case codec == AudioCodecOpus && peer == CapabilityBitClear:
		event.Msg("call audio runs on Opus: the peer does not support MLow")
	case codec == AudioCodecOpus:
		event.Msg("call audio runs on Opus: voip_settings turned MLow off")
	case peer == CapabilityBitClear:
		// Only a blob that could not be read is Clear here and still MLow
		// (announcedCodecCapabilityBit).
		event.Msg("call audio keeps MLow: the peer's capability could not be read")
	default:
		event.Msg("call audio runs on MLow")
	}
	e.c.diag.Emit("meta", map[string]any{
		"event": "audio_codec", "call_id": callID, "from": from.String(),
		"codec": codec.String(), "peer_mlow": peer.String(), "stanza": stanza,
	})
}

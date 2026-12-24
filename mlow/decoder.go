package mlow

import "github.com/rs/zerolog"

// MLow top-level decoder: RED strip → TOC routing → active-frame decode (3 chained
// 20 ms internal frames: LSF → pulses → pitch/gains → reconstruct → CELP synthesis)
// → per-packet harmonic postfilter → 60 ms PCM. Cross-frame predictor and synthesis
// history persist across calls (the stream is continuous).
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/decoder.rs#L1-L218

const opusFrameSamps = 960 // 60 ms @ 16 kHz

// maxPacketSamps is the longest audio one packet may carry (120 ms @ 16 kHz): the longest a
// TOC can declare and the ceiling the client applies when it totals a multiframe envelope.
const maxPacketSamps = 1920

// SmplDecoderState is the cross-frame decoder state: LSF predictor, previous NLSF,
// the CELP synthesis state, and the harmonic-postfilter state.
type SmplDecoderState struct {
	Lstate   SmplLsfState
	PrevNLSF []float32
	Celp     *CelpDecState
	Harm     *HarmPostfilterState
}

func newSmplDecoderState() *SmplDecoderState {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/smpl_synth.rs#L641-L672
	return &SmplDecoderState{Celp: NewCelpDecState(), Harm: NewHarmPostfilterState()}
}

// MlowDecoder is a stateful pure-Go MLow decoder.
type MlowDecoder struct {
	state              *SmplDecoderState
	redundancy         int32
	droppedUnsupported uint32
	// malformed counts multiframe envelopes refused whole (warned at the first and every 100th).
	malformed uint32
	stats     DecodeStats
	log       zerolog.Logger
}

// DecodeStats counts what a decoder was handed over its life, by how each frame was treated.
// A call whose audio decodes to silence shows here which kind of frame it was made of.
type DecodeStats struct {
	Packets     uint32 // payloads handed to Decode
	Red         uint32 // payloads depacked as RED
	Multiframe  uint32 // multiframe envelopes
	Active      uint32 // frames decoded as voice
	Silent      uint32 // SID or inactive frames
	StdOpus     uint32 // standard-Opus frames (not decoded)
	Unsupported uint32 // active frames at an operating point this decoder cannot run
	Malformed   uint32 // envelopes or RED payloads refused whole
	// TOC counts the frames by their first byte.
	TOC map[uint8]uint32
}

// Stats returns a copy of the decoder's counters.
func (d *MlowDecoder) Stats() DecodeStats {
	out := d.stats
	out.TOC = make(map[uint8]uint32, len(d.stats.TOC))
	for toc, n := range d.stats.TOC {
		out.TOC[toc] = n
	}
	return out
}

// NewMlowDecoder allocates a fresh decoder.
func NewMlowDecoder(opts ...Option) *MlowDecoder {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/decoder.rs#L36-L41
	return &MlowDecoder{state: newSmplDecoderState(), log: resolveConfig(opts).log}
}

// SetRedundancy sets the negotiated RED redundancy level (0 = bare frames).
func (d *MlowDecoder) SetRedundancy(n int) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/decoder.rs#L44-L46
	d.redundancy = int32(n)
}

// Reset clears the cross-frame state (call at a stream discontinuity).
func (d *MlowDecoder) Reset() {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/decoder.rs#L49-L51
	d.state = newSmplDecoderState()
}

// Decode decodes one RTP MLow payload into PCM, float in [-1, 1]: one 60 ms (960-sample)
// frame, or every sub-frame of a multiframe envelope in order. A RED payload (the caller
// sets the redundancy from its payload type, 121) is depacked first, and the main frame it
// carries may itself be an envelope.
func (d *MlowDecoder) Decode(payload []byte) []float32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/wacore/src/voip/mlow/decoder.rs#L181-L210
	if len(payload) == 0 {
		d.log.Trace().Msg("decode: empty payload, emitting silence")
		return make([]float32, opusFrameSamps)
	}
	d.log.Trace().Int("payload_bytes", len(payload)).Int32("redundancy", d.redundancy).Msg("decode packet")
	d.stats.Packets++
	if d.redundancy > 0 {
		d.stats.Red++
		frames, err := DepackSplitRed(payload, d.log)
		if err != nil {
			d.stats.Malformed++
			d.log.Warn().Err(err).Int("payload_bytes", len(payload)).Msg("decode: RED depack failed, emitting silence")
			return make([]float32, opusFrameSamps)
		}
		var main []byte
		if len(frames) > 0 {
			main = frames[len(frames)-1].Data // the main (current) frame is last
		}
		d.log.Trace().Int("red_frames", len(frames)).Int("main_bytes", len(main)).Msg("decode: RED depacked")
		return d.decodeInner(main)
	}
	return d.decodeInner(payload)
}

// decodeInner routes one bare MLow payload: a multiframe envelope, or a single frame. The
// envelope is checked before the TOC is read, since its indicator reads as a SID.
func (d *MlowDecoder) decodeInner(payload []byte) []float32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/wacore/src/voip/mlow/decoder.rs#L216-L221
	if isMultiframe(payload) {
		d.stats.Multiframe++
		return d.decodeMultiframe(payload)
	}
	return d.decodeFrame(payload)
}

// decodeMultiframe decodes every sub-frame of an envelope, in transmission order, into one
// contiguous packet (array order is time order). A malformed envelope, or one declaring more
// than 120 ms, is refused whole as one 60 ms slot of silence.
func (d *MlowDecoder) decodeMultiframe(payload []byte) []float32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/wacore/src/voip/mlow/decoder.rs#L228-L275
	frames, err := splitMultiframe(payload)
	if err != nil {
		d.malformed++
		d.stats.Malformed++
		if d.malformed == 1 || d.malformed%100 == 0 {
			d.log.Warn().Err(err).Uint32("malformed", d.malformed).Uint8("indicator", payload[0]).
				Msg("decode: failed to parse a multiframe packet, emitting silence")
		}
		return make([]float32, opusFrameSamps)
	}
	declared := 0
	for _, frame := range frames {
		ms := 0
		if len(frame) > 0 {
			ms = max(ParseSmplTOC(frame[0], d.log).FrameMs, 0)
		}
		declared += min(max(16*ms, 1), maxPacketSamps)
	}
	if declared == 0 || declared > maxPacketSamps {
		d.malformed++
		d.stats.Malformed++
		if d.malformed == 1 || d.malformed%100 == 0 {
			d.log.Warn().Uint32("malformed", d.malformed).Int("declared_samples", declared).
				Msg("decode: multiframe packet past the 120 ms ceiling, emitting silence")
		}
		return make([]float32, opusFrameSamps)
	}
	d.log.Trace().Int("sub_frames", len(frames)).Int("payload_bytes", len(payload)).Msg("decode: multiframe envelope")
	out := make([]float32, 0, declared)
	for _, frame := range frames {
		out = append(out, d.decodeFrame(frame)...)
	}
	return out
}

func (d *MlowDecoder) decodeFrame(frame []byte) []float32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/decoder.rs#L74-L99
	if len(frame) == 0 {
		d.log.Trace().Msg("decode frame: empty, emitting silence")
		return make([]float32, opusFrameSamps)
	}
	toc := ParseSmplTOC(frame[0], d.log)
	if d.stats.TOC == nil {
		d.stats.TOC = make(map[uint8]uint32)
	}
	d.stats.TOC[frame[0]]++
	var outLen int
	if toc.StdOpus {
		outLen = 16000 / 1000 * toc.FrameMs
	} else {
		outLen = toc.SampleRate / 1000 * toc.FrameMs
	}
	d.log.Trace().Int("frame_bytes", len(frame)).Uint8("toc_byte", frame[0]).
		Bool("std_opus", toc.StdOpus).Bool("sid", toc.SID).Bool("active", toc.Active).
		Bool("voiced", toc.Voiced).Int("frame_ms", toc.FrameMs).Int("sample_rate", toc.SampleRate).
		Int("out_len", outLen).Msg("decode frame")
	if toc.StdOpus {
		d.stats.StdOpus++
		d.log.Debug().Msg("decode frame: standard-Opus packet, not handled, emitting silence")
		return make([]float32, outLen)
	}
	// A SID (DTX) packet is silence. A packet merely coded inactive is not: with DTX off the peer's
	// encoder keeps sending what it hears this way, and WhatsApp plays it. The other inactive
	// packets, such as the one-byte 10 ms 0x00 seen in calls, have no geometry this decoder runs
	// and stay silence of their own length.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/a69d3e2/wacore/src/voip/mlow/decoder.rs#L297-L314
	if toc.SID || (!toc.Active && (toc.SampleRate != 16000 || toc.FrameMs != 60)) {
		d.stats.Silent++
		d.log.Trace().Bool("sid", toc.SID).Bool("active", toc.Active).Msg("decode frame: inactive/SID, emitting silence")
		return make([]float32, outLen)
	}
	if toc.SampleRate != 16000 || toc.FrameMs != 60 {
		d.droppedUnsupported++
		d.stats.Unsupported++
		if d.droppedUnsupported == 1 || d.droppedUnsupported%100 == 0 {
			d.log.Warn().
				Uint32("dropped", d.droppedUnsupported).
				Uint8("toc_byte", frame[0]).
				Int("sample_rate", toc.SampleRate).
				Bool("low_rate", toc.Flag2).
				Int("frame_ms", toc.FrameMs).
				Msg("dropping unsupported active MLow frame")
		}
		return make([]float32, opusFrameSamps)
	}
	d.stats.Active++
	return d.decodeCodedFrame(frame, outLen, toc.Active)
}

// decodeCodedFrame decodes a 60 ms frame that carries coded sound. codedActive is whether the
// peer coded it as active voice, which decides the symbols the frame holds.
func (d *MlowDecoder) decodeCodedFrame(frame []byte, outLen int, codedActive bool) []float32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/decoder.rs#L101-L217
	config := int(frame[0]>>2) & 1
	tbl := LoadSmplTables()
	synthT := LoadSmplSynthTables()
	mem := LoadSmplMem()
	dec := NewRangeDecoder(frame[1:])
	lowRate := (frame[0]>>2)&1 != 0
	activeClass := int32(0)
	if codedActive {
		activeClass = 1
	}
	numSubframes := int32(4)
	if lowRate {
		numSubframes = 2
	}

	d.log.Trace().Int("config", config).Bool("low_rate", lowRate).Int("body_bytes", len(frame)-1).Int("internal_frames", 3).Msg("decode active frame")

	out := make([]float32, 0, 3*SmplIntfLen)
	packetLags := make([]float32, 0, 3*8)
	var avgNormBr float32
	for f := 0; f < 3; f++ {
		lsf := DecodeSmplLsf(dec, tbl, &d.state.Lstate, config, f, codedActive)
		pulses := DecodeSmplPulses(dec, mem, SmplIntfLen, numSubframes, activeClass, int32(config), lsf.Stage1)
		voiced := lsf.Stage1 == 1
		var total int32
		for _, c := range pulses.Subfr {
			total += c
		}
		params := CelpDecParams{Voiced: voiced, SfPulses: pulses.Subfr, TotalPulses: total}
		if voiced {
			pr := DecodeSmplPitch(dec, mem, &d.state.Lstate, SmplIntfLen, numSubframes, int32(config), pulses.Subfr)
			for b := 0; b < 8; b++ {
				v := float64(pr.BlockLags[b])*0.5 + 32.0
				if v > 320.0 {
					v = 320.0
				}
				params.BlockLags[b] = float32(v)
			}
			for sf := 0; sf < int(numSubframes); sf++ {
				params.AcbgIdx[sf] = pr.GainIdx[sf]
				if pr.FiltIdx[sf] > 0 {
					params.FcbgIdx[sf] = pr.FiltIdx[sf]
				}
			}
		} else {
			g := DecodeSmplGains(dec, mem, numSubframes, pulses.Subfr)
			params.NrgresDbqQ14 = g.GainQ
			params.FcbgIdx = g.NrgRes
		}
		packetLags = append(packetLags, params.BlockLags[:]...)
		avgNormBr += SmplGetNormalizedBitrate(params.TotalPulses, SmplIntfLen)

		d.log.Trace().Int("intf", f).Bool("voiced", voiced).Int32("stage1", lsf.Stage1).
			Int32("grid", lsf.Grid).Int32("total_pulses", total).Int("nlsf_len", len(d.state.PrevNLSF)).
			Msg("decode internal frame params")

		nlsf := SmplReconstructNLSF(synthT, int(lsf.Stage1), config, int(lsf.Grid), &lsf.Stage2, d.state.PrevNLSF)
		var sig [SmplIntfLen]float32
		d.state.Celp.SynthFrame(nlsf, int(lsf.Extra), pulses.Pulses, &params, lowRate, SmplIntfLen, sig[:])
		d.state.PrevNLSF = nlsf
		out = append(out, sig[:]...)
	}
	if dec.Err != 0 {
		d.log.Warn().Int32("range_error", dec.Err).Int("config", config).Msg("MLow active-frame range decode failed")
	}

	// Per-packet harmonic postfilter (final pitch comb + 48-sample group delay) over the whole packet.
	plen := len(out)
	d.log.Trace().Int("samples", plen).Int("packet_lags", len(packetLags)).Msg("decode active frame: applying harmonic postfilter")
	SmplHarmPostfilter(d.state.Harm, out, plen, packetLags, len(packetLags), avgNormBr/3.0)

	pcm := make([]float32, len(out))
	for i, v := range out {
		switch {
		case v > 1.0:
			v = 1.0
		case v < -1.0:
			v = -1.0
		}
		pcm[i] = v
	}
	if outLen > 0 && outLen != len(pcm) {
		if outLen <= len(pcm) {
			pcm = pcm[:outLen]
		} else {
			np := make([]float32, outLen)
			copy(np, pcm)
			pcm = np
		}
	}
	return pcm
}

package mlow

import "math"

// MLow encoder analysis — faithful port of analysis.rs (datasheets/mlow-encoder.md):
// PCM → SmplFrameParams. Per internal frame: LPC front-end (window → FFT-autocorr →
// A/NLSF) → bit-exact LSF quantizer → perceptual model + multi-stage pitch estimator
// + voicing classifier → CELP excitation encode → candidate selection (voiced LTP /
// unvoiced nrgres / silent), advancing the entropy predictor mirror. Validated end-to-end by the tone round-trip.

const (
	smplLpcHistLen           = 144 // C lpc_buf_mem
	smplLpcPre               = 96
	smplLsfSurv              = 6 // lsf_surv at complexity 8
	smplWinnextWbLen         = 32
	smplLsfRdwAdj    float32 = 1.1952286

	smplMainBitRate = 20000
	smplComplexity  = 8

	smplCelpLowRate                = false
	smplCelpPercRespLen            = 32
	smplCelpFcbSubfrlen            = 80
	smplCelpSubfrPerPacket         = 12
	smplPercRLen                   = smplCelpPercRespLen + 1 // 33
	smplFcbTotSurv20msMax          = 100
	smplEncHpFcornerHz     float32 = 35.0

	smplPercEmphPitch     float32 = -0.82
	smplPitchPercRespLen          = 17
	smplPitchLagMax               = 320
	smplPitchLookaheadLen         = 7

	smplPacketLen = 3 * SmplIntfLen // 960
	// smplResLead is the history the LPC residual reads before a packet's first sample.
	smplResLead = SmplOrder + smplWinnextWbLen
)

// SmplEncoderState is the cross-frame analysis history (only the LPC-analysis input
// history + the persistent sub-models persist; the decoder rebuilds synth per frame).
type SmplEncoderState struct {
	hist        [smplResLead]float64
	hpMA, hpAR  [3]float32
	hpSet       bool
	hpState     [4]float32
	celp        *CelpEncoder
	perc        *PercModelState
	percPrev    [smplPercRLen]float32
	bitrate     *BitrateController
	lpcHist     [smplLpcHistLen]float32
	prevLsfq    [SmplLPCOrder]float32
	hasPrevLsfq bool
	prevVoiced  bool
	vad         *SmplVadState
	vuv         VuvMode
	hpPitchHist [smplPitchLagMax]float32
	ltpBuf      [MaxLTPBufLen]float32
	pitchEst    PitchEstState
	lpcFFT      *fftScratch
	work        analysisScratch
}

// encoderMemory is everything the encoder carries from one packet to the next except the voice
// activity detector, which has its own clock.
type encoderMemory struct {
	hist        [smplResLead]float64
	hpState     [4]float32
	percBuf     [percwNfft]float32
	percPrev    [smplPercRLen]float32
	bitrate     BitrateController
	lpcHist     [smplLpcHistLen]float32
	prevLsfq    [SmplLPCOrder]float32
	hasPrevLsfq bool
	prevVoiced  bool
	vuv         VuvMode
	hpPitchHist [smplPitchLagMax]float32
	ltpBuf      [MaxLTPBufLen]float32
	pitchEst    PitchEstState

	celpWght       [smplMaxSfLen + SmplLPCOrder]float32
	celpErrLpcSyn  [SmplLPCOrder]float32
	celpAcb        [celpMaxPitchLag + smplMaxSfLen + celpLtpInterpolDelay]float32
	celpPrevAcbIdx [smplCelpMaxRates]int32
	celpPrevFcbIdx [smplCelpMaxRates]int32
	celpSubfrCnt   int32
	celpFcbgain    float32
}

// smplHpTailFloor is about 150 dB below the smallest step of 16-bit audio.
const smplHpTailFloor float32 = 1e-12

// smplEndHpTail ends the high-pass filter's ringing once it is under smplHpTailFloor. Left alone
// it never reaches zero: it sticks at 2e-43, and every later stage then works on subnormal floats,
// which take the processor some fifteen times longer, for as long as the input stays silent.
// The reference has no such step, so only packets that follow the start of exact silence differ.
func smplEndHpTail(hp []float32, state *[4]float32) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_harmcomb.rs#L220-L237
	n := len(hp)
	for n > 0 && hp[n-1] < smplHpTailFloor && hp[n-1] > -smplHpTailFloor {
		n--
	}
	if len(hp)-n < 2 {
		return
	}
	clear(hp[n:])
	state[2], state[3] = 0, 0
}

// memory copies the encoder's memory into m. It may only be called after a packet was analyzed.
func (es *SmplEncoderState) memory(m *encoderMemory) {
	*m = encoderMemory{
		hist: es.hist, hpState: es.hpState, percBuf: es.perc.buf, percPrev: es.percPrev,
		bitrate: *es.bitrate, lpcHist: es.lpcHist, prevLsfq: es.prevLsfq, hasPrevLsfq: es.hasPrevLsfq,
		prevVoiced: es.prevVoiced, vuv: es.vuv, hpPitchHist: es.hpPitchHist, ltpBuf: es.ltpBuf,
		pitchEst:       es.pitchEst,
		celpErrLpcSyn:  es.celp.stateErrLpcSyn,
		celpPrevAcbIdx: es.celp.prevAcbIdx, celpPrevFcbIdx: es.celp.prevFcbIdx,
		celpSubfrCnt: es.celp.subfrCnt, celpFcbgain: es.celp.fcbgain,
	}
	copy(m.celpWght[:], es.celp.stateWghtBuf)
	copy(m.celpAcb[:], es.celp.acbState)
}

// analysisScratch holds one packet's working signals. Every array is rewritten in full before it
// is read, so nothing in it carries over between packets.
type analysisScratch struct {
	pcmI16 [smplPacketLen]int16
	// hpSig is the high-passed input: the pitch history, the packet, and zeros past its end.
	hpSig [smplPitchLagMax + smplPacketLen + smplWinnextWbLen]float32
	x     [SmplOrder + smplPacketLen]float64
	xn    [smplResLead + smplPacketLen]float32
	lpcIn [smplLpcHistLen + smplPacketLen + smplWinnextWbLen]float32
}

// celpFrameCtx is the borrowed CELP/perceptual state for one internal frame.
type celpFrameCtx struct {
	celp               *CelpEncoder
	perc               *PercModelState
	percPrev           *[smplPercRLen]float32
	bitrate            *BitrateController
	hpSig              []float32
	intf               int
	spActProb          float32
	codedAsActiveVoice bool
	f2                 [SmplFLen]float32
	voicingStrength    float32
	vuv                *VuvMode
	ltpBuf             *[MaxLTPBufLen]float32
	pitchEst           *PitchEstState
	percCorrs          [SmplSubfrCount][smplPercRLen]float32
}

type frontEndLsf struct {
	a          [SmplLPCOrder + 1]float32
	nlsf       [SmplLPCOrder]float32
	prevLsfq   []float32 // empty before the first coded frame
	prevVoiced bool
	intf       int
}

// smplVoiceActivity runs the packet's voice activity detection, which advances on every packet.
func smplVoiceActivity(es *SmplEncoderState, pcm *[smplPacketLen]float32) VadPacketResult {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L857-L1046
	w := &es.work
	for i, s := range pcm {
		v := math.Round(float64(s * 32768.0))
		if v > 32767 {
			v = 32767
		}
		if v < -32768 {
			v = -32768
		}
		w.pcmI16[i] = int16(v)
	}
	if es.vad == nil {
		es.vad = NewSmplVadState()
	}
	return es.vad.ProcessPacket(w.pcmI16[:], SmplIntfLen)
}

// smplAnalyzeFrameSt turns one 60 ms PCM frame (960 f32 @16 kHz, ~[-1,1]) into params.
func smplAnalyzeFrameSt(es *SmplEncoderState, pcm *[smplPacketLen]float32, vad VadPacketResult) SmplFrameParams {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L857-L1046
	const need = smplPacketLen
	w := &es.work
	spActProb := vad.VadResults
	codedAsActiveVoice := vad.CodedAsActiveVoice
	synthT := LoadSmplSynthTables()

	if !es.hpSet {
		es.hpMA, es.hpAR = SmplGetHpCoefs(smplEncHpFcornerHz)
		es.hpSet = true
	}
	copy(w.hpSig[:smplPitchLagMax], es.hpPitchHist[:])
	hp := w.hpSig[smplPitchLagMax:][:need]
	SmplFiltArma2(pcm[:], need, es.hpMA, es.hpAR, &es.hpState, hp)
	smplEndHpTail(hp, &es.hpState)
	copy(es.hpPitchHist[:], hp[need-smplPitchLagMax:])

	x := w.x[:]
	copy(x[:SmplOrder], es.hist[len(es.hist)-SmplOrder:])
	for i, v := range hp {
		x[SmplOrder+i] = float64(v) * 32768.0
	}

	var prevNlsf []float32
	var lstate SmplLsfState

	if es.celp == nil {
		es.celp = NewCelpEncoder(smplCelpLowRate, smplCelpPercRespLen, smplCelpFcbSubfrlen, smplCelpSubfrPerPacket)
	}
	if es.perc == nil {
		es.perc = NewPercModelState()
	}
	if es.bitrate == nil {
		es.bitrate = NewBitrateController()
	}
	if es.lpcFFT == nil {
		es.lpcFFT = newFFTScratch(lpcFFTPlan())
	}

	xn := w.xn[:]
	for i, v := range es.hist {
		xn[i] = float32(v / 32768.0)
	}
	copy(xn[smplResLead:], hp)

	copy(w.lpcIn[:smplLpcHistLen], es.lpcHist[:])
	copy(w.lpcIn[smplLpcHistLen:], hp)

	var prevLsfq []float32
	if es.hasPrevLsfq {
		prevLsfq = es.prevLsfq[:]
	}
	prevVoiced := es.prevVoiced

	var internal [3]SmplInternalParams
	for f := 0; f < 3; f++ {
		base := SmplOrder + f*SmplIntfLen
		win := x[base-SmplOrder : base+SmplIntfLen]
		nbase := smplResLead + f*SmplIntfLen
		winN := xn[nbase-smplResLead : nbase+SmplIntfLen]

		lpcStart := smplLpcHistLen - smplLpcPre + f*SmplIntfLen
		windowed := smplWindowLPC20((*[SmplLPCBufLen]float32)(w.lpcIn[lpcStart:]), f < 2)
		a, f2 := smplLPCAnalyzeWithF2(&windowed, es.lpcFFT)
		nlsf := smplA2NLSF16(a[:])

		cs := celpFrameCtx{
			celp:               es.celp,
			perc:               es.perc,
			percPrev:           &es.percPrev,
			bitrate:            es.bitrate,
			hpSig:              w.hpSig[:],
			intf:               f,
			spActProb:          spActProb[f],
			codedAsActiveVoice: codedAsActiveVoice,
			f2:                 f2,
			vuv:                &es.vuv,
			ltpBuf:             &es.ltpBuf,
			pitchEst:           &es.pitchEst,
		}
		fe := frontEndLsf{a: a, nlsf: nlsf, prevLsfq: prevLsfq, prevVoiced: prevVoiced, intf: f}

		ip, nlsfOut, voicedOut := smplAnalyzeInternal(synthT, &lstate, f, win, winN, prevNlsf, &fe, &cs)
		prevNlsf = nlsfOut
		prevLsfq = nlsfOut
		prevVoiced = voicedOut
		internal[f] = ip
		if f == 2 {
			es.pitchEst.ResetCond()
		}
	}

	copy(es.hist[:], x[len(x)-smplResLead:])
	copy(es.lpcHist[:], hp[need-smplLpcHistLen:])
	copy(es.prevLsfq[:], prevLsfq)
	es.hasPrevLsfq = true
	es.prevVoiced = prevVoiced
	return SmplFrameParams{TOC: 0x50, Config: 0, Internal: internal}
}

// quantize runs the bit-exact LSF quantizer + the C cond-coding condition. It returns the symbols
// and the NLSF the decoder will rebuild from them.
func (fe *frontEndLsf) quantize(synthT *SmplSynthTables, voiced int, prevNlsf []float32) (int32, [16]int32, []float32) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1065-L1105
	cond := (fe.prevVoiced == (voiced != 0)) && fe.intf > 0
	var res LsfQuantResult
	if cond && len(fe.prevLsfq) == SmplLPCOrder {
		res = LsfQuantCond(fe.a[:], fe.nlsf[:], fe.prevLsfq, voiced, 0, smplLsfRdwAdj, smplLsfSurv)
	} else {
		res = LsfQuant(fe.a[:], fe.nlsf[:], voiced, 0, smplLsfRdwAdj, smplLsfSurv)
	}
	grid := res.Qi[0]
	var stage2 [16]int32
	copy(stage2[:], res.Qi[1:1+SmplLPCOrder])
	committed := SmplReconstructNLSF(synthT, voiced, 0, int(grid), &stage2, prevNlsf)
	return grid, stage2, committed
}

func smplUnvoicedCandidate(synthT *SmplSynthTables, win []float64, winN []float32, prevNlsf []float32, fe *frontEndLsf, cs *celpFrameCtx) (SmplInternalParams, []float32) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1153-L1273
	frame := win[SmplOrder:]
	var r0 float64
	for _, v := range frame {
		r0 += v * v
	}
	if r0 <= 0.0 {
		var flat [SmplSubfrCount][17]float32
		for sf := range flat {
			flat[sf][0] = 1.0
		}
		runCelpSubframes(cs, &flat, &[SmplIntfLen]float32{}, &[SmplSubfrCount][2]float32{}, SmplPercEmphUV, 0)
		ip := smplSilentInternal(synthT)
		return ip, SmplReconstructNLSF(synthT, 0, 0, int(ip.Lsf.Grid), &ip.Lsf.Stage2, prevNlsf)
	}

	bgrid, bsym, brec := fe.quantize(synthT, 0, prevNlsf)
	predcoefs, resLpc, interpolIdx := smplLsfInterpolSearch(brec, fe.prevLsfq, winN)

	celpOut := runCelpSubframes(cs, &predcoefs, &resLpc, &[SmplSubfrCount][2]float32{}, SmplPercEmphUV, 0)

	var pulseVec [SmplIntfLen]int32
	var fcbgIdx [4]int32
	const main = 1
	for sf := 0; sf < SmplSubfrCount; sf++ {
		out := &celpOut[sf]
		for _, v := range out.Pulses[main][:out.NPulses[main]] {
			sign := int32(1) + 2*(int32(v)>>15)
			pos := int32(v)*sign - 1
			if pos >= 0 && pos < int32(SmplSubfrLen) {
				pulseVec[sf*SmplSubfrLen+int(pos)] += sign
			}
		}
		fcbgIdx[sf] = int32(out.GainIdx[main])
	}

	var nrgres [4]float32
	for sf := 0; sf < 4; sf++ {
		res := resLpc[sf*SmplSubfrLen : (sf+1)*SmplSubfrLen]
		var e float32
		for _, v := range res {
			e += v * v
		}
		nrgres[sf] = e / float32(SmplSubfrLen)
	}
	nq := QuantNrgRes4(&nrgres)
	gm := nq.FrameQi
	gd := nq.ShapeQi

	pp := smplBuildPulseParams(&pulseVec)
	gains := SmplGainParams{GainMain: gm, GainDelta: gd, NrgRes: [4]int32{-1, -1, -1, -1}}
	for sf := 0; sf < 4; sf++ {
		if pp.Subfr[sf] > 0 {
			gains.NrgRes[sf] = fcbgIdx[sf]
		} else {
			gains.NrgRes[sf] = -1
		}
	}

	return SmplInternalParams{
		Lsf:    SmplLsfParams{Stage1: 0, Grid: bgrid, Stage2: bsym, Extra: interpolIdx},
		Pulses: pp,
		Gains:  gains,
	}, brec
}

func runCelpSubframes(cs *celpFrameCtx, predcoefs *[SmplSubfrCount][17]float32, resLpc *[SmplIntfLen]float32, blockLags *[SmplSubfrCount][2]float32, emph [2]float32, voiced int32) [SmplSubfrCount]CelpSubframeOut {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1279-L1359
	percWght := percCorrsToWght(&cs.percCorrs, emph, smplCelpPercRespLen)
	var outs [SmplSubfrCount]CelpSubframeOut

	var wnrgs [SmplSubfrCount]float32
	for sf := 0; sf < SmplSubfrCount; sf++ {
		res := resLpc[sf*SmplSubfrLen : (sf+1)*SmplSubfrLen]
		const scale = 32768.0
		var s float32
		for _, v := range res {
			s += (v * scale) * (v * scale)
		}
		wnrgs[sf] = s
	}

	enc := BitrateControllerInputs{
		InternalSampleRate: 16000, PayloadSizeMs: 60, FecBitRate: 0, MainBitRate: smplMainBitRate,
		Complexity: smplComplexity, UseFecRateCompensation: 0, UseDtx: 0, SubFrameImportanceFactor: 1.0,
	}

	for sf := 0; sf < SmplSubfrCount; sf++ {
		wnrg := wnrgs[sf]
		wnrgNext := wnrgs[sf]
		if sf+1 < SmplSubfrCount {
			wnrgNext = wnrgs[sf+1]
		}
		var nonflatness float32 = 2.0
		if voiced != 0 {
			nonflatness = 0.0
		}
		maxPulses, importance := cs.bitrate.control(&enc, 0, boolToInt(cs.codedAsActiveVoice), cs.spActProb, nonflatness, cs.voicingStrength, voiced, wnrg, wnrgNext, 0, 320, 80)
		var numsurv [smplMaxPulsesPerSf]int16
		for i := range numsurv {
			numsurv[i] = 1
		}
		totSurv := int32(1000 * (smplFcbTotSurv20msMax * smplCelpFcbSubfrlen) / (20 * 16000))
		smplDistributeFcbSurv(numsurv[:], int32(maxPulses[1]), totSurv)

		lags := [3]float32{blockLags[sf][0], blockLags[sf][1], blockLags[sf][1]}
		res := resLpc[sf*SmplSubfrLen : (sf+1)*SmplSubfrLen]
		outs[sf] = cs.celp.EncodeSubframe(res, &predcoefs[sf], percWght[sf][:smplCelpPercRespLen], lags[:], importance, maxPulses, numsurv[:])
	}
	return outs
}

// computePercCorrs computes the per-subframe perceptual autocorrelation (advances
// perc state EXACTLY ONCE per internal frame).
func computePercCorrs(cs *celpFrameCtx) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1367-L1397
	const frameMs = 20
	const shorter = 32
	for sf := 1; sf < SmplSubfrCount; sf += 2 {
		start := smplPitchLagMax + cs.intf*SmplIntfLen + (sf-1)*SmplSubfrLen
		const xlen = 2*SmplSubfrLen + shorter
		isLast := int32(0)
		if cs.intf == 2 && sf == SmplSubfrCount-1 {
			isLast = 1
		}
		even, r := &cs.percCorrs[sf-1], &cs.percCorrs[sf]
		SmplPercModel(cs.perc, cs.hpSig[start:start+xlen], xlen, frameMs, isLast, r[:])
		for i := range even {
			even[i] = 0.5 * (r[i] + cs.percPrev[i])
		}
		*cs.percPrev = *r
	}
}

// percCorrsToWght returns each subframe's perceptual response in the first respLen places of its row.
func percCorrsToWght(corrs *[SmplSubfrCount][smplPercRLen]float32, emph [2]float32, respLen int) [SmplSubfrCount][smplPercRLen]float32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1401-L1414
	idx := 0
	if smplCelpLowRate {
		idx = 1
	}
	var out [SmplSubfrCount][smplPercRLen]float32
	for i := range corrs {
		SmplPercAc2a(corrs[i][:], emph[idx], SmplPercReg, out[i][:respLen])
	}
	return out
}

func smplLsfInterpolSearch(brec, prevLsfq []float32, winN []float32) ([SmplSubfrCount][17]float32, [SmplIntfLen]float32, int32) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1420-L1447
	residualFor := func(idx int) (predcoefs [SmplSubfrCount][17]float32, res [SmplIntfLen]float32, sumRms float32) {
		predcoefs, _ = smplLPCInterpolIdx(brec, prevLsfq, idx, SmplNLSF2A)
		for sf := 0; sf < SmplSubfrCount; sf++ {
			r := res[sf*SmplSubfrLen:][:SmplSubfrLen]
			smplAnalysisResidualSubfr(&predcoefs[sf], winN, sf, r)
			var nrg float32
			for _, v := range r {
				nrg += v * v
			}
			sumRms += float32(math.Sqrt(float64(nrg + 1e-30)))
		}
		return predcoefs, res, sumRms
	}
	pc0, res0, rms0 := residualFor(0)
	pc1, res1, rms1 := residualFor(1)
	if rms1 < rms0*0.998 {
		return pc1, res1, 1
	}
	return pc0, res0, 0
}

func smplAnalysisResidualSubfr(aSyn *[17]float32, winN []float32, sf int, res []float32) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1451-L1466
	smplFirMonic16(aSyn, winN[sf*SmplSubfrLen:], res[:SmplSubfrLen])
}

func smplSilentInternal(synthT *SmplSynthTables) SmplInternalParams {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1468-L1500
	var sym [16]int32
	for k := 0; k < 16; k++ {
		sym[k] = int32(len(synthT.Valtables[0][0][0][k]) / 2)
	}
	gm, gd, _ := smplRateControlGains(0.0)
	return SmplInternalParams{
		Lsf:   SmplLsfParams{Stage1: 0, Grid: 0, Stage2: sym, Extra: 0},
		Gains: SmplGainParams{GainMain: gm, GainDelta: gd, NrgRes: [4]int32{-1, -1, -1, -1}},
	}
}

func smplBuildPulseParams(pulse *[SmplIntfLen]int32) SmplPulseParams {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1515-L1580
	const p3 = 4
	posPer := SmplIntfLen / p3
	var pp SmplPulseParams
	for sf := 0; sf < p3; sf++ {
		var s int32
		for n := sf * posPer; n < (sf+1)*posPer; n++ {
			a := pulse[n]
			if a < 0 {
				a = -a
			}
			s += a
		}
		pp.Subfr[sf] = s
	}
	pp.Total = pp.Subfr[0] + pp.Subfr[1] + pp.Subfr[2] + pp.Subfr[3]

	if pp.Total == 0 {
		return pp
	}
	magRuns := make([]int32, 0, pp.Total)
	var signBuf [SmplIntfLen]int32
	signs := signBuf[:0]
	for sf := 0; sf < p3; sf++ {
		if pp.Subfr[sf] <= 0 {
			continue
		}
		basePos := posPer * sf
		runPos := int32(basePos)
		first := true
		for n := basePos; n < basePos+posPer; n++ {
			if pulse[n] == 0 {
				continue
			}
			magv := pulse[n]
			mag := magv
			if mag < 0 {
				mag = -mag
			}
			var m int32
			if first {
				m = int32(n) - int32(basePos)
			} else {
				m = int32(n) - runPos
			}
			magRuns = append(magRuns, m)
			runPos = int32(n)
			if mag > 1 {
				for k := int32(0); k < mag-1; k++ {
					magRuns = append(magRuns, 0)
				}
			}
			if magv < 0 {
				signs = append(signs, -1)
			} else {
				signs = append(signs, 1)
			}
			first = false
		}
	}
	pp.MagRuns = magRuns

	numPos := len(signs)
	signSyms := make([]SmplRawSym, 0, (numPos+14)/15)
	p := 0
	for p < numPos {
		nbits := numPos - p
		if nbits > 15 {
			nbits = 15
		}
		var sym uint32
		for q := 0; q < nbits; q++ {
			var bit uint32
			if signs[p+q] > 0 {
				bit = 1
			}
			sym |= bit << uint(nbits-1-q)
		}
		signSyms = append(signSyms, SmplRawSym{Sym: sym, Nbits: uint32(nbits)})
		p += nbits
	}
	pp.SignSyms = signSyms
	return pp
}

func smplRateControlGains(targetLinear float64) (int32, int32, int32) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1583-L1605
	mem := LoadSmplMem()
	cfgSel := uint32(2)
	cb1 := int32(mem.I16(0xf35e0 + cfgSel*2))
	gainTabAddr := uint32(0xf35f0)
	bestD := math.Inf(1)
	var bgm, bgd, bgq int32
	for gm := int32(0); gm < 84; gm++ {
		base7 := gm*cb1 - 0x154000
		for gd := int32(0); gd < 98; gd++ {
			cbv := int32(mem.I16(gainTabAddr + uint32(4*gd)*2))
			gq := base7 + (cbv << 4)
			d := math.Abs(SmplGainLin(gq) - targetLinear)
			if d < bestD {
				bestD = d
				bgm, bgd, bgq = gm, gd, gq
			}
		}
	}
	return bgm, bgd, bgq
}

// buildLtpBuf rolls the persistent perceptually-weighted speech buffer and writes
// this internal frame's weighted speech + lookahead into its tail.
func buildLtpBuf(cs *celpFrameCtx) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1625-L1690
	respPitch := percCorrsToWght(&cs.percCorrs, [2]float32{smplPercEmphPitch, smplPercEmphPitch}, smplPitchPercRespLen)
	maxLen := MaxLTPBufLen
	look := smplPitchLookaheadLen
	framelen := SmplIntfLen
	ltp := cs.ltpBuf[:]
	keep := maxLen - framelen - look
	copy(ltp[0:keep], ltp[framelen:framelen+keep])

	wOrigin := maxLen - SmplSubfrCount*SmplSubfrLen - look
	sig := cs.hpSig[smplPitchLagMax+cs.intf*SmplIntfLen-smplWinnextWbLen-SmplOrder:]
	for i := 0; i < SmplSubfrCount; i++ {
		coef := (*[SmplLPCOrder + 1]float32)(respPitch[i][:])
		smplFirMonic16(coef, sig[i*SmplSubfrLen:], ltp[wOrigin+i*SmplSubfrLen:][:SmplSubfrLen])
	}
	coef := (*[SmplLPCOrder + 1]float32)(respPitch[SmplSubfrCount-1][:])
	smplFirMonic16(coef, sig[framelen:], ltp[maxLen-look:])
}

func smplAnalyzeInternal(synthT *SmplSynthTables, lstate *SmplLsfState, intf int, win []float64, winN []float32, prevNlsf []float32, fe *frontEndLsf, cs *celpFrameCtx) (SmplInternalParams, []float32, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1697-L1771
	computePercCorrs(cs)
	buildLtpBuf(cs)
	pr := SmplPitch(cs.pitchEst, cs.ltpBuf[:], &cs.f2, cs.codedAsActiveVoice)
	vstr := SmplGetSignalMode(pr.Pitchcorr, pr.Lags[:], pr.AvgLag, pr.HarmStrength, &cs.f2, cs.spActProb, cs.vuv)
	cs.voicingStrength = vstr
	voiced := vstr > 0.0 && cs.codedAsActiveVoice
	if !voiced {
		lstate.PrevLagSamples = 0.0
		cs.pitchEst.ResetCond()
		ip, nlsf := smplUnvoicedCandidate(synthT, win, winN, prevNlsf, fe, cs)
		SmplAdvanceLsfState(lstate, intf, 0)
		return ip, nlsf, false
	}
	lstate.PrevLagSamples = pr.Lags[0]
	SmplAdvanceLsfState(lstate, intf, 1)
	ip, nlsf := smplVoicedCandidate(synthT, win, prevNlsf, fe, cs, pr.BlocksegIdx, &pr.Laginds)
	smplReplayPitchState(lstate, 4, ip.Pulses.Subfr, &ip.Pitch)
	return ip, nlsf, true
}

func smplReplayPitchState(st *SmplLsfState, p3 int32, subfrCounts [4]int32, pp *SmplPitchParams) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1776-L1794
	take := int(p3)
	if take > 4 {
		take = 4
	}
	for sf := 0; sf < take; sf++ {
		st.PrevGainIdx = pp.GainIdx[sf]
		if subfrCounts[sf] > 0 {
			st.PrevFiltIdx = pp.FiltIdx[sf]
		}
	}
	tab := LoadPitchTables()
	nblk, nidx := smplLagsPredictorAfter(tab, pp.BlocksegIdx, &pp.Laginds)
	st.PrevLagblk = nblk
	st.PrevLagidx = nidx
}

func smplVoicedCandidate(synthT *SmplSynthTables, win []float64, prevNlsf []float32, fe *frontEndLsf, cs *celpFrameCtx, blocksegIdx int, laginds *[8]int32) (SmplInternalParams, []float32) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/ed12f359a086b28e807ba236f0977af1000859fe/wacore/src/voip/mlow/analysis.rs#L1808-L1930
	var winN [SmplOrder + SmplIntfLen]float32
	for i, v := range win {
		winN[i] = float32(v / 32768.0)
	}
	var blockLags [SmplSubfrCount][2]float32
	for b, li := range laginds {
		blockLags[b/2][b%2] = min(float32(li)*0.5+32.0, 320.0)
	}

	bgrid, bsym, brec := fe.quantize(synthT, 1, prevNlsf)
	predcoefs, _ := smplLPCInterpol(brec, fe.prevLsfq, SmplNLSF2A)
	var resLpc [SmplIntfLen]float32
	for sf := 0; sf < SmplSubfrCount; sf++ {
		smplAnalysisResidualSubfr(&predcoefs[sf], winN[:], sf, resLpc[sf*SmplSubfrLen:][:SmplSubfrLen])
	}

	celpOut := runCelpSubframes(cs, &predcoefs, &resLpc, &blockLags, SmplPercEmphV, 1)

	const main = 1
	var pulseVec [SmplIntfLen]int32
	var acbg, fcbg [4]int32
	for sf := 0; sf < SmplSubfrCount; sf++ {
		out := &celpOut[sf]
		for _, v := range out.Pulses[main][:out.NPulses[main]] {
			sign := int32(1) + 2*(int32(v)>>15)
			pos := int32(v)*sign - 1
			if pos >= 0 && pos < int32(SmplSubfrLen) {
				pulseVec[sf*SmplSubfrLen+int(pos)] += sign
			}
		}
		acbg[sf] = min(max(int32(out.AcbIdx[main]), 0), 15)
		fcbg[sf] = max(int32(out.GainIdx[main]), 0)
	}
	ppPulses := smplBuildPulseParams(&pulseVec)
	pp := SmplPitchParams{GainIdx: acbg, BlocksegIdx: blocksegIdx, Laginds: *laginds}
	for sf := 0; sf < 4; sf++ {
		if ppPulses.Subfr[sf] > 0 {
			pp.FiltIdx[sf] = fcbg[sf]
		} else {
			pp.FiltIdx[sf] = -1
		}
	}

	return SmplInternalParams{
		Lsf:      SmplLsfParams{Stage1: 1, Grid: bgrid, Stage2: bsym, Extra: 0},
		Pulses:   ppPulses,
		HasPitch: true,
		Pitch:    pp,
	}, brec
}

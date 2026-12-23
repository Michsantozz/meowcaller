package mlow

import (
	"bytes"
	"math"
	"math/rand"
	"testing"
)

// perfSignal is a deterministic mix of two tones and noise, frame f.
func perfSignal(f int, rng *rand.Rand) []float32 {
	pcm := make([]float32, 960)
	for i := range pcm {
		t := float64(f*960+i) / 16000.0
		pcm[i] = float32(0.3*math.Sin(2*math.Pi*220*t) + 0.2*math.Sin(2*math.Pi*1375*t) + 0.05*(rng.Float64()*2-1))
	}
	return pcm
}

func BenchmarkMlowEncode(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	frames := make([][]float32, 50)
	for i := range frames {
		frames[i] = perfSignal(i, rng)
	}
	enc := NewMlowEncoder()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := enc.Encode(frames[i%len(frames)]); err != nil {
			b.Fatal(err)
		}
	}
}

// fftRecFull is the full-length complex FFT the real transforms used before the half-length plan.
func fftRecFull(x []cpx, stride, n int, sign float32, out []cpx) {
	if n == 1 {
		out[0] = x[0]
		return
	}
	p := smallestFactor(n)
	if p == n {
		for k := 0; k < n; k++ {
			var acc cpx
			angK := sign * 2.0 * smplPI * float32(k) / float32(n)
			for j := 0; j < n; j++ {
				ang := angK * float32(j)
				w := cpx{re: float32(math.Cos(float64(ang))), im: float32(math.Sin(float64(ang)))}
				acc = acc.add(x[j*stride].mul(w))
			}
			out[k] = acc
		}
		return
	}
	m := n / p
	sub := make([]cpx, n)
	for q := 0; q < p; q++ {
		fftRecFull(x[q*stride:], stride*p, m, sign, sub[q*m:(q+1)*m])
	}
	for k := 0; k < n; k++ {
		kmod := k % m
		var acc cpx
		for q := 0; q < p; q++ {
			ang := sign * 2.0 * smplPI * float32(k) * float32(q) / float32(n)
			tw := cpx{re: float32(math.Cos(float64(ang))), im: float32(math.Sin(float64(ang)))}
			acc = acc.add(sub[q*m+kmod].mul(tw))
		}
		out[k] = acc
	}
}

// dft64 is the real DFT of x at bin k in float64.
func dft64(x []float32, k int) (re, im float64) {
	for i, v := range x {
		s, c := math.Sincos(-2 * math.Pi * float64(i*k%len(x)) / float64(len(x)))
		re += float64(v) * c
		im += float64(v) * s
	}
	return re, im
}

// TestRealFFTIsAsExactAsTheFullLengthOne holds the half-length real transform to the error the
// full-length one it replaced has against a float64 DFT.
func TestRealFFTIsAsExactAsTheFullLengthOne(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for _, n := range []int{2, 4, 6, 10, 12, 14, 30, 60, 120, SmplLPCNFFT, percwNfft} {
		sc := newFFTScratch(newFFTPlan(n))
		var errNew, errOld, nrg float64
		for range 8 {
			x := make([]float32, n)
			in := make([]cpx, n)
			for i := range x {
				x[i] = float32(rng.NormFloat64())
				in[i].re = x[i]
			}
			got, full := make([]float32, n), make([]cpx, n)
			rfftForwardOrdered(x, got, sc)
			fftRecFull(in, 1, n, -1, full)
			for k := 0; k <= n/2; k++ {
				re, im := dft64(x, k)
				var g cpx
				switch k {
				case 0:
					g.re = got[0]
				case n / 2:
					g.re = got[1]
				default:
					g = cpx{re: got[2*k], im: got[2*k+1]}
				}
				errNew += math.Pow(float64(g.re)-re, 2) + math.Pow(float64(g.im)-im, 2)
				errOld += math.Pow(float64(full[k].re)-re, 2) + math.Pow(float64(full[k].im)-im, 2)
				nrg += re*re + im*im
			}
			back := make([]float32, n)
			rfftBackwardOrdered(got, back, sc)
			for i := range x {
				if d := math.Abs(float64(back[i]/float32(n) - x[i])); d > 4e-6 {
					t.Fatalf("n=%d sample %d: roundtrip is off by %g", n, i, d)
				}
			}
		}
		if errNew > 1.5*errOld+1e-14*nrg {
			t.Errorf("n=%d: relative error %.3g, the full-length transform has %.3g", n, math.Sqrt(errNew/nrg), math.Sqrt(errOld/nrg))
		}
	}
}

// TestTopKMatchesRepeatedSelection compares the insertion top-k with the selection scan it
// replaced, with ties, infinities and NaN in the values.
func TestTopKMatchesRepeatedSelection(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	special := []float32{0, 1, -1, float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN())}
	for range 20000 {
		x := make([]float32, 1+rng.Intn(80))
		for i := range x {
			if x[i] = float32(rng.Intn(6)); rng.Intn(40) == 0 {
				x[i] = special[rng.Intn(len(special))]
			}
		}
		k := 1 + rng.Intn(min(celpMaxNumsurv, len(x)))
		var got, want [celpMaxNumsurv]int32
		celpGetMaxiK(x, got[:], len(x), k)
		celpGetMaxiKScan(x, want[:], k)
		if got != want {
			t.Fatalf("top %d of %v: %v, want %v", k, x, got, want)
		}
	}
}

// TestRepeatedSilenceIsWhatWouldBeEncoded runs speech, noise and pauses through an encoder that
// repeats settled silence and one that computes every packet: same packets, same memory after.
func TestRepeatedSilenceIsWhatWouldBeEncoded(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	fast, full := NewMlowEncoder(), NewMlowEncoder()
	silence := make([]float32, 960)
	f, repeated := 0, 0
	for _, part := range []struct {
		frames int
		gain   float32
	}{{40, 0}, {30, 1}, {250, 0}, {3, 0.001}, {60, 0}, {30, 0.3}, {2, 0}, {20, 1}, {120, 0}, {10, 1}} {
		for range part.frames {
			pcm := silence
			if part.gain > 0 {
				pcm = perfSignal(f, rng)
				for i := range pcm {
					pcm[i] *= part.gain
				}
			}
			if fast.still.settled && part.gain == 0 {
				repeated++
			}
			got, err := fast.Encode(pcm)
			if err != nil {
				t.Fatal(err)
			}
			full.still = stillness{}
			want, err := full.Encode(pcm)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("frame %d (gain %v): %x, want %x", f, part.gain, got, want)
			}
			f++
		}
		var a, b encoderMemory
		fast.state.memory(&a)
		full.state.memory(&b)
		a.pitchEst.work, b.pitchEst.work = nil, nil
		if a != b {
			t.Fatalf("frame %d: the two encoders remember different things", f)
		}
	}
	t.Logf("%d of %d packets repeated", repeated, f)
	if repeated < 200 {
		t.Errorf("only %d packets were repeated", repeated)
	}
}

// TestEncodeReusesItsMemory keeps the encoder from allocating per search step again: what is left
// is the packet and a few small results per internal frame.
// Silence after speech has to end in the encoder too. A filter tail that never reaches zero keeps
// every later stage on subnormal floats, some fifteen times slower, until somebody speaks again.
func TestSilenceAfterSpeechLeavesNothingBehind(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	enc, dec := NewMlowEncoder(), NewMlowDecoder()
	encode := func(pcm []float32) []float32 {
		packet, err := enc.Encode(pcm)
		if err != nil {
			t.Fatal(err)
		}
		return dec.Decode(packet)
	}
	for f := range 30 {
		encode(perfSignal(f, rng))
	}
	silence := make([]float32, 960)
	subnormal := func(name string, x []float32) {
		for i, v := range x {
			if v != 0 && math.Abs(float64(v)) < 0x1p-126 {
				t.Fatalf("%s[%d] is subnormal: %g", name, i, v)
			}
		}
	}
	for f := range 30 {
		heard := encode(silence)
		var m encoderMemory
		enc.state.memory(&m)
		subnormal("hpState", m.hpState[:])
		subnormal("hpPitchHist", m.hpPitchHist[:])
		subnormal("percBuf", m.percBuf[:])
		subnormal("lpcHist", m.lpcHist[:])
		subnormal("ltpBuf", m.ltpBuf[:])
		subnormal("celpWght", m.celpWght[:])
		subnormal("celpErrLpcSyn", m.celpErrLpcSyn[:])
		subnormal("celpAcb", m.celpAcb[:])
		if f == 2 && m.hpState != [4]float32{} {
			t.Errorf("the filter still rings after three silent packets: %g", m.hpState)
		}
		if f < 5 {
			continue
		}
		for i, v := range heard {
			if math.Abs(float64(v)) > 0.001 {
				t.Fatalf("silent packet %d is heard: sample %d is %g", f, i, v)
			}
		}
	}
	if !enc.still.settled {
		t.Error("the encoder still computes silence 30 packets after the speech")
	}
}

func TestEncodeReusesItsMemory(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	enc := NewMlowEncoder()
	f := 0
	next := func() {
		if _, err := enc.Encode(perfSignal(f, rng)); err != nil {
			t.Fatal(err)
		}
		f++
	}
	for range 5 {
		next()
	}
	if n := testing.AllocsPerRun(50, next); n > 100 {
		t.Errorf("%.0f allocations per frame", n)
	}
}

func TestCachedDctTablesMatchABuild(t *testing.T) {
	if *lpcDctTables() != buildDctTables() {
		t.Fatal("cached LPC DCT tables differ from a fresh build")
	}
}

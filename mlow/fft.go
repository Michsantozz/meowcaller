package mlow

import (
	"math"
	"sync"
)

// cpx is a single-precision complex value.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L314-L339
type cpx struct {
	re, im float32
}

func (a cpx) add(b cpx) cpx {
	return cpx{re: a.re + b.re, im: a.im + b.im}
}

func (a cpx) sub(b cpx) cpx {
	return cpx{re: a.re - b.re, im: a.im - b.im}
}

func (a cpx) mul(b cpx) cpx {
	return cpx{
		re: a.re*b.re - a.im*b.im,
		im: a.re*b.im + a.im*b.re,
	}
}

// smallestFactor returns the smallest prime factor of n (>= 2).
func smallestFactor(n int) int {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L342-L354
	if n%2 == 0 {
		return 2
	}
	p := 3
	for p*p <= n {
		if n%p == 0 {
			return p
		}
		p += 2
	}
	return n
}

// fftMaxRadix bounds the factors a plan may combine. MLow's two lengths only have 2 and 3.
const fftMaxRadix = 7

// fftLevel is one split of the factorization chain: length n into p transforms of length m.
type fftLevel struct {
	n, p, m int
	// tw holds the combine twiddles: exp(sign*2*pi*i*k/n) for k < m when p is 2, else indexed
	// k*p+q for k < n.
	tw []cpx
}

// fftTwiddles is the factorization chain and twiddles of one (length, sign).
type fftTwiddles struct {
	levels []fftLevel
	// The prime length the chain ends in and its DFT twiddles, indexed k*baseN+j.
	baseN int
	base  []cpx
}

func fftCombineTwiddle(n, k, q int, sign float32) cpx {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L390-L396
	ang := sign * 2.0 * smplPI * float32(k) * float32(q) / float32(n)
	return cpx{re: float32(math.Cos(float64(ang))), im: float32(math.Sin(float64(ang)))}
}

func fftBaseTwiddle(n, k, j int, sign float32) cpx {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L401-L408
	ang := sign * 2.0 * smplPI * float32(k) / float32(n) * float32(j)
	return cpx{re: float32(math.Cos(float64(ang))), im: float32(math.Sin(float64(ang)))}
}

func newFFTTwiddles(top int, sign float32) fftTwiddles {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L413-L448
	t := fftTwiddles{baseN: 1}
	for n := top; n > 1; {
		p := smallestFactor(n)
		if p == n {
			t.baseN = n
			t.base = make([]cpx, 0, n*n)
			for k := 0; k < n; k++ {
				for j := 0; j < n; j++ {
					t.base = append(t.base, fftBaseTwiddle(n, k, j, sign))
				}
			}
			break
		}
		if p > fftMaxRadix {
			panic("mlow fft: length has a factor larger than fftMaxRadix")
		}
		lvl := fftLevel{n: n, p: p, m: n / p}
		if p == 2 {
			for k := 0; k < lvl.m; k++ {
				lvl.tw = append(lvl.tw, fftCombineTwiddle(n, k, 1, sign))
			}
		} else {
			for k := 0; k < n; k++ {
				for q := 0; q < p; q++ {
					lvl.tw = append(lvl.tw, fftCombineTwiddle(n, k, q, sign))
				}
			}
		}
		t.levels = append(t.levels, lvl)
		n = lvl.m
	}
	return t
}

// fftPlan is everything a real transform of one length needs that does not depend on its input.
// It is read-only once built, so every encoder shares it.
type fftPlan struct {
	n int
	// wn is exp(-2*pi*i*k/n) for k < n/2, the twiddle that splits and joins the half-length halves.
	wn       []cpx
	fwd, bwd fftTwiddles
}

func newFFTPlan(n int) *fftPlan {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L486-L499
	if n < 2 || n%2 != 0 {
		panic("mlow fft: a real transform needs an even length")
	}
	m := n / 2
	p := &fftPlan{n: n, wn: make([]cpx, m), fwd: newFFTTwiddles(m, -1.0), bwd: newFFTTwiddles(m, 1.0)}
	for k := range p.wn {
		p.wn[k] = fftCombineTwiddle(n, k, 1, -1.0)
	}
	return p
}

var (
	lpcFFTPlan  = sync.OnceValue(func() *fftPlan { return newFFTPlan(SmplLPCNFFT) })
	percFFTPlan = sync.OnceValue(func() *fftPlan { return newFFTPlan(percwNfft) })
)

// fftScratch is the working memory of one real transform length: the packed input and its
// transform. It belongs to one encoder; its contents do not outlive a call.
type fftScratch struct {
	plan  *fftPlan
	z, zt []cpx
}

func newFFTScratch(plan *fftPlan) *fftScratch {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L486-L499
	m := plan.n / 2
	return &fftScratch{plan: plan, z: make([]cpx, m), zt: make([]cpx, m)}
}

// fftRec is the recursive mixed-radix Cooley-Tukey DFT (unnormalized) of the inputs of x at the
// given stride into out. The sub-transforms are written to out and combined there: the outputs k,
// k+m, k+2m... depend on exactly the sub-results stored at those same indices.
func fftRec(x []cpx, stride, depth int, out []cpx, tw *fftTwiddles) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L554-L601
	if depth == len(tw.levels) {
		n := tw.baseN
		if n <= 1 {
			out[0] = x[0]
			return
		}
		if n == 2 {
			a, b := x[0], x[stride]
			out[0], out[1] = a.add(b), a.sub(b)
			return
		}
		for k := 0; k < n; k++ {
			row := tw.base[k*n:][:n]
			var acc cpx
			for j, w := range row {
				acc = acc.add(x[j*stride].mul(w))
			}
			out[k] = acc
		}
		return
	}
	lvl := &tw.levels[depth]
	n, p, m := lvl.n, lvl.p, lvl.m
	for q := 0; q < p; q++ {
		fftRec(x[q*stride:], stride*p, depth+1, out[q*m:(q+1)*m], tw)
	}
	if p == 2 {
		w := lvl.tw[:m]
		lo, hi := out[:m][:len(w)], out[m:n][:len(w)]
		for k := range w {
			a, b := lo[k], hi[k].mul(w[k])
			lo[k], hi[k] = a.add(b), a.sub(b)
		}
		return
	}
	var parts [fftMaxRadix]cpx
	for k := 0; k < m; k++ {
		for q := 0; q < p; q++ {
			parts[q] = out[q*m+k]
		}
		for r := 0; r < p; r++ {
			row := lvl.tw[(r*m+k)*p:][:p]
			var acc cpx
			for q, w := range row {
				acc = acc.add(parts[q].mul(w))
			}
			out[r*m+k] = acc
		}
	}
}

// rfftForwardOrdered is the forward real FFT of n real samples through one n/2 complex
// transform, in the ordered REAL layout: f[0]=DC.re, f[1]=Nyquist.re, then [re,im] pairs for bins
// 1..n/2-1.
func rfftForwardOrdered(time, f []float32, sc *fftScratch) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L628-L675
	n := sc.plan.n
	if len(time) != n || len(f) != n {
		panic("mlow fft: forward buffers do not match the plan's length")
	}
	m := n / 2
	for j := range sc.z {
		sc.z[j] = cpx{re: time[2*j], im: time[2*j+1]}
	}
	fftRec(sc.z, 1, 0, sc.zt, &sc.plan.fwd)

	zt := sc.zt[:m]
	wn := sc.plan.wn[:m]
	f[0] = zt[0].re + zt[0].im
	f[1] = zt[0].re - zt[0].im
	for k := 1; k < m; k++ {
		a, b := zt[k], zt[m-k]
		eRe := 0.5 * (a.re + b.re)
		eIm := 0.5 * (a.im - b.im)
		oRe := 0.5 * (a.im + b.im)
		oIm := 0.5 * (b.re - a.re)
		w := wn[k]
		f[2*k] = eRe + (oRe*w.re - oIm*w.im)
		f[2*k+1] = eIm + (oRe*w.im + oIm*w.re)
	}
}

// rfftBackwardOrdered is the inverse real FFT from the ordered REAL layout through one n/2 complex
// transform, unnormalized: backward(forward(x)) = n*x.
func rfftBackwardOrdered(f, time []float32, sc *fftScratch) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/162a04aa152007cdb9f7fe817dfd8aa6381cc9d2/wacore/src/voip/mlow/smpl_perc.rs#L679-L729
	n := sc.plan.n
	if len(time) != n || len(f) != n {
		panic("mlow fft: backward buffers do not match the plan's length")
	}
	m := n / 2
	z := sc.z[:m]
	wn := sc.plan.wn[:m]
	z[0] = cpx{re: 0.5 * (f[0] + f[1]), im: 0.5 * (f[0] - f[1])}
	for k := 1; k < m; k++ {
		aRe, aIm := f[2*k], f[2*k+1]
		cRe, cIm := f[2*(m-k)], -f[2*(m-k)+1]
		eRe := 0.5 * (aRe + cRe)
		eIm := 0.5 * (aIm + cIm)
		dRe := 0.5 * (aRe - cRe)
		dIm := 0.5 * (aIm - cIm)
		w := wn[k]
		oRe := dRe*w.re + dIm*w.im
		oIm := dIm*w.re - dRe*w.im
		z[k] = cpx{re: eRe - oIm, im: eIm + oRe}
	}
	fftRec(z, 1, 0, sc.zt, &sc.plan.bwd)
	for j, v := range sc.zt {
		time[2*j] = 2.0 * v.re
		time[2*j+1] = 2.0 * v.im
	}
}

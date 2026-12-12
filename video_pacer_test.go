package meowcaller

import (
	"testing"
	"time"
)

// drain sends packets of size bytes as fast as the pacer allows from start, and returns when
// the last one left.
func drain(p *videoPacer, start time.Duration, packets, size int) time.Duration {
	now := start
	for i := 0; i < packets; i++ {
		if d := p.wait(now); d > 0 {
			now += d
		}
		p.record(now, size)
	}
	return now
}

func TestVideoPacerLetsAnOrdinaryFrameThroughWhole(t *testing.T) {
	var p videoPacer
	// 8 KB, a large delta frame: inside the 20 KB the floor's burst allows.
	if end := drain(&p, time.Second, 8, 1000); end != time.Second {
		t.Fatalf("an ordinary frame was held %v", end-time.Second)
	}
}

func TestVideoPacerSpreadsAKeyframeAtThePace(t *testing.T) {
	var p videoPacer
	// 60 KB back to back: 20 KB leaves at once, the rest at no less than the floor.
	end := drain(&p, time.Second, 60, 1000) - time.Second
	if end < 30*time.Millisecond || end > 80*time.Millisecond {
		t.Fatalf("a 60 KB keyframe left over %v, want it spread over a few frame intervals at most", end)
	}
}

func TestVideoPacerGivesNoCreditForIdleTime(t *testing.T) {
	var p videoPacer
	drain(&p, time.Second, 60, 1000)
	end := drain(&p, time.Minute, 60, 1000) - time.Minute
	if end < 30*time.Millisecond {
		t.Fatalf("a keyframe after a pause left over %v: idle time was spent as a burst", end)
	}
}

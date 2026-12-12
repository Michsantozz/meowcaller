package meowcaller

import "time"

// Spreads outbound video over time once it exceeds a burst, so a keyframe larger than the burst
// reaches the relay at the pacing rate rather than at whatever rate the host can write it.
//
// A keyframe is several times the size of the frames around it: sent back to back, its forty or
// more packets leave at a rate the relay's flow (or the path behind it) can take only as loss,
// and losing part of a keyframe costs the peer its picture until the next one. WhatsApp's own
// engine paces its video the same way. The burst budget lets an ordinary frame through whole: a
// receiver decodes a frame only once its last packet arrives, so spreading one frame's packets
// only delays its picture.
//
// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/15d30b5/wacore/src/voip/driver.rs#L715-L796
const (
	// How far above the measured video rate the pacer runs (WebRTC's paced sender: 2.5).
	videoPaceFactorNum, videoPaceFactorDen = 5, 2
	// The pace before the call has a rate to go by, and the least it ever runs at.
	videoPaceFloorBps = 4_000_000
	// The window the video rate is measured over.
	videoPaceWindow = time.Second
	// How much of the pacing rate may leave at once (WebRTC's burst interval).
	videoPaceBurst = 40 * time.Millisecond
)

// videoPacer says when the next video packet may leave. Times are offsets on one monotonic
// clock. Not safe for concurrent use.
type videoPacer struct {
	sent      []pacedPacket // within the last window, oldest first
	sentBytes int
	next      time.Duration // when the next packet may leave, without the burst
}

type pacedPacket struct {
	at    time.Duration
	bytes int
}

// wait is how long from now until a packet may leave; zero or less when it may go now.
func (p *videoPacer) wait(now time.Duration) time.Duration {
	return p.next - videoPaceBurst - now
}

func (p *videoPacer) rateBps() int64 {
	measured := int64(p.sentBytes) * 8 * int64(time.Second) / int64(videoPaceWindow)
	return max(measured*videoPaceFactorNum/videoPaceFactorDen, videoPaceFloorBps)
}

// record notes a packet of bytes that left at now: the next may follow once it has, at the pace.
func (p *videoPacer) record(now time.Duration, bytes int) {
	drop := 0
	for drop < len(p.sent) && now-p.sent[drop].at >= videoPaceWindow {
		p.sentBytes -= p.sent[drop].bytes
		drop++
	}
	p.sent = append(p.sent[drop:], pacedPacket{at: now, bytes: bytes})
	p.sentBytes += bytes
	// An idle pacer starts from now: time with nothing to send is not a credit for a burst.
	start := max(p.next, now)
	p.next = start + time.Duration(int64(bytes)*8*int64(time.Second)/p.rateBps())
}

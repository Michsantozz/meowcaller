package relay

import (
	"sync"
	"time"
)

// minSendWindow is the least SCTP keeps in flight towards the relay: what the video pacer's own
// floor (4 Mbit/s) puts on a path of 150 ms. SCTP starts at 4380 bytes and needs several round
// trips to grow, so on a distant relay the first keyframes would wait for the window, and the
// frames behind them would be shed as if the link were congested.
const minSendWindow = 75_000

// backlogHistory bounds how far back sent packets are remembered, and so the longest path delay
// that is told apart from a queue.
const backlogHistory = time.Second

// sendBacklog tells the bytes stuck on the way to the relay from the bytes that are merely
// travelling. SCTP releases a packet only when the relay acknowledges it, so its buffered amount
// always holds one round trip of media: 1.5 Mbit/s of video over 125 ms is 23 KB with nothing
// waiting anywhere. What was sent within the path's own delay is therefore not backlog yet.
//
// The path's own delay is the shortest round trip the channel has seen. A link that congests
// raises the round trip above it, and what is late against it counts as backlog, wherever it
// waits: behind the congestion window here, or in a queue further on.
type sendBacklog struct {
	mu   sync.Mutex
	sent []sentPacket // oldest first, none older than backlogHistory at the last note
	path time.Duration
}

type sentPacket struct {
	at    time.Time
	bytes int
}

// note records a packet handed to the channel at now.
func (b *sendBacklog) note(now time.Time, bytes int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.forget(now.Add(-backlogHistory))
	b.sent = append(b.sent, sentPacket{at: now, bytes: bytes})
}

// estimate is how much of buffered, the bytes not acknowledged at now, is late. roundTrip is the
// channel's current one; before the first is measured (zero) everything buffered counts.
func (b *sendBacklog) estimate(now time.Time, buffered uint64, roundTrip time.Duration) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if roundTrip > 0 && (b.path == 0 || roundTrip < b.path) {
		b.path = min(roundTrip, backlogHistory)
	}
	b.forget(now.Add(-backlogHistory))
	edge := now.Add(-b.path)
	var travelling uint64
	for i := len(b.sent) - 1; i >= 0 && b.sent[i].at.After(edge); i-- {
		travelling += uint64(b.sent[i].bytes)
	}
	if travelling >= buffered {
		return 0
	}
	return buffered - travelling
}

// forget drops the packets sent before edge. Call with mu held.
func (b *sendBacklog) forget(edge time.Time) {
	old := 0
	for old < len(b.sent) && b.sent[old].at.Before(edge) {
		old++
	}
	b.sent = b.sent[old:]
}

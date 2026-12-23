package relay

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/datachannel"
	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/pion/logging"
	"github.com/pion/sctp"
)

// What was sent within one round trip is on its way, not waiting, however much it is.
func TestSendBacklogIgnoresWhatIsStillTravelling(t *testing.T) {
	var b sendBacklog
	start := time.Now()
	for i := range 20 {
		b.note(start.Add(time.Duration(i)*5*time.Millisecond), 1200)
	}
	now := start.Add(100 * time.Millisecond)
	if got := b.estimate(now, 24_000, 125*time.Millisecond); got != 0 {
		t.Fatalf("backlog = %d bytes on a clear 125 ms path, want 0", got)
	}
	// The same bytes on a 10 ms path should have been acknowledged long ago: only the packet sent
	// 5 ms before now may still be on its way.
	var near sendBacklog
	for i := range 20 {
		near.note(start.Add(time.Duration(i)*5*time.Millisecond), 1200)
	}
	if got := near.estimate(now, 24_000, 10*time.Millisecond); got != 22_800 {
		t.Fatalf("backlog = %d bytes on a 10 ms path, want 22800", got)
	}
}

// A link that congests raises the round trip. The path's delay stays the shortest one seen, so
// the bytes held by the queue count.
func TestSendBacklogCountsTheQueueOfACongestedLink(t *testing.T) {
	var b sendBacklog
	start := time.Now()
	b.estimate(start, 0, 20*time.Millisecond)
	for i := range 40 {
		b.note(start.Add(time.Duration(i)*10*time.Millisecond), 1000)
	}
	now := start.Add(400 * time.Millisecond)
	if got := b.estimate(now, 40_000, 400*time.Millisecond); got != 39_000 {
		t.Fatalf("backlog = %d bytes behind a congested link, want 39000", got)
	}
}

// Before the first round trip is measured there is nothing to tell the two apart by.
func TestSendBacklogCountsEverythingUntilTheRoundTripIsKnown(t *testing.T) {
	var b sendBacklog
	now := time.Now()
	b.note(now, 5000)
	if got := b.estimate(now, 5000, 0); got != 5000 {
		t.Fatalf("backlog = %d bytes with no round trip yet, want 5000", got)
	}
}

// A voice call never asks for the backlog; the packets it notes are still forgotten.
func TestSendBacklogForgetsOldPackets(t *testing.T) {
	var b sendBacklog
	start := time.Now()
	for i := range 10_000 {
		b.note(start.Add(time.Duration(i)*20*time.Millisecond), 160)
	}
	if len(b.sent) > 51 {
		t.Fatalf("%d packets remembered, want one second of them (51)", len(b.sent))
	}
}

// delayedConn hands every datagram on after a delay, as a distant relay would get it. With swap
// on, one large datagram in four arrives behind the one sent after it.
type delayedConn struct {
	net.PacketConn
	delay time.Duration
	out   chan delayedPacket
	swap  atomic.Bool
}

type delayedPacket struct {
	at   time.Time
	data []byte
	to   net.Addr
}

func newDelayedConn(c net.PacketConn, delay time.Duration) *delayedConn {
	d := &delayedConn{PacketConn: c, delay: delay, out: make(chan delayedPacket, 4096)}
	go func() {
		var held *delayedPacket
		for n := 0; ; n++ {
			p, ok := <-d.out
			if !ok {
				return
			}
			time.Sleep(time.Until(p.at))
			if d.swap.Load() && held == nil && n%4 == 0 && len(p.data) > 500 {
				held = &p
				continue
			}
			if _, err := c.WriteTo(p.data, p.to); err != nil {
				return
			}
			if held != nil {
				if _, err := c.WriteTo(held.data, held.to); err != nil {
					return
				}
				held = nil
			}
		}
	}()
	return d
}

func (d *delayedConn) WriteTo(b []byte, to net.Addr) (int, error) {
	d.out <- delayedPacket{at: time.Now().Add(d.delay), data: append([]byte(nil), b...), to: to}
	return len(b), nil
}

// serveRelay accepts one media channel on a loopback port and reads it until it closes, counting
// the packets in received.
func serveRelay(t *testing.T, received *atomic.Int64) *net.UDPAddr {
	t.Helper()
	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		t.Fatal(err)
	}
	l, err := dtls.ListenWithOptions("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)},
		dtls.WithCertificates(cert), dtls.WithInsecureSkipVerify(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		assoc, err := sctp.Server(sctp.Config{NetConn: conn, LoggerFactory: logging.NewDefaultLoggerFactory()})
		if err != nil {
			return
		}
		stream, err := assoc.OpenStream(0, sctp.PayloadTypeWebRTCBinary)
		if err != nil {
			return
		}
		dc, err := datachannel.Client(stream, mediaDataChannelConfig())
		if err != nil {
			return
		}
		buf := make([]byte, 2000)
		for {
			if _, err := dc.Read(buf); err != nil {
				return
			}
			if received != nil {
				received.Add(1)
			}
		}
	}()
	return l.Addr().(*net.UDPAddr)
}

// A relay 120 ms away holds more than 15000 bytes of a 1.5 Mbit/s video on the road at any
// moment. That is no congestion: read as such, it had every picture but the keyframes dropped.
func TestDistantRelayIsNotReadAsCongested(t *testing.T) {
	ch, err := ConnectRelayMedia(serveRelay(t, nil), WithPacketConn(func(*net.UDPAddr) (net.PacketConn, error) {
		c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		return newDelayedConn(c, 120*time.Millisecond), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ch.Close() }()

	packet := make([]byte, 1000)
	tick := time.NewTicker(5 * time.Millisecond) // 1.6 Mbit/s
	defer tick.Stop()
	var unacknowledged, backlog uint64
	for i := range 300 {
		<-tick.C
		if _, err := ch.Send(packet); err != nil {
			t.Fatal(err)
		}
		if i >= 100 { // the round trip is known by now
			unacknowledged = max(unacknowledged, ch.dc.BufferedAmount())
			backlog = max(backlog, ch.BufferedAmount())
		}
	}
	if unacknowledged <= 15_000 {
		t.Fatalf("only %d bytes were on the road: the test no longer covers a distant relay", unacknowledged)
	}
	if backlog > 15_000 {
		t.Fatalf("a clear path reads as %d bytes of backlog", backlog)
	}
}

// A path that swaps two packets now and then loses none, however far the relay is. Told to skip
// what was still on the road, the relay threw the later one of each pair away.
func TestSwappedPacketsReachADistantRelay(t *testing.T) {
	var received atomic.Int64
	var path *delayedConn
	ch, err := ConnectRelayMedia(serveRelay(t, &received), WithPacketConn(func(*net.UDPAddr) (net.PacketConn, error) {
		c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		path = newDelayedConn(c, 60*time.Millisecond)
		return path, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ch.Close() }()
	path.swap.Store(true)

	const packets = 400
	packet := make([]byte, 900)
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for range packets {
		<-tick.C
		if _, err := ch.Send(packet); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(2 * time.Second); received.Load() < packets-1 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	// The last packet may stay held, with nothing after it to be swapped with.
	if got := received.Load(); got < packets-1 {
		t.Fatalf("the relay got %d of %d packets over a path that loses none", got, packets)
	}
}

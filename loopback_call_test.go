package meowcaller

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/datachannel"
	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/pion/logging"
	"github.com/pion/sctp"
	"github.com/purpshell/meowcaller/relay"
	"github.com/rs/zerolog"
)

// startLoopbackRelay stands in for WhatsApp's relay: it takes the media channels of the two
// sides of one call and hands each one's packets, STUN aside, to the other.
func startLoopbackRelay(t *testing.T) *net.UDPAddr {
	t.Helper()
	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := dtls.ListenWithOptions("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)},
		dtls.WithCertificates(cert), dtls.WithInsecureSkipVerify(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var mu sync.Mutex
	var sides []*datachannel.DataChannel
	serve := func(conn net.Conn) {
		loggers := logging.NewDefaultLoggerFactory()
		assoc, err := sctp.Server(sctp.Config{NetConn: conn, LoggerFactory: loggers})
		if err != nil {
			return
		}
		stream, err := assoc.OpenStream(0, sctp.PayloadTypeWebRTCBinary)
		if err != nil {
			return
		}
		own, err := datachannel.Client(stream, &datachannel.Config{
			ChannelType: datachannel.ChannelTypeReliableUnordered, Negotiated: true, LoggerFactory: loggers,
		})
		if err != nil {
			return
		}
		mu.Lock()
		sides = append(sides, own)
		mu.Unlock()
		buf := make([]byte, 2000)
		for {
			n, err := own.Read(buf)
			if err != nil {
				return
			}
			if n == 0 || relay.ClassifyRelayPacket(buf[:n]) == relay.RelayPacketStun {
				continue
			}
			mu.Lock()
			for _, side := range sides {
				if side != own {
					_, _ = side.WriteDataChannel(buf[:n], false)
				}
			}
			mu.Unlock()
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener.Addr().(*net.UDPAddr)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) count(message string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), message)
}

type countingVideoSink struct{ frames atomic.Int64 }

func (s *countingVideoSink) WriteVideo([]byte) error { s.frames.Add(1); return nil }
func (s *countingVideoSink) Close() error            { return nil }

// startLoopbackSide runs one side's whole media loop against the relay at addr.
func startLoopbackSide(t *testing.T, addr *net.UDPAddr, self, peer string, sendsVideo, inbound bool) (*Call, *syncBuffer) {
	t.Helper()
	const callID = "00112233445566778899AABBCCDDEEFF"
	logs := &syncBuffer{}
	e := newEngine(&Client{log: zerolog.New(logs).Level(zerolog.DebugLevel)})
	call := &Call{eng: e, id: callID, phase: CallPhaseActive}
	e.mu.Lock()
	m := e.entry(callID)
	m.call = call
	m.localVideo, m.remoteVideo = sendsVideo, !sendsVideo
	e.mu.Unlock()
	data := &relayData{
		relayKeyASCII: []byte("loopback"),
		relayTokens:   [][]byte{[]byte("token")},
		endpoints:     []relayEndpoint{{relayName: "loopback", addresses: []relayAddress{{ipv4: "127.0.0.1", port: uint16(addr.Port)}}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = e.runMedia(ctx, callID, call, iota32(), self, peer, data, inbound) }()
	return call, logs
}

func waitUntil(t *testing.T, limit time.Duration, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A call that receives video and sends none, as an agent with no face reading a camera: the
// peer must still hear how its video arrives.
func TestCallReceivingOnlyVideoReportsIt(t *testing.T) {
	const viewerLID, cameraLID = "111111111111111:0@lid", "222222222222222:0@lid"
	addr := startLoopbackRelay(t)
	viewer, _ := startLoopbackSide(t, addr, viewerLID, cameraLID, false, false)
	camera, _ := startLoopbackSide(t, addr, cameraLID, viewerLID, true, true)
	sink := &countingVideoSink{}
	viewer.ReceiveVideo(sink)

	idr := []byte{0, 0, 0, 1, 0x67, 0x42, 0, 0x1f, 0, 0, 0, 1, 0x68, 0xce, 6, 0xe2, 0, 0, 0, 1, 0x65, 1, 2, 3}
	stop := make(chan struct{})
	streaming := make(chan struct{})
	go func() {
		defer close(streaming)
		for {
			_ = camera.SendVideoWithDuration(idr, 20*time.Millisecond)
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	defer func() { close(stop); <-streaming }()

	waitUntil(t, 10*time.Second, "the first video frame", func() bool { return sink.frames.Load() > 0 })
	waitUntil(t, 4*time.Second, "the report about the video", func() bool { return camera.MediaStats().HasRemoteVideo })
	if viewer.IsSendingVideo() {
		t.Fatal("the viewer sent video")
	}
}

// Two losses closer together than the spacing between requests: the second is still asked for.
func TestKeyframeRequestInsideTheIntervalReachesThePeer(t *testing.T) {
	const viewerLID, cameraLID = "111111111111111:0@lid", "222222222222222:0@lid"
	addr := startLoopbackRelay(t)
	viewer, _ := startLoopbackSide(t, addr, viewerLID, cameraLID, false, false)
	camera, cameraLogs := startLoopbackSide(t, addr, cameraLID, viewerLID, true, true)
	sink := &countingVideoSink{}
	viewer.ReceiveVideo(sink)

	idr := []byte{0, 0, 0, 1, 0x67, 0x42, 0, 0x1f, 0, 0, 0, 1, 0x68, 0xce, 6, 0xe2, 0, 0, 0, 1, 0x65, 1, 2, 3}
	waitUntil(t, 10*time.Second, "the first video frame", func() bool {
		_ = camera.SendVideoWithDuration(idr, 20*time.Millisecond)
		return sink.frames.Load() > 0
	})
	// The camera has gone quiet, so nothing answers either request.
	asked := func() int { return cameraLogs.count("peer requested a video keyframe") }
	before := asked()
	if err := viewer.RequestVideoKeyframe(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "the first request", func() bool { return asked() == before+1 })
	if err := viewer.RequestVideoKeyframe(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "the request made inside the interval", func() bool { return asked() == before+2 })
	time.Sleep(2 * videoPLIInterval)
	if got := asked(); got != before+2 {
		t.Fatalf("%d requests arrived, want 2", got-before)
	}
}

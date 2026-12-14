package meowcaller

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/purpshell/meowcaller/rtp"
)

type recordingVideoChannel struct{ packets [][]byte }

func (c *recordingVideoChannel) Send(packet []byte) (int, error) {
	c.packets = append(c.packets, append([]byte(nil), packet...))
	return len(packet), nil
}

func (c *recordingVideoChannel) BufferedAmount() uint64 { return 0 }

func nackFor(mediaSsrc uint32, first, following uint16) []byte {
	nack := []byte{0x81, rtp.RtcpPtRtpfb, 0, 3}
	nack = binary.BigEndian.AppendUint32(nack, 0x01020304)
	nack = binary.BigEndian.AppendUint32(nack, mediaSsrc)
	nack = binary.BigEndian.AppendUint16(nack, first)
	return binary.BigEndian.AppendUint16(nack, following)
}

func TestRtcpNackedSequencesReadsTheRowAndItsBitmask(t *testing.T) {
	got := rtp.RtcpNackedSequences(nackFor(7, 100, 0b101), 7)
	want := []uint16{100, 101, 103}
	if len(got) != len(want) {
		t.Fatalf("sequences = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sequences = %v, want %v", got, want)
		}
	}
	if other := rtp.RtcpNackedSequences(nackFor(8, 100, 0), 7); len(other) != 0 {
		t.Fatalf("a NACK about another stream named %v", other)
	}
}

func TestSentVideoHistoryBoundsResendsAndForgetsOldPackets(t *testing.T) {
	var h sentVideoHistory
	packet := func(seq uint16) []byte { return []byte{0x80, 97, byte(seq >> 8), byte(seq)} }
	start := uint16(65530)
	for i := 0; i < sentVideoHistorySize+10; i++ {
		h.record(packet(start + uint16(i))) // wraps past 65535
	}
	if h.resend(start) != nil {
		t.Fatal("a packet older than the history was sent again")
	}
	held := start + 10
	for i := 0; i < maxVideoResends; i++ {
		if got := h.resend(held); !bytes.Equal(got, packet(held)) {
			t.Fatalf("resend %d of a held packet = %v", i+1, got)
		}
	}
	if h.resend(held) != nil {
		t.Fatal("one packet was sent again more than the bound")
	}
	if h.resend(held+uint16(sentVideoHistorySize)) != nil {
		t.Fatal("a packet never sent was sent again")
	}
}

func TestVideoSenderAnswersANackWithTheSamePacket(t *testing.T) {
	pipe, err := NewMediaPipeline(iota32(), "111111111111111:0@lid", "222222222222222:0@lid", 0x55667788, FrameSamples)
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	ch := &recordingVideoChannel{}
	sender := &videoSender{
		pipe: pipe, stream: rtp.NewVideoRtpStream(0x55667788, 4500), ch: ch,
		active: true, keyframeRequired: true,
	}
	sender.send([]byte{0, 0, 0, 1, 0x65, 1, 2, 3}, 50*time.Millisecond)
	sender.send([]byte{0, 0, 0, 1, 0x41, 1, 2, 3}, 50*time.Millisecond)
	if len(ch.packets) != 2 {
		t.Fatalf("sent %d packets, want 2", len(ch.packets))
	}
	lost := ch.packets[1]
	sequence := binary.BigEndian.Uint16(lost[2:4])

	sender.resend([]uint16{sequence, sequence + 50})
	if len(ch.packets) != 3 || !bytes.Equal(ch.packets[2], lost) {
		t.Fatalf("after the NACK the wire has %d packets; the third must be the lost one, byte for byte", len(ch.packets))
	}

	sender.inGroup = func() bool { return true }
	sender.send([]byte{0, 0, 0, 1, 0x41, 1, 2, 3}, 50*time.Millisecond)
	groupSequence := binary.BigEndian.Uint16(ch.packets[3][2:4])
	sender.resend([]uint16{groupSequence})
	if len(ch.packets) != 4 {
		t.Fatal("a group call answered a NACK")
	}

	sender.disable()
	sender.resend([]uint16{sequence})
	if len(ch.packets) != 4 {
		t.Fatal("video that is off the wire answered a NACK")
	}
}

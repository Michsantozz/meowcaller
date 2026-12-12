package rtp

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

// A plaintext RTP packet with the video header shape: V=2, X=1, a three-word extension (a
// 28-byte header), PT 97, and payload bytes of payload.
func fecVideoPacket(sequence uint16, timestamp uint32, marker bool, payload int) []byte {
	packet := []byte{0x90, 97}
	if marker {
		packet[1] |= 0x80
	}
	packet = binary.BigEndian.AppendUint16(packet, sequence)
	packet = binary.BigEndian.AppendUint32(packet, timestamp)
	packet = binary.BigEndian.AppendUint32(packet, 0x2da04dd6)
	packet = append(packet, 0xde, 0xbe, 0, 3)
	packet = append(packet, 0x30, 0x03, 0x51, 0x2e, 0x2a, 0x61, 0, 0x2b, 0x91, 0x0f, 0xf5, 0)
	for i := 0; i < payload; i++ {
		packet = append(packet, byte(i)*31+byte(sequence))
	}
	return packet
}

// An iPhone's first repair packet of a call, as its header was logged: it covered video sequence
// numbers 1 to 7 and began 10 61 03 e3, with a 1015-byte payload.
func TestFECRepairHeaderMatchesAnIPhonesPackets(t *testing.T) {
	shapes := []struct {
		sequence  uint16
		timestamp uint32
		marker    bool
		payload   int
	}{
		{1, 469350, false, 861}, {2, 469350, true, 860}, {3, 474570, false, 543}, {4, 474570, true, 543},
		{5, 480510, true, 979}, {6, 486900, false, 515}, {7, 486900, true, 514},
	}
	var packets [][]byte
	for _, s := range shapes {
		packets = append(packets, fecVideoPacket(s.sequence, s.timestamp, s.marker, s.payload))
	}
	payload := EncodeFECPayload(packets)
	if got := hex.EncodeToString(payload[:4]); got != "106103e3" {
		t.Fatalf("repair header starts %s, want 106103e3", got)
	}
	if len(payload) != 1015 {
		t.Fatalf("repair payload is %d bytes, want 1015", len(payload))
	}
	if got := hex.EncodeToString(payload[8:20]); got != "010000002da04dd60001ff00" {
		t.Fatalf("stream block is %s", got)
	}
}

// rebuild XORs a repair payload with every packet of its group but one, as a receiver does.
func rebuild(repair []byte, received [][]byte, lost uint16) []byte {
	head := []byte{repair[0] & 0x3f, repair[1], 0, 0, repair[4], repair[5], repair[6], repair[7]}
	length := binary.BigEndian.Uint16(repair[2:4])
	body := append([]byte(nil), repair[fecHeaderLen:]...)
	for _, packet := range received {
		for i := range head {
			if i != 2 && i != 3 {
				head[i] ^= packet[i]
			}
		}
		length ^= uint16(len(packet) - rtpFixedLen)
		for i, b := range packet[rtpFixedLen:] {
			body[i] ^= b
		}
	}
	out := []byte{0x80 | head[0], head[1]}
	out = binary.BigEndian.AppendUint16(out, lost)
	out = append(out, head[4:8]...)
	out = append(out, repair[12:16]...)
	return append(out, body[:length]...)
}

func TestFECSenderRebuildsAnyBurstOfDepthLosses(t *testing.T) {
	sender := NewVideoFECSender(DefaultVideoFECConfig())
	var sent [][]byte
	repairs := map[int][][]byte{} // index of the packet a span closed on -> its repair payloads
	sequence := uint16(65530)     // wraps inside the run
	for frame, size := range []int{1, 2, 40, 3, 1, 1, 9, 16, 2} {
		sender.BeginAccessUnit(size)
		for i := 0; i < size; i++ {
			packet := fecVideoPacket(sequence, uint32(frame)*4500, i == size-1, 200+int(sequence%700))
			sequence++
			sent = append(sent, packet)
			if out := sender.Push(packet); len(out) > 0 {
				repairs[len(sent)-1] = out
			}
		}
	}
	if len(repairs) == 0 {
		t.Fatal("no span closed")
	}
	media, fec := 0, 0
	for end, out := range repairs {
		for _, repair := range out {
			fec++
			base := binary.BigEndian.Uint16(repair[16:18])
			mask := binary.BigEndian.Uint16(repair[18:20])
			if mask&0x8000 == 0 {
				t.Fatalf("span ending at %d: mask %04x is longer than two bytes", end, mask)
			}
			var group [][]byte
			for i := 0; i < fecMaxGroup; i++ {
				if mask&(1<<(14-i)) == 0 {
					continue
				}
				for _, packet := range sent {
					if binary.BigEndian.Uint16(packet[2:4]) == base+uint16(i) {
						group = append(group, packet)
					}
				}
			}
			media += len(group)
			// Lose each member in turn: the others and the repair rebuild it byte for byte.
			for lost := range group {
				var received [][]byte
				for i, packet := range group {
					if i != lost {
						received = append(received, packet)
					}
				}
				want := group[lost]
				if got := rebuild(repair, received, binary.BigEndian.Uint16(want[2:4])); !bytes.Equal(got, want) {
					t.Fatalf("span ending at %d: packet %d of its group was not rebuilt", end, lost)
				}
			}
		}
	}
	if fec*2 > media {
		t.Fatalf("%d repair packets for %d video packets: more than half", fec, media)
	}
}

func TestFECSenderHalvesItsGroupUnderLoss(t *testing.T) {
	sender := NewVideoFECSender(DefaultVideoFECConfig())
	if got := sender.GroupSize(); got != 8 {
		t.Fatalf("clean group is %d, want 8", got)
	}
	sender.ObserveLoss(6)
	if got := sender.GroupSize(); got != 4 {
		t.Fatalf("lossy group is %d, want 4", got)
	}
	sender.ObserveLoss(5)
	if got := sender.GroupSize(); got != 8 {
		t.Fatalf("group at the threshold is %d, want 8", got)
	}
}

func TestVideoFECHeaderDropsTheFrameInformation(t *testing.T) {
	frame := uint16(7)
	last := &RtpHeader{Marker: true, PayloadType: RtpPayloadTypeH264, SequenceNumber: 9, Timestamp: 0x01020304, Ssrc: 1,
		VideoExtension: &VideoRtpExtension{MediaFrameInfo: 1, FrameNumber: &frame, InitialBandwidth: 0x2e2a, ShortOffset: 0x2b, TransportSequence: 0x0ff5}}
	got := hex.EncodeToString(EncodeVideoFECHeader(last, 0xaabbccdd, 1))
	if want := "90e7000101020304aabbccdddebe0003512e2a61002b910ff5000000"; got != want {
		t.Fatalf("header is %s, want %s", got, want)
	}
}

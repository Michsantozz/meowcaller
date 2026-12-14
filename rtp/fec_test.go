package rtp

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"slices"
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
		sender.BeginAccessUnit(size, 0)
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

// The receiving half: ported from whatsapp-rust's fec.rs tests.
// https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/voip/fec.rs#L653-L785

func fecBit(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// writeFECHeader encodes h with the shortest mask that holds its highest protected packet, as
// whatsapp-rust's FecHeader::write_into does: nil for an empty mask or one past the 109 packets
// the longest mask names.
func writeFECHeader(h FECHeader) []byte {
	highest := -1
	for bit := 0; bit < 128; bit++ {
		if h.Mask[bit/64]>>(bit%64)&1 != 0 {
			highest = bit
		}
	}
	blocks, capacity := 0, 0
	for i, width := range fecMaskBlockBits {
		capacity += width
		if highest >= 0 && highest < capacity {
			blocks = i + 1
			break
		}
	}
	if blocks == 0 {
		return nil
	}
	out := []byte{fecBit(h.Padding)<<5 | fecBit(h.Extension)<<4 | h.CSRCCount&0x0f, fecBit(h.Marker)<<7 | h.PayloadType&0x7f}
	out = binary.BigEndian.AppendUint16(out, h.Length)
	out = binary.BigEndian.AppendUint32(out, h.Timestamp)
	out = append(out, 1, 0, 0, 0)
	out = binary.BigEndian.AppendUint32(out, h.ProtectedSSRC)
	out = binary.BigEndian.AppendUint16(out, h.SequenceBase)
	// A bit string, k bit first in each block, most significant bit first.
	mask := make([]byte, fecMaskLens[blocks-1])
	position, index := 0, 0
	for block, width := range fecMaskBlockBits[:blocks] {
		if block+1 == blocks {
			mask[position/8] |= 0x80 >> (position % 8)
		}
		position++
		for i := 0; i < width; i++ {
			if h.Mask[index/64]>>(index%64)&1 != 0 {
				mask[position/8] |= 0x80 >> (position % 8)
			}
			position++
			index++
		}
	}
	return append(out, mask...)
}

func TestFECHeaderOfAnIPhoneNamesItsBaseAsBitZero(t *testing.T) {
	// An iPhone's repair packet named base 9 and mask 0xff00 and carried packet 15's timestamp;
	// the other fields here are illustrative.
	header, err := hex.DecodeString("00e100000007fc56")
	if err != nil {
		t.Fatal(err)
	}
	header = append(header, 1, 0, 0, 0)
	header = binary.BigEndian.AppendUint32(header, 0x01020304)
	header = binary.BigEndian.AppendUint16(header, 9)
	header = append(header, 0xff, 0x00)
	parsed, length, ok := ParseFECHeader(header)
	if !ok || length != 20 {
		t.Fatalf("parse = (%d, %v), want (20, true)", length, ok)
	}
	if parsed.SequenceBase != 9 || parsed.Timestamp != 523350 || parsed.ProtectedSSRC != 0x01020304 {
		t.Fatalf("parsed %+v", parsed)
	}
	if got, want := parsed.Protected(), []uint16{9, 10, 11, 12, 13, 14, 15}; !slices.Equal(got, want) {
		t.Fatalf("protected %v, want %v", got, want)
	}
	if !parsed.Marker || parsed.PayloadType != 97 {
		t.Fatalf("marker %v, payload type %d", parsed.Marker, parsed.PayloadType)
	}
	if got := writeFECHeader(parsed); !bytes.Equal(got, header) {
		t.Fatalf("re-encoded %x, want %x", got, header)
	}
}

func TestFECHeadersRoundTripThroughEveryMaskLength(t *testing.T) {
	for _, c := range []struct {
		mask   [2]uint64
		length int
	}{
		{[2]uint64{1, 0}, 20},
		{[2]uint64{1<<15 - 1, 0}, 20},
		{[2]uint64{1 << 15, 0}, 24},
		{[2]uint64{1<<46 - 1, 0}, 24},
		{[2]uint64{1 << 46, 0}, 32},
		{[2]uint64{^uint64(0), 1<<45 - 1}, 32},
		{[2]uint64{0b1010_0110 | 1<<40, 1 << 36}, 32},
	} {
		header := FECHeader{
			Padding: true, CSRCCount: 3, Marker: true, PayloadType: 97, Length: 0x1234,
			Timestamp: 0xdeadbeef, ProtectedSSRC: 0x01020304, SequenceBase: 65530, Mask: c.mask,
		}
		out := writeFECHeader(header)
		if len(out) != c.length {
			t.Fatalf("mask %x encoded to %d bytes, want %d", c.mask, len(out), c.length)
		}
		parsed, length, ok := ParseFECHeader(out)
		if !ok || length != c.length || parsed != header {
			t.Fatalf("mask %x parsed (%+v, %d, %v), want (%+v, %d, true)", c.mask, parsed, length, ok, header, c.length)
		}
	}
	if writeFECHeader(FECHeader{Mask: [2]uint64{0, 1 << 45}}) != nil {
		t.Fatal("a mask past 109 packets was encoded")
	}
}

func TestFECHeaderRejectsWhatItCannotRead(t *testing.T) {
	good := writeFECHeader(FECHeader{ProtectedSSRC: 1, SequenceBase: 1, Mask: [2]uint64{1 << 20, 0}})
	if _, _, ok := ParseFECHeader(good); !ok {
		t.Fatal("a two-block mask did not parse")
	}
	for name, mutate := range map[string]func([]byte) []byte{
		"retransmission":       func(b []byte) []byte { b[0] |= 0x80; return b },
		"fixed offset":         func(b []byte) []byte { b[0] |= 0x40; return b },
		"two streams":          func(b []byte) []byte { b[8] = 2; return b },
		"mask cut short":       func(b []byte) []byte { return b[:len(b)-1] },
		"no final k bit":       func(b []byte) []byte { b[18+2] &^= 0x80; return b[:18+6] },
		"shorter than a block": func(b []byte) []byte { return b[:19] },
	} {
		if _, _, ok := ParseFECHeader(mutate(bytes.Clone(good))); ok {
			t.Fatalf("%s: parsed", name)
		}
	}
}

func TestFECFullGroupHasAnAllOnesMaskAndWrapsItsSequenceNumbers(t *testing.T) {
	var packets [][]byte
	for i := 0; i < 15; i++ {
		packets = append(packets, fecVideoPacket(uint16(65530+i), 9000, i == 14, 100+i))
	}
	payload := EncodeFECPayload(packets)
	if !bytes.Equal(payload[18:20], []byte{0xff, 0xff}) {
		t.Fatalf("mask %x, want ffff", payload[18:20])
	}
	header, _, ok := ParseFECHeader(payload)
	if !ok {
		t.Fatal("the repair header did not parse")
	}
	protected := header.Protected()
	if len(protected) != 15 || protected[0] != 65530 || protected[14] != 8 {
		t.Fatalf("protected %v, want 65530 through 8", protected)
	}
}

func TestFECRecoversAnyOneLostPacketByteForByte(t *testing.T) {
	var packets [][]byte
	for i := 0; i < 9; i++ {
		packets = append(packets, fecVideoPacket(uint16(700+i), uint32(3000*(i/3)), i%3 == 2, 40+97*i))
	}
	// Padding and a CSRC change the P and CC bits, which come back from the parity too.
	packets[4][0] |= 0x20
	packets[6][0] = packets[6][0]&0xf0 | 0x01
	payload := EncodeFECPayload(packets)
	for lost := range packets {
		var received [][]byte
		for i, packet := range packets {
			if i != lost {
				received = append(received, packet)
			}
		}
		got, ok := RecoverFECPacket(payload, received)
		if !ok || !bytes.Equal(got, packets[lost]) {
			t.Fatalf("packet %d: rebuilt (%x, %v), want %x", lost, got, ok, packets[lost])
		}
	}
	if _, ok := RecoverFECPacket(payload, packets[2:]); ok {
		t.Fatal("rebuilt with two packets missing")
	}
	if _, ok := RecoverFECPacket(payload, packets); ok {
		t.Fatal("rebuilt with nothing missing")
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

// fecTimedRepair is one repair packet of a timed run: the packets it protects and how long the
// oldest of them waited for it.
type fecTimedRepair struct {
	protected []uint16
	waitedMs  uint64
}

// fecTimedRun sends frames access units of perFrame packets, intervalMs apart.
func fecTimedRun(sender *VideoFECSender, frames, perFrame int, intervalMs uint64) (repairs []fecTimedRepair, media int) {
	sentAt := map[uint16]uint64{}
	sequence := uint16(100)
	for frame := 0; frame < frames; frame++ {
		now := uint64(frame) * intervalMs
		sender.BeginAccessUnit(perFrame, now)
		for i := 0; i < perFrame; i++ {
			packet := fecVideoPacket(sequence, uint32(frame)*4500, i == perFrame-1, 300)
			sentAt[sequence] = now
			sequence++
			media++
			for _, repair := range sender.Push(packet) {
				header, _, _ := ParseFECHeader(repair)
				protected := header.Protected()
				repairs = append(repairs, fecTimedRepair{protected: protected, waitedMs: now - sentAt[protected[0]]})
			}
		}
	}
	return repairs, media
}

// At a low packet rate a full span takes far longer to fill than a receiver holds a gap: one
// packet per picture at 17 pictures per second fills a 16-packet span in almost a second. The
// span closes in time instead, and no packet is left without a repair packet.
func TestFECSenderClosesASlowStreamsSpanBeforeTheReceiverGivesUp(t *testing.T) {
	for _, perFrame := range []int{1, 2, 4} {
		sender := NewVideoFECSender(DefaultVideoFECConfig())
		// The first picture closes alone, with no interval measured yet; the rest go in pairs.
		repairs, media := fecTimedRun(sender, 41, perFrame, 59)
		protected := map[uint16]int{}
		for _, repair := range repairs {
			if repair.waitedMs >= FECHoldMs {
				t.Fatalf("%d per picture: a repair packet came %d ms after its first packet", perFrame, repair.waitedMs)
			}
			for _, sequence := range repair.protected {
				protected[sequence]++
			}
		}
		if len(protected) != media {
			t.Fatalf("%d per picture: %d of %d packets have a repair packet", perFrame, len(protected), media)
		}
		for sequence, times := range protected {
			if times != 1 {
				t.Fatalf("%d per picture: packet %d is in %d groups", perFrame, sequence, times)
			}
		}
	}
}

// A span closed short keeps the share of repair packets the config asks for: one per group's
// worth of packets, interleaved once there is more than one.
func TestFECSenderSizesAShortSpansRepairToItsPackets(t *testing.T) {
	// Two pictures of four packets fit the time a span may stay open: eight packets, one group
	// on a clean path.
	sender := NewVideoFECSender(DefaultVideoFECConfig())
	repairs, media := fecTimedRun(sender, 41, 4, 59)
	// The first picture closes alone, with no interval measured yet.
	if got, want := len(repairs), 1+(media-4)/8; got != want {
		t.Fatalf("clean path: %d repair packets for %d packets, want %d", got, media, want)
	}
	for _, repair := range repairs[1:] {
		if len(repair.protected) != 8 {
			t.Fatalf("clean path: a repair packet protects %d packets, want 8", len(repair.protected))
		}
	}

	// Under loss the group is four: the same eight packets make two interleaved groups.
	sender = NewVideoFECSender(DefaultVideoFECConfig())
	sender.ObserveLoss(6)
	repairs, _ = fecTimedRun(sender, 41, 4, 59)
	for _, repair := range repairs[1:] {
		if len(repair.protected) != 4 || repair.protected[1] != repair.protected[0]+2 {
			t.Fatalf("lossy path: a repair packet protects %v, want four packets two apart", repair.protected)
		}
	}
}

// A config with no limit waits for a full span, as before.
func TestFECSenderWithNoSpanLimitWaitsForAFullSpan(t *testing.T) {
	config := DefaultVideoFECConfig()
	config.MaxSpanMs = 0
	sender := NewVideoFECSender(config)
	repairs, _ := fecTimedRun(sender, 32, 1, 59)
	if len(repairs) != 4 {
		t.Fatalf("%d repair packets, want 4", len(repairs))
	}
	for _, repair := range repairs {
		if len(repair.protected) != 8 {
			t.Fatalf("a repair packet protects %d packets, want 8", len(repair.protected))
		}
	}
}

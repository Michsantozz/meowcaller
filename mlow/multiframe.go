package mlow

import (
	"errors"
	"fmt"
)

// MLow's multiframe envelope: several complete MLow packets carried in one RTP payload.
// The phone reaches a packet longer than its frame length this way (a video call's audio
// packs two 60 ms frames per packet). Its indicator byte is unreachable as a real TOC (bit 7
// is SID and bit 1 is FEC, which a SID frame never carries), so a decoder that does not check
// for it first reads every envelope as a SID and emits comfort noise: a silent call with no
// error anywhere.

// multiframeMaxFrames is the most frames the real parser accepts in one envelope.
const multiframeMaxFrames = 18

// multiframeCountMask selects the frame count bits of the count byte.
const multiframeCountMask = 0x3f

// multiframePaddingFlag marks Opus-style padding after the count byte.
const multiframePaddingFlag = 0x40

var (
	ErrMultiframeTruncated     = errors.New("mlow multiframe: the envelope ended before its header did")
	ErrMultiframeLengthOverrun = errors.New("mlow multiframe: a declared frame length runs past the end of the envelope")
	ErrMultiframeEmptySubFrame = errors.New("mlow multiframe: a sub-frame is empty")
)

// isMultiframe reports whether payload is a multiframe envelope rather than a single MLow
// frame. It must be checked before the TOC is read.
func isMultiframe(payload []byte) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/wacore/src/voip/mlow/multiframe.rs#L42-L45
	return len(payload) >= 2 && payload[0]&0xC0 != 0xC0 && payload[0]&0x82 == 0x82
}

// splitMultiframe splits one envelope into the complete MLow packets it carries, in
// transmission order (the envelope's RTP timestamp belongs to the last one). The returned
// slices borrow payload.
func splitMultiframe(payload []byte) ([][]byte, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/fd85f44e3f62ca9ddea4ad5ad98a884642e6d7f0/wacore/src/voip/mlow/multiframe.rs#L56-L129
	if len(payload) < 2 {
		return nil, ErrMultiframeTruncated
	}
	countByte := payload[1]
	frames := int(countByte & multiframeCountMask)
	if frames == 0 || frames > multiframeMaxFrames {
		return nil, fmt.Errorf("mlow multiframe: frame count %d is outside 1..=%d", frames, multiframeMaxFrames)
	}
	rest := payload[2:]

	// Opus padding: a run of 255s, then a final byte giving the remaining padding length.
	padding := 0
	if countByte&multiframePaddingFlag != 0 {
		for {
			if len(rest) == 0 {
				return nil, ErrMultiframeTruncated
			}
			b := rest[0]
			rest = rest[1:]
			if b == 255 {
				padding += 254
				continue
			}
			padding += int(b)
			break
		}
	}

	// One explicit length per frame except the last, which takes what is left; the same
	// one-or-two byte encoding standard Opus uses.
	lengths := make([]int, frames)
	declared := 0
	for i := 0; i < frames-1; i++ {
		if len(rest) == 0 {
			return nil, ErrMultiframeTruncated
		}
		first := rest[0]
		length := int(first)
		if first < 252 {
			rest = rest[1:]
		} else {
			if len(rest) < 2 {
				return nil, ErrMultiframeTruncated
			}
			length = int(first) + int(rest[1])*4
			rest = rest[2:]
		}
		lengths[i] = length
		declared += length
	}

	bodies := len(rest) - padding
	if bodies < 0 {
		return nil, ErrMultiframeLengthOverrun
	}
	last := bodies - declared
	if last < 0 {
		return nil, ErrMultiframeLengthOverrun
	}
	if last == 0 {
		return nil, ErrMultiframeEmptySubFrame
	}
	lengths[frames-1] = last

	out := make([][]byte, 0, frames)
	cursor := rest
	for _, length := range lengths {
		if length == 0 {
			return nil, ErrMultiframeEmptySubFrame
		}
		if length > len(cursor) {
			return nil, ErrMultiframeLengthOverrun
		}
		out = append(out, cursor[:length])
		cursor = cursor[length:]
	}
	return out, nil
}

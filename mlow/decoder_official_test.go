package mlow

import (
	"encoding/binary"
	"math"
	"os"
	"testing"
)

// TestDecodeMatchesWhatsAppsOwnDecoder decodes packets WhatsApp's own encoder made and compares
// the sound with what WhatsApp's own decoder made of them. The packets are of a synthetic
// voice, encoded with DTX off, so some are coded inactive (0x10, 0x14) and still carry sound.
//
// Fixtures: https://github.com/oxidezap/whatsapp-rust/tree/a69d3e2/wacore/src/voip/mlow/testdata
// (wasm_derived_*, MIT), derived by running WhatsApp Web's calling engine; see PROVENANCE.md there.
func TestDecodeMatchesWhatsAppsOwnDecoder(t *testing.T) {
	const frameSamples = 960
	for _, tt := range []struct {
		name, packets, sound string
		// minErrorDB is how far below the sound the error must stay.
		minErrorDB float64
	}{
		{"high rate", "wasm_derived_frames.json", "wasm_derived_ref.raw", 30},
		{"high, low, high rate", "wasm_derived_rate_switch_frames.json", "wasm_derived_rate_switch_ref.raw", 25},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var packets []string
			loadJSON(t, tt.packets, &packets)
			raw, err := os.ReadFile("testdata/" + tt.sound)
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) != len(packets)*frameSamples*2 {
				t.Fatalf("%d bytes of sound for %d packets", len(raw), len(packets))
			}
			decoder := NewMlowDecoder()
			var signal, noise float64
			inactive := 0
			for k, packet := range packets {
				payload := mustHex(t, packet)
				if !ParseSmplTOC(payload[0]).Active {
					inactive++
				}
				got := decoder.Decode(payload)
				if len(got) != frameSamples {
					t.Fatalf("packet %d decoded to %d samples", k, len(got))
				}
				for i, sample := range got {
					want := float64(int16(binary.LittleEndian.Uint16(raw[(k*frameSamples+i)*2:]))) / 32768
					signal += want * want
					noise += (float64(sample) - want) * (float64(sample) - want)
				}
			}
			if inactive == 0 {
				t.Fatal("no packet coded inactive in the fixture")
			}
			if db := 10 * math.Log10(signal/noise); db < tt.minErrorDB {
				t.Fatalf("error is %.1f dB below WhatsApp's sound, want at least %.0f", db, tt.minErrorDB)
			}
		})
	}
}

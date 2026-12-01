package main

import (
	"math"
	"testing"
)

// Each codec must turn a 20 ms 16 kHz packet into one payload and back into 320
// samples, keeping a speech-band tone at roughly its level.
func TestCodecsRoundTripPacket(t *testing.T) {
	for _, c := range offeredCodecs {
		t.Run(c.Name, func(t *testing.T) {
			enc, _ := newSIPCodec(c)
			dec, err := newSIPCodec(c)
			if err != nil {
				t.Fatal(err)
			}
			var peak float32
			for p := range 10 { // several packets so codec state settles
				in := make([]float32, packetSamples)
				for i := range in {
					in[i] = 0.5 * float32(math.Sin(2*math.Pi*400*float64(p*packetSamples+i)/16000))
				}
				payload := enc.encode(in)
				if len(payload) != 160 {
					t.Fatalf("payload %d bytes, want 160", len(payload))
				}
				out := dec.decode(payload)
				if len(out) != packetSamples {
					t.Fatalf("decoded %d samples, want %d", len(out), packetSamples)
				}
				if p >= 5 {
					for _, s := range out {
						peak = max(peak, s)
					}
				}
			}
			if peak < 0.4 || peak > 0.6 {
				t.Fatalf("400 Hz tone peak %.3f, want ~0.5", peak)
			}
		})
	}
}

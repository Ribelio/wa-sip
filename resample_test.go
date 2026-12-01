package main

import (
	"math"
	"testing"
)

func TestResampleRoundTripKeepsLengthAndLevel(t *testing.T) {
	in := make([]float32, 960) // one 60 ms WhatsApp frame
	for i := range in {
		in[i] = 0.5 * float32(math.Sin(2*math.Pi*400*float64(i)/16000))
	}
	pcm := to8k(in)
	if len(pcm) != 960 { // 480 samples × 2 bytes = three 20 ms G.711 frames
		t.Fatalf("to8k: %d bytes, want 960", len(pcm))
	}
	var u upsampler
	back := u.to16k(pcm)
	if len(back) != 960 {
		t.Fatalf("to16k: %d samples, want 960", len(back))
	}
	var peak float32
	for _, s := range back[10:] {
		peak = max(peak, s)
	}
	if peak < 0.45 || peak > 0.55 {
		t.Fatalf("400 Hz tone peak %.3f after round trip, want ~0.5", peak)
	}
	if toInt16(2) != 32767 || toInt16(-2) != -32768 {
		t.Fatal("toInt16 must clip instead of wrapping")
	}
}

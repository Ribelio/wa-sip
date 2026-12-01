package main

import (
	"encoding/binary"
	"math"
)

// WhatsApp audio is 16 kHz float32 [-1,1]; G.711 on the SIP side is 8 kHz int16 LE.
// shortcut: pair-averaging and linear interpolation, narrowband phone quality; use a
// real resampler (or G.722 to skip it) if the audio sounds muffled or aliased.

// to8k halves the rate by averaging sample pairs (a crude low-pass) and returns
// int16 little-endian PCM.
func to8k(in []float32) []byte {
	out := make([]byte, len(in)/2*2)
	for i := 0; i+1 < len(in); i += 2 {
		binary.LittleEndian.PutUint16(out[i:], uint16(toInt16((in[i]+in[i+1])/2)))
	}
	return out
}

// upsampler doubles the rate by linear interpolation, carrying the last sample
// across calls so chunk boundaries stay smooth.
type upsampler struct{ prev float32 }

func (u *upsampler) to16k(pcm []byte) []float32 {
	out := make([]float32, 0, len(pcm))
	for i := 0; i+1 < len(pcm); i += 2 {
		s := float32(int16(binary.LittleEndian.Uint16(pcm[i:]))) / 32768
		out = append(out, (u.prev+s)/2, s)
		u.prev = s
	}
	return out
}

func toInt16(f float32) int16 {
	return int16(math.Round(float64(max(-1, min(f, 32767.0/32768)) * 32768)))
}

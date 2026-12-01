package main

import (
	"fmt"

	"github.com/emiago/diago/audio"
	"github.com/emiago/diago/media"
	"github.com/gotranspile/g722"
)

// packetSamples is one 20 ms SIP packet at WhatsApp's 16 kHz; three make a meowcaller frame.
const packetSamples = 320

// sipCodec converts between WhatsApp's 16 kHz float audio and one SIP payload format.
// Instances keep codec state, so each call direction gets its own.
type sipCodec interface {
	encode(pcm []float32) []byte     // packetSamples in, one RTP payload out
	decode(payload []byte) []float32 // one RTP payload in, 16 kHz samples out
}

// offeredCodecs lists what the gateway offers the phone, best first. G.722 is 16 kHz
// like WhatsApp, so no resampling; G.711 µ-law is the fallback every phone has.
var offeredCodecs = []media.Codec{media.CodecAudioG722, media.CodecAudioUlaw}

func newSIPCodec(c media.Codec) (sipCodec, error) {
	switch c.PayloadType {
	case media.CodecAudioG722.PayloadType:
		return &g722Codec{enc: g722.NewEncoder(g722.Rate64000, 0), dec: g722.NewDecoder(g722.Rate64000, 0)}, nil
	case media.CodecAudioUlaw.PayloadType:
		return &pcmuCodec{}, nil
	}
	return nil, fmt.Errorf("unsupported codec %s", c.Name)
}

type g722Codec struct {
	enc *g722.Encoder
	dec *g722.Decoder
}

func (c *g722Codec) encode(pcm []float32) []byte {
	s := make([]int16, len(pcm))
	for i, f := range pcm {
		s[i] = toInt16(f)
	}
	out := make([]byte, len(s)/2) // 4 bits per sample at 64 kbit/s
	return out[:c.enc.Encode(out, s)]
}

func (c *g722Codec) decode(payload []byte) []float32 {
	s := make([]int16, len(payload)*2)
	s = s[:c.dec.Decode(s, payload)]
	out := make([]float32, len(s))
	for i, v := range s {
		out[i] = float32(v) / 32768
	}
	return out
}

type pcmuCodec struct{ up upsampler }

func (c *pcmuCodec) encode(pcm []float32) []byte {
	lpcm := to8k(pcm)
	out := make([]byte, len(lpcm)/2)
	n, _ := audio.EncodeUlawTo(out, lpcm)
	return out[:n]
}

func (c *pcmuCodec) decode(payload []byte) []float32 {
	lpcm := make([]byte, len(payload)*2)
	n, _ := audio.DecodeUlawTo(lpcm, payload)
	return c.up.to16k(lpcm[:n])
}

package main

import meowcaller "github.com/purpshell/meowcaller"

// ~1 s of 60 ms frames: long enough to hear your own voice come back.
const echoDelayFrames = 16

// frameQueue hands 16 kHz frames from a producer to a call. It is a meowcaller
// sink and source at once: written frames are queued and played once delay frames
// have built up. meowcaller pulls ReadFrame from a 60 ms ticker, so it must never
// block; nil means "send silence".
type frameQueue struct {
	ch     chan []float32
	delay  int
	primed bool // only touched by ReadFrame's goroutine
}

var (
	_ meowcaller.AudioSink   = (*frameQueue)(nil)
	_ meowcaller.AudioSource = (*frameQueue)(nil)
)

func newFrameQueue(delay int) *frameQueue {
	return &frameQueue{ch: make(chan []float32, max(delay, 4)*4), delay: delay}
}

func (q *frameQueue) WriteFrame(frame []float32) error {
	select {
	case q.ch <- append([]float32(nil), frame...): // copy: the caller may reuse the buffer
	default: // queue full: drop rather than build latency
	}
	return nil
}

func (q *frameQueue) ReadFrame() ([]float32, error) {
	if !q.primed {
		if len(q.ch) < q.delay {
			return nil, nil
		}
		q.primed = true
	}
	select {
	case f := <-q.ch:
		return f, nil
	default:
		return nil, nil
	}
}

func (q *frameQueue) Close() error { return nil }

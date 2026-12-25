package main

import meowcaller "github.com/purpshell/meowcaller"

const (
	// ~1 s of 60 ms frames: long enough to hear your own voice come back.
	echoDelayFrames = 16
	// Frames kept beyond the delay, 180 ms: enough for network jitter. Reader and
	// writer run at the same pace, so a backlog never drains and would delay the
	// rest of the call.
	maxBacklogFrames = 3
)

// frameQueue hands 16 kHz frames from one producer to one consumer. It is a
// meowcaller sink and source at once: written frames are queued and played once
// delay frames have built up. meowcaller pulls ReadFrame from a 60 ms ticker, so
// it must never block; nil means "send silence".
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
	return &frameQueue{ch: make(chan []float32, delay+maxBacklogFrames), delay: delay}
}

func (q *frameQueue) WriteFrame(frame []float32) error {
	frame = append([]float32(nil), frame...) // the caller may reuse the buffer
	for {
		select {
		case q.ch <- frame:
			return nil
		default:
		}
		select {
		case <-q.ch: // full: drop the oldest, so what plays is the latest speech
		default:
		}
	}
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

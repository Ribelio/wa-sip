package main

import "testing"

func TestQueueDelaysThenReplaysInOrderWithoutBlocking(t *testing.T) {
	q := newFrameQueue(3)
	for i := range 3 {
		if f, _ := q.ReadFrame(); f != nil {
			t.Fatalf("read %d: got audio before the delay filled", i)
		}
		buf := []float32{float32(i)}
		q.WriteFrame(buf)
		buf[0] = -1 // caller reuses its buffer; the queued copy must not change
	}
	for i := range 3 {
		f, _ := q.ReadFrame()
		if f == nil || f[0] != float32(i) {
			t.Fatalf("read %d: got %v, want [%d]", i, f, i)
		}
	}
	if f, _ := q.ReadFrame(); f != nil {
		t.Fatalf("empty queue: got %v, want silence", f)
	}
}

// A burst after a network gap must not delay the rest of the call.
func TestQueueKeepsTheLatestAudioAfterABurst(t *testing.T) {
	q := newFrameQueue(0)
	const burst = 100
	for i := range burst {
		q.WriteFrame([]float32{float32(i)})
	}
	for i := burst; i < burst+50; i++ {
		f, _ := q.ReadFrame()
		if want := float32(i - maxBacklogFrames); f == nil || f[0] != want {
			t.Fatalf("got frame %v, want %v: %d frames behind the speaker", f, want, maxBacklogFrames)
		}
		q.WriteFrame([]float32{float32(i)})
	}
}

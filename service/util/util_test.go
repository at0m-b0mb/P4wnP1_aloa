package util

import (
	"bytes"
	"sync"
	"testing"
)

// The value that breaks an exact sequence can start a new attempt.
func TestExactSequenceRestartsOnTheBreakingValue(t *testing.T) {
	for _, c := range []struct {
		seq   []int32
		input []int32
		hitAt int // index of the input value that completes the sequence, -1 for none
	}{
		{[]int32{1, 2}, []int32{1, 1, 2}, 2},
		{[]int32{1, 1, 2}, []int32{1, 1, 1, 2}, 3},
		{[]int32{1, 2, 1, 3}, []int32{1, 2, 1, 2, 1, 3}, 5},
		{[]int32{1, 2}, []int32{1, 3, 2}, -1},
		{[]int32{5}, []int32{4, 5}, 1},
	} {
		sc := NewValueSequenceChecker(c.seq, ValueSeqType_EXACT_SEQUENCE)
		got := -1
		for i, v := range c.input {
			if sc.Check(v) && got < 0 {
				got = i
			}
		}
		if got != c.hitAt {
			t.Errorf("sequence %v, input %v: matched at %d, want %d", c.seq, c.input, got, c.hitAt)
		}
	}
}

// shortWriter takes at most n bytes per call.
type shortWriter struct {
	n   int
	buf bytes.Buffer
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		p = p[:w.n]
	}
	return w.buf.Write(p)
}

// A short write must continue with the rest of the message, not resend it.
func TestTeeLoggerShortWrites(t *testing.T) {
	w := &shortWriter{n: 3}
	tl := &TeeLogger{Mutex: &sync.Mutex{}}
	tl.AddOutput(w)
	msg := "hello, world\n"
	if n, err := tl.Write([]byte(msg)); err != nil || n != len(msg) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if got := w.buf.String(); got != msg {
		t.Errorf("output %q, want %q", got, msg)
	}
}

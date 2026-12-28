package main

import (
	"bytes"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// logQueue is how many lines may wait for the system's log.
const logQueue = 512

// asyncWriter hands log lines to a goroutine of its own and never blocks. The
// receive engine logs from the goroutine that answers the sender, and the
// system's log can stall for longer than a video field lasts. Lines that do not
// fit the queue are dropped and counted.
type asyncWriter struct {
	lines   chan []byte
	dropped atomic.Uint64
	stop    chan struct{}
	done    chan struct{}
}

func newAsyncWriter(w io.Writer) *asyncWriter {
	a := &asyncWriter{
		lines: make(chan []byte, logQueue),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	go a.run(w)
	return a
}

// Write takes one line, which is how slog's handlers call it.
func (a *asyncWriter) Write(p []byte) (int, error) {
	select {
	case a.lines <- bytes.Clone(p):
	default:
		a.dropped.Add(1)
	}
	return len(p), nil
}

func (a *asyncWriter) run(w io.Writer) {
	defer close(a.done)
	write := func(line []byte) {
		_, _ = w.Write(line)
		if n := a.dropped.Swap(0); n > 0 {
			fmt.Fprintf(w, "level=WARN msg=\"log lines dropped\" count=%d\n", n)
		}
	}
	for {
		select {
		case line := <-a.lines:
			write(line)
		case <-a.stop:
			for {
				select {
				case line := <-a.lines:
					write(line)
				default:
					return
				}
			}
		}
	}
}

// close writes what is queued, giving up after limit. Later lines are lost.
func (a *asyncWriter) close(limit time.Duration) {
	close(a.stop)
	select {
	case <-a.done:
	case <-time.After(limit):
	}
}

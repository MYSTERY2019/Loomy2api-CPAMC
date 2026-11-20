package main

import (
	"io"
	"sync"
	"testing"
	"time"
)

// A reader that delivers nothing must trip the watch and unblock the read: that
// silence is the hang an 8-minute ceiling used to be the only defence against.
func TestIdleWatchTripsOnSilentReader(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()

	aborted := make(chan struct{})
	var once sync.Once
	w := newIdleWatch(80*time.Millisecond, func() {
		once.Do(func() { close(aborted) })
		pr.Close()
	})
	defer w.stop()

	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, progressReader{r: pr, w: w})
		close(done)
	}()

	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("idle watch never fired on a silent reader")
	}
	if !w.fired() {
		t.Fatal("fired() = false although the abort ran")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked read did not unblock after the watch closed it")
	}
}

// Bytes keep the turn alive well past the idle window, so a slow but working
// upstream is never cut off by the watch.
func TestProgressReaderKeepsSlowStreamAlive(t *testing.T) {
	pr, pw := io.Pipe()
	aborted := make(chan struct{})
	var once sync.Once
	w := newIdleWatch(120*time.Millisecond, func() {
		once.Do(func() { close(aborted) })
		pr.Close()
	})
	defer w.stop()

	go func() {
		for i := 0; i < 8; i++ {
			if _, err := pw.Write([]byte("data: tick\n\n")); err != nil {
				return
			}
			time.Sleep(40 * time.Millisecond)
		}
		pw.Close()
	}()

	if _, err := io.Copy(io.Discard, progressReader{r: pr, w: w}); err != nil {
		t.Fatalf("copy: %v", err)
	}
	select {
	case <-aborted:
		t.Fatal("watch fired although the stream kept delivering bytes")
	default:
	}
	if w.fired() {
		t.Fatal("fired() = true although the stream kept delivering bytes")
	}
}

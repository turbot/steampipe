package cmd

import (
	"testing"
	"time"

	"github.com/gosuri/uiprogress"
	"github.com/stretchr/testify/assert"
)

// runForwardProgress runs forwardProgress in a goroutine and returns a channel which is closed when it returns
func runForwardProgress(progress <-chan struct{}, incr func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardProgress(progress, incr)
	}()
	return done
}

func waitForForwardProgress(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("forwardProgress did not return after the progress channel was closed")
	}
}

// the goroutine which forwards install progress to the progress bar must stop when the progress channel is closed
func TestForwardProgress(t *testing.T) {
	t.Run("returns when the channel is closed with no messages", func(t *testing.T) {
		progress := make(chan struct{}, 5)
		calls := 0
		done := runForwardProgress(progress, func() { calls++ })

		close(progress)

		waitForForwardProgress(t, done)
		assert.Equal(t, 0, calls)
	})

	t.Run("calls incr once per message, including messages buffered when the channel closes", func(t *testing.T) {
		progress := make(chan struct{}, 5)
		for i := 0; i < 5; i++ {
			progress <- struct{}{}
		}
		close(progress)

		calls := 0
		done := runForwardProgress(progress, func() { calls++ })

		waitForForwardProgress(t, done)
		assert.Equal(t, 5, calls)
	})

	t.Run("drives a progress bar to its total", func(t *testing.T) {
		const steps = 3
		bar := uiprogress.New().AddBar(steps)

		progress := make(chan struct{}, steps)
		done := runForwardProgress(progress, func() { bar.Incr() })
		for i := 0; i < steps; i++ {
			progress <- struct{}{}
		}
		close(progress)

		waitForForwardProgress(t, done)
		assert.Equal(t, steps, bar.Current())
	})
}

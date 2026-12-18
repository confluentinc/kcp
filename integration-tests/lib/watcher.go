package lib

import (
	"context"
	"sync"
	"time"
)

// Probe reads the live world once and says whether the transition's fence is
// up and whether its switch is done. An error skips the poll.
type Probe func(ctx context.Context) (fenced, switched bool, err error)

// Watcher polls a Probe and records when it first saw the fence (fence onset)
// and the switch (switch done). The checker's windows are built from these
// times; the client tools log in the same pod's clock. A suite supplies the
// probe, which reads its gateway CR and knows its route shapes.
type Watcher struct {
	mu         sync.Mutex
	fenceOnset time.Time
	switchDone time.Time
	cancel     context.CancelFunc
	done       chan struct{}
}

// StartWatcher polls probe every interval until Stop.
func StartWatcher(ctx context.Context, interval time.Duration, probe Probe) *Watcher {
	ctx, cancel := context.WithCancel(ctx)
	w := &Watcher{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			fenced, switched, err := probe(ctx)
			if err == nil {
				now := time.Now()
				w.mu.Lock()
				if w.fenceOnset.IsZero() && fenced {
					w.fenceOnset = now
				}
				if w.switchDone.IsZero() && switched {
					w.switchDone = now
				}
				w.mu.Unlock()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return w
}

// Windows is what the watcher has seen so far, in Unix milliseconds (0 = not
// yet).
func (w *Watcher) Windows() Windows {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out Windows
	if !w.fenceOnset.IsZero() {
		out.FenceOnsetMs = w.fenceOnset.UnixMilli()
	}
	if !w.switchDone.IsZero() {
		out.SwitchDoneMs = w.switchDone.UnixMilli()
	}
	return out
}

// Stop ends the polling and returns the final windows. Idempotent.
func (w *Watcher) Stop() Windows {
	w.cancel()
	<-w.done
	return w.Windows()
}

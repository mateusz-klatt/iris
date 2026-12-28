package hub

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

const streamCoalesce = 10 * time.Millisecond

// wake is a hint that something may have changed, never state: whoever waits for
// it still reads a committed store snapshot before sending a frame.
type wake struct {
	mu      sync.Mutex
	changed chan struct{}
}

func newWake() *wake { return &wake{changed: make(chan struct{})} }

func (w *wake) Changes() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.changed
}

func (w *wake) signal() {
	w.mu.Lock()
	close(w.changed)
	w.changed = make(chan struct{})
	w.mu.Unlock()
}

// streamWakes is shared by the hub's current streams. Every burst of commits wakes
// the consoles, but an agent's stream only when its own mark has changed (#974).
type streamWakes struct {
	consoles *wake
	mu       sync.Mutex
	agents   map[*agentStream]bool
	cancel   context.CancelFunc
	done     chan struct{}
	refs     int // protected by Hub.streamMu
}

// agentStream is the open stream of one Execution. Only the worker uses its mark,
// which is from the last look. It is empty before the first one and after a refusal.
type agentStream struct {
	*wake
	read store.StreamRead
	mark string
}

// follow adds an agent's stream until the returned function is called.
func (w *streamWakes) follow(read store.StreamRead) (*agentStream, func()) {
	stream := &agentStream{wake: newWake(), read: read}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.agents[stream] = true
	return stream, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.agents, stream)
	}
}

func (w *streamWakes) following() []*agentStream {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Collect(maps.Keys(w.agents))
}

func (h *Hub) subscribeStreams() (*streamWakes, func()) {
	h.streamMu.Lock()
	if h.streams == nil {
		ctx, cancel := context.WithCancel(context.Background())
		w := &streamWakes{consoles: newWake(), agents: map[*agentStream]bool{}, cancel: cancel, done: make(chan struct{})}
		// Capture before launching the worker or reading a stream's first snapshot.
		changes := h.store.Changes()
		h.streams = w
		h.store.SetStreamSweep(true)
		go h.runStreamWakes(ctx, w, changes)
	}
	w := h.streams
	w.refs++
	h.streamMu.Unlock()
	return w, func() {
		h.streamMu.Lock()
		defer h.streamMu.Unlock()
		w.refs--
		if w.refs == 0 {
			w.cancel()
			// The worker never takes streamMu: joining here prevents a new first
			// subscriber from starting a second sweep before the old one exits.
			<-w.done
			h.store.SetStreamSweep(false)
			h.streams = nil
		}
	}
}

// runStreamWakes connects two levels of change channel. Each notifying commit
// closes and replaces the channel from Store.Changes. Only this worker waits
// on it and takes its replacement at once, so commits during coalescing are
// not lost. signal closes and replaces the channel of a wake. The streams take
// that channel before reading, so a signal between their read and wait is not
// lost (ADR 016, decision 4).
func (h *Hub) runStreamWakes(ctx context.Context, w *streamWakes, changes <-chan struct{}) {
	defer close(w.done)
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	var pending *time.Timer
	var ready <-chan time.Time
	defer func() {
		if pending != nil {
			pending.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
			changes = h.store.Changes()
			if ready == nil {
				// Bound the delay from the first change. Repeated commits never
				// reset this timer and therefore cannot starve observers.
				pending = time.NewTimer(streamCoalesce)
				ready = pending.C
			}
		case <-ready:
			ready = nil
			w.consoles.signal()
			h.wakeAgents(ctx, w.following())
		case <-ticks.C:
			if _, err := h.call(ctx, "expire", store.Request{}); err != nil && ctx.Err() == nil {
				h.logger().Printf("Iris stream maintenance failed: %v", err)
				// Store failure is itself observable: let streams fail closed
				// rather than leave an idle connection waiting indefinitely.
				w.consoles.signal()
				for _, stream := range w.following() {
					stream.signal()
				}
			}
		}
	}
}

// wakeAgents looks once, without the writer, at what the next read of each stream
// depends on, and wakes the streams for which that has changed. A stream that reads
// between a commit and the look is woken once more than it needs. None is missed: a
// later commit brings another look, which finds a mark that differs from this one. An
// empty mark never counts as seen, so a stream that may not read is woken until it ends.
func (h *Hub) wakeAgents(ctx context.Context, streams []*agentStream) {
	if len(streams) == 0 {
		return
	}
	reads := make([]store.StreamRead, len(streams))
	for i, stream := range streams {
		reads[i] = stream.read
	}
	marks, err := h.streamMarks(ctx, reads)
	if err != nil && ctx.Err() == nil {
		h.logger().Printf("Iris could not tell which streams a change concerns, so it wakes all of them: %v", err)
	}
	for i, stream := range streams {
		if err != nil {
			stream.signal()
		} else if marks[i] == "" || marks[i] != stream.mark {
			stream.mark = marks[i]
			stream.signal()
		}
	}
}

func (h *Hub) ticketChanges() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ticketChanged
}

func (h *Hub) ticketPresent(key string) bool {
	if key == "" {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, exists := h.tickets[key]
	return exists
}

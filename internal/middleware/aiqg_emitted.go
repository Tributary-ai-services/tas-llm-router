package middleware

import (
	"context"
	"sync"
)

// EmittedEvent is what a handler can learn about its own response event only
// once the event has been built in the AIQG middleware's deferred path.
//
// FlowID is the EFFECTIVE flow the response event carries — TAS-Flow-Id, else
// the traceparent trace id, else the linked/anchor flow resolveLinkage found.
// The linked tier needs a linkage-store lookup that runs after the handler
// returns, so a handler reading the flow from headers alone would disagree
// with the event for every linked request.
type EmittedEvent struct {
	ResponseEventID string
	FlowID          string
}

// emittedHooks collects callbacks to run once the response event is built.
type emittedHooks struct {
	mu    sync.Mutex
	fired bool
	ev    EmittedEvent
	fns   []func(EmittedEvent)
}

type emittedHooksKey struct{}

func withEmittedHooks(ctx context.Context) (context.Context, *emittedHooks) {
	h := &emittedHooks{}
	return context.WithValue(ctx, emittedHooksKey{}, h), h
}

// fire runs every registered callback with ev, once. A callback registered
// after fire runs immediately.
func (h *emittedHooks) fire(ev EmittedEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.fired {
		h.mu.Unlock()
		return
	}
	h.fired, h.ev = true, ev
	fns := h.fns
	h.fns = nil
	h.mu.Unlock()
	for _, fn := range fns {
		fn(ev)
	}
}

// OnEventEmitted registers fn to run once this request's response event has
// been built, with what the event carries. It reports false when ctx is not
// under the AIQG middleware, in which case fn is never called and the caller
// should proceed without the event's values.
//
// fn runs on the middleware's deferred path after the response is served, so
// it must not block: hand off, never wait.
func OnEventEmitted(ctx context.Context, fn func(EmittedEvent)) bool {
	if ctx == nil || fn == nil {
		return false
	}
	h, _ := ctx.Value(emittedHooksKey{}).(*emittedHooks)
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.fired {
		ev := h.ev
		h.mu.Unlock()
		fn(ev)
		return true
	}
	h.fns = append(h.fns, fn)
	h.mu.Unlock()
	return true
}

// WithEmittedHooksForTest attaches a hook set to ctx and returns a function
// that fires it, standing in for the middleware's deferred emit.
func WithEmittedHooksForTest(ctx context.Context) (context.Context, func(EmittedEvent)) {
	ctx, h := withEmittedHooks(ctx)
	return ctx, h.fire
}

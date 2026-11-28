package gorp

import (
	"context"
	"fmt"
	"slices"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// sessionQueueLimit is the number of operations a session holds before the calls that queue more block.
const sessionQueueLimit = 1024

type sessionOpKind int

const (
	opStart sessionOpKind = iota
	opFinish
	opLog
	// opBarrier marks a point in the queue, see Session.Flush
	opBarrier
)

// sessionOp is one operation of the queue of a session.
type sessionOp struct {
	kind   sessionOpKind
	item   *Item // nil for a log of the launch and for a barrier
	start  *openapi.StartTestItemRQ
	finish *openapi.FinishTestItemRQ
	log    *openapi.SaveLogRQ
	files  []Multipart
	// done of a barrier is closed when the worker reaches it, or when the barrier is dropped; dropped
	// is set before
	done    chan struct{}
	dropped bool
}

// enqueue puts an operation into the queue. While the queue is full it waits for room, or for ctx
// (nil: no limit). It fails when the session is closed (ErrSessionClosed) or its breaker is open
// (ErrBreakerOpen, the operation is counted as dropped).
func (s *Session) enqueue(ctx context.Context, op *sessionOp) error {
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	s.mu.Lock()
	for {
		if s.broken {
			if op.kind != opBarrier {
				s.droppedOps++
			}
			s.mu.Unlock()
			return ErrBreakerOpen
		}
		if s.closed {
			s.mu.Unlock()
			return ErrSessionClosed
		}
		if len(s.queue) < sessionQueueLimit {
			break
		}
		space := s.space
		s.mu.Unlock()
		select {
		case <-space:
		case <-s.ctx.Done():
		case <-ctxDone:
			return ctx.Err()
		}
		s.mu.Lock()
	}
	s.queue = append(s.queue, op)
	s.signal()
	s.mu.Unlock()
	return nil
}

// signal wakes the worker up. The caller holds s.mu.
func (s *Session) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// takeQueue empties the queue and returns what was in it. The caller holds s.mu.
func (s *Session) takeQueue() []*sessionOp {
	ops := s.queue
	s.queue = nil
	close(s.space)
	s.space = make(chan struct{})
	return ops
}

// next waits for the next operation of the worker. ok is false when the worker must stop: the
// session is closed and the queue is empty, or the session was canceled.
func (s *Session) next() (*sessionOp, bool) {
	for {
		s.mu.Lock()
		if s.opCtx.Err() != nil {
			s.mu.Unlock()
			return nil, false
		}
		if len(s.queue) > 0 {
			op := s.queue[0]
			s.queue[0] = nil
			s.queue = s.queue[1:]
			if len(s.queue) == sessionQueueLimit-1 {
				close(s.space)
				s.space = make(chan struct{})
			}
			s.mu.Unlock()
			return op, true
		}
		if s.stopping {
			s.mu.Unlock()
			return nil, false
		}
		wake := s.wake
		s.mu.Unlock()

		select {
		case <-wake:
		case <-s.opCtx.Done():
		}
	}
}

// work is the worker of the session: it runs the operations of the queue one after the other. When
// it stops, it drops what is left in the queue, sends the logs the batcher holds and waits for them.
func (s *Session) work() {
	defer close(s.workerDone)

	for op, ok := s.next(); ok; op, ok = s.next() {
		s.run(op)
	}

	s.mu.Lock()
	ops := s.takeQueue()
	s.mu.Unlock()
	s.drop(ops, !s.aborting())

	// every error of the batcher has been reported through observeBatch already
	_ = s.batcher.Close()
}

// drop resolves operations that will never be sent: barriers are released and items that are not
// started get their error, so that nobody waits for them. counted adds them to the dropped operations.
func (s *Session) drop(ops []*sessionOp, counted bool) {
	reason := s.dropReason()
	n := 0
	for _, op := range ops {
		switch op.kind {
		case opBarrier:
			op.dropped = true
			close(op.done)
			continue
		case opStart:
			op.item.err = fmt.Errorf("start item %q (%s): %w", op.item.name, op.item.uuid, reason)
			close(op.item.started)
		case opFinish, opLog:
		}
		n++
	}
	if counted && n > 0 {
		s.mu.Lock()
		s.droppedOps += n
		s.mu.Unlock()
	}
}

func (s *Session) run(op *sessionOp) {
	switch op.kind {
	case opBarrier:
		close(op.done)
	case opStart:
		s.runStart(op)
	case opFinish:
		s.runFinish(op)
	case opLog:
		s.runLog(op)
	}
}

func (s *Session) runStart(op *sessionOp) {
	it := op.item
	defer close(it.started)

	if p := it.parent; p != nil && !p.ok {
		it.cause = p.cause
		it.err = fmt.Errorf("start item %q (%s): %w: %w", it.name, it.uuid, ErrNotStarted, p.cause)
		s.report(it.err)
		return
	}

	started := s.breaker.generation()
	var err error
	if it.parent == nil {
		_, err = s.client.StartTest(s.opCtx, op.start)
	} else {
		_, err = s.client.StartChildTest(s.opCtx, it.parent.uuid, op.start)
	}
	effect := s.record(s.opCtx, started, err)
	if err != nil {
		canceled := canceledBySession(s.opCtx, effect)
		if canceled {
			// why it was canceled: the breaker opened (maybe because of a log batch) or Abort
			err = fmt.Errorf("%w: %w", s.dropReason(), err)
		}
		it.cause = err
		it.err = fmt.Errorf("start item %q (%s): %w", it.name, it.uuid, err)
		// no answer: the server may have stored the item, Abort finishes it
		if effect == breakerFailure || canceled {
			s.addOpenWithParents(it)
		}
		s.reportUnlessCanceled(it.err, canceled)
		return
	}

	it.ok = true
	s.addOpenWithParents(it)
}

func (s *Session) runFinish(op *sessionOp) {
	it := op.item
	if !it.ok {
		s.report(
			fmt.Errorf("finish item %q (%s): %w: %w", it.name, it.uuid, ErrNotStarted, it.cause),
		)
		return
	}

	started := s.breaker.generation()
	_, err := s.client.FinishTest(s.opCtx, it.uuid, op.finish)
	effect := s.record(s.opCtx, started, err)
	canceled := canceledBySession(s.opCtx, effect)
	if err == nil || (effect != breakerFailure && !canceled) {
		// answered: finishing it again with the status of an abort can't change that
		s.removeOpen(it)
	}
	if err != nil {
		s.reportUnlessCanceled(
			fmt.Errorf("finish item %q (%s): %w", it.name, it.uuid, err),
			canceled,
		)
	}
}

func (s *Session) runLog(op *sessionOp) {
	if it := op.item; it != nil && !it.ok {
		s.report(
			fmt.Errorf("log of item %q (%s): %w: %w", it.name, it.uuid, ErrNotStarted, it.cause),
		)
		return
	}
	if err := s.batcher.Add(op.log, op.files...); err != nil {
		s.report(fmt.Errorf("reporting logs: %w", err))
	}
}

// observeBatch is told about every log request by the batcher, from the goroutine of the request.
func (s *Session) observeBatch(started uint64, logs int, err error) {
	effect := s.record(s.ctx, started, err)
	if err == nil {
		return
	}
	if canceledBySession(s.ctx, effect) {
		// the session was canceled: the logs are dropped, which Close or Abort reports once
		s.mu.Lock()
		s.droppedLogs += logs
		s.logsDroppedEver += logs
		s.mu.Unlock()
		return
	}
	s.report(fmt.Errorf("reporting logs: %w", err))
}

// record feeds the result of a request into the breaker and opens it when it trips.
func (s *Session) record(ctx context.Context, started uint64, err error) breakerEffect {
	effect := classifyResult(ctx, err)
	if s.breaker.record(started, effect) {
		s.trip(err)
	}
	return effect
}

// trip opens the breaker: the session stops for good. The requests under way are canceled; the
// worker drops the queue and stops the batcher.
func (s *Session) trip(cause error) {
	s.mu.Lock()
	if s.broken {
		s.mu.Unlock()
		return
	}
	s.broken = true
	s.mu.Unlock()

	s.report(fmt.Errorf("%w: %d requests in a row failed, the last one with: %w",
		ErrBreakerOpen, s.breaker.threshold, cause))
	s.cancel()
}

// canceledBySession reports whether a request failed because the session canceled ctx: it got no
// answer (see classifyResult) and ctx is done. effect is classified before the breaker trips, so the
// request that trips it is not taken for canceled: it was answered, or failed on its own.
func canceledBySession(ctx context.Context, effect breakerEffect) bool {
	return effect == breakerIgnore && ctx.Err() != nil
}

// reportUnlessCanceled reports an error of the worker, unless the session canceled the request
// itself: such operations are counted as dropped.
func (s *Session) reportUnlessCanceled(err error, canceled bool) {
	if canceled {
		if !s.aborting() {
			s.mu.Lock()
			s.droppedOps++
			s.mu.Unlock()
		}
		return
	}
	s.report(err)
}

// addOpen puts an item into the open set, see Launch.Abort. Foreign items are never in it.
// Called by the worker only.
func (s *Session) addOpen(it *Item) {
	if it.foreign {
		return
	}
	if _, ok := s.open[it]; ok {
		return
	}
	s.openSeq++
	s.open[it] = s.openSeq
}

// addOpenWithParents puts an item and its parents into the open set: a container that gets a new
// child (or one that may have been stored) runs again, see Launch.Abort. Called by the worker only.
func (s *Session) addOpenWithParents(it *Item) {
	for p := it.parent; p != nil && !p.foreign; p = p.parent {
		s.addOpen(p)
	}
	s.addOpen(it)
}

func (s *Session) removeOpen(it *Item) {
	delete(s.open, it)
}

// openItems returns the open set in the order Abort finishes it: the deepest first and, at the same
// depth, the latest first. Called once the worker has stopped.
func (s *Session) openItems() []*Item {
	items := make([]*Item, 0, len(s.open))
	for it := range s.open {
		items = append(items, it)
	}
	slices.SortFunc(items, func(a, b *Item) int {
		if a.depth != b.depth {
			return b.depth - a.depth
		}
		return int(s.open[b]) - int(s.open[a])
	})
	return items
}

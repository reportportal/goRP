package gorp

import (
	"context"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openSuites starts n root items, waits for their starts and returns them.
func openSuites(t *testing.T, l *Launch, n int) []*Item {
	t.Helper()
	suites := make([]*Item, 0, n)
	for i := range n {
		suites = append(suites, l.StartItem(nil, itemRQ(fmt.Sprintf("suite-%d", i))))
	}
	for _, it := range suites {
		require.NoError(t, it.Wait(t.Context()))
	}
	return suites
}

// failFirstFinishes answers the first n item finishes with 503.
func failFirstFinishes(rp *fakeRP, n int32) *atomic.Int32 {
	var count atomic.Int32
	rp.set(func() {
		rp.onFinish = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
			if count.Add(1) <= n {
				return failWith(http.StatusServiceUnavailable)(w, r, body)
			}
			return false
		}
	})
	return &count
}

func TestLaunch_AbortTriesEveryItemAfterATransientFailure(t *testing.T) {
	t.Parallel()
	for _, finishLaunch := range []bool{true, false} {
		t.Run(fmt.Sprintf("finishLaunch=%v", finishLaunch), func(t *testing.T) {
			t.Parallel()
			rp := newFakeRP(t)
			s := NewSession(rp.client(t), sessionNoTimer)
			l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
			require.NoError(t, err)
			suites := openSuites(t, l, 3)
			requests := failFirstFinishes(rp, 1)

			if finishLaunch {
				err = l.Abort(t.Context(), Statuses.Stopped, time.Now())
			} else {
				err = l.AbortItems(t.Context(), Statuses.Stopped, time.Now())
			}
			var httpErr *HTTPError
			require.ErrorAs(t, err, &httpErr, "the 503 is returned")
			require.NotErrorIs(t, err, ErrLaunchNotFinished, "one failure is below the threshold")
			assert.EqualValues(
				t,
				3,
				requests.Load(),
				"suite-1 and suite-0 are tried after suite-2 failed",
			)
			finishes := rp.finishedItems()
			require.Len(t, finishes, 2)
			assert.Equal(t, suites[1].UUID(), finishes[0].UUID)
			assert.Equal(t, suites[0].UUID(), finishes[1].UUID)
			if finishLaunch {
				require.Len(t, rp.launchFinished(), 1, "the launch is not left In Progress")
				assert.Equal(t, "STOPPED", rp.launchFinished()[0]["status"])
			} else {
				assert.Empty(t, rp.launchFinished())
			}

			// suite-2 stayed open: the next call tries it again
			require.NoError(t, l.AbortItems(t.Context(), Statuses.Stopped, time.Now()))
			finishes = rp.finishedItems()
			require.Len(t, finishes, 3)
			assert.Equal(t, suites[2].UUID(), finishes[2].UUID)
			assert.LessOrEqual(t, len(rp.launchFinished()), 1)
			requireStopped(t, s)
		})
	}
}

func TestLaunch_AbortStopsAfterTheBreakerThreshold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		threshold    int
		opts         []SessionOption
		finishLaunch bool
	}{
		{threshold: 3, finishLaunch: true},
		{threshold: 3, finishLaunch: false},
		{threshold: 2, opts: []SessionOption{WithBreakerThreshold(2)}, finishLaunch: true},
		// a disabled breaker doesn't make Abort try a dead server for every item
		{threshold: 3, opts: []SessionOption{WithBreakerThreshold(0)}, finishLaunch: true},
	} {
		t.Run(
			fmt.Sprintf("threshold=%d/finishLaunch=%v", tc.threshold, tc.finishLaunch),
			func(t *testing.T) {
				t.Parallel()
				rp := newFakeRP(t)
				s := NewSession(rp.client(t), append(tc.opts, sessionNoTimer)...)
				l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
				require.NoError(t, err)
				openSuites(t, l, 5)
				requests := failFirstFinishes(rp, 100)

				if tc.finishLaunch {
					err = l.Abort(t.Context(), Statuses.Stopped, time.Now())
					require.ErrorIs(t, err, ErrLaunchNotFinished)
				} else {
					err = l.AbortItems(t.Context(), Statuses.Stopped, time.Now())
					require.Error(t, err)
					require.NotErrorIs(t, err, ErrLaunchNotFinished)
				}
				assert.EqualValues(
					t,
					tc.threshold,
					requests.Load(),
					"it stops after %d failures in a row",
					tc.threshold,
				)
				assert.Empty(t, rp.launchFinished(), "a dead server gets no launch finish")
			},
		)
	}
}

func TestLaunch_AbortCountsOnlyFailuresInARow(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	openSuites(t, l, 5)
	// 503, 503, 200, 503, 503: never 3 in a row
	var count atomic.Int32
	rp.set(func() {
		rp.onFinish = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
			if count.Add(1) != 3 {
				return failWith(http.StatusServiceUnavailable)(w, r, body)
			}
			return false
		}
	})

	err = l.Abort(t.Context(), Statuses.Stopped, time.Now())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrLaunchNotFinished)
	assert.EqualValues(t, 5, count.Load())
	assert.Len(t, rp.launchFinished(), 1)
}

func TestLaunch_AbortStopsWhenCtxEnds(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	openSuites(t, l, 3)
	ctx, cancel := context.WithCancel(t.Context())
	var count atomic.Int32
	rp.set(func() {
		rp.onFinish = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
			count.Add(1)
			cancel()
			<-r.Context().Done()
			return true
		}
	})

	err = l.Abort(ctx, Statuses.Stopped, time.Now())
	require.ErrorIs(t, err, ErrLaunchNotFinished)
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualValues(t, 1, count.Load())
	assert.Empty(t, rp.launchFinished())
}

// A1: the ctx of Abort and AbortItems bounds the wait for a Finish whose launch finish hangs.
func TestLaunch_AbortWaitingForAFinishRespectsCtx(t *testing.T) {
	t.Parallel()
	for _, finishLaunch := range []bool{true, false} {
		t.Run(fmt.Sprintf("finishLaunch=%v", finishLaunch), func(t *testing.T) {
			t.Parallel()
			rp := newFakeRP(t)
			arrived := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			rp.onLaunchFinish = func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
				once.Do(func() { close(arrived) })
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return false
			}
			s := NewSession(rp.client(t), sessionNoTimer)
			l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
			require.NoError(t, err)
			l.StartItem(nil, itemRQ("open"))
			finished := make(chan error, 1)
			go func() {
				_, err := l.Finish(context.Background(), finishLaunchRQ(Statuses.Passed))
				finished <- err
			}()
			<-arrived

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			began := time.Now()
			if finishLaunch {
				err = l.Abort(ctx, Statuses.Stopped, time.Now())
				require.ErrorIs(t, err, ErrLaunchNotFinished)
			} else {
				err = l.AbortItems(ctx, Statuses.Stopped, time.Now())
				require.NotErrorIs(t, err, ErrLaunchNotFinished)
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Less(t, time.Since(began), time.Second, "ctx bounds the wait for the Finish")
			assert.Empty(t, rp.finishedItems())

			close(release)
			require.NoError(t, <-finished)
			// the item is still open: a later call finishes it, not the launch again
			require.NoError(t, l.Abort(t.Context(), Statuses.Stopped, time.Now()))
			assert.Len(t, rp.finishedItems(), 1)
			assert.Len(t, rp.launchFinished(), 1)
		})
	}
}

// A2: a Flush whose barrier was dropped by an Abort doesn't report success.
func TestSession_FlushDroppedByAbortFails(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	rp.onStart = func(_ http.ResponseWriter, r *http.Request, body map[string]any) bool {
		if body["name"] == "hangs" {
			close(arrived)
			<-r.Context().Done()
			return true
		}
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	it := l.StartItem(nil, itemRQ("hangs"))
	for i := range 3 {
		l.StartItem(it, itemRQ(fmt.Sprintf("queued-%d", i))).Finish(finishRQ(Statuses.Passed))
	}
	<-arrived
	flushed := make(chan error, 1)
	go func() { flushed <- s.Flush(context.Background()) }()
	// the barrier is queued behind the start that hangs
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.queue) == 7
	}, 2*time.Second, time.Millisecond)

	require.NoError(t, l.AbortItems(t.Context(), Statuses.Stopped, time.Now()))
	err = <-flushed
	require.ErrorIs(t, err, ErrSessionClosed, "what Flush waited for was not sent")
}

// Random failures, Flush, Close, Finish and AbortItems at the same time: no hang, at most one launch
// finish unless Abort is called, and Finish after AbortItems sends nothing.
func TestSession_ChaosWithAbortItemsEndsCleanly(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	rnd := func(n int) int { return mathrand.IntN(n) }
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	flaky := func(w http.ResponseWriter, r *http.Request, b map[string]any) bool {
		switch rnd(20) {
		case 0, 1:
			return failWith(503)(w, r, b)
		case 2:
			return failWith(400)(w, r, b)
		case 3:
			select {
			case <-r.Context().Done():
			case <-release:
			case <-time.After(time.Duration(rnd(30)) * time.Millisecond):
			}
			return failWith(502)(w, r, b)
		}
		return false
	}
	rp.onStart, rp.onFinish, rp.onLog = flaky, flaky, flaky
	var handled errorRecorder
	s := NewSession(
		rp.client(t),
		WithErrorHandler(handled.handle),
		WithBreakerThreshold(1+rnd(4)),
		WithLogBatching(
			LogBatcherOptions{MaxEntries: 2, MaxInFlight: 2, FlushInterval: time.Millisecond},
		),
	)
	s.abortLogWait = 20 * time.Millisecond
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			root := l.StartItem(nil, itemRQ(fmt.Sprintf("g%d", g)))
			for i := range 30 {
				it := l.StartItem(root, itemRQ(fmt.Sprintf("g%d-%d", g, i)))
				it.Log(logRQ("a"))
				l.Log(logRQ("b"))
				if rnd(5) == 0 {
					ctx, cancel := context.WithTimeout(
						context.Background(),
						time.Duration(rnd(3))*time.Millisecond,
					)
					_ = s.Flush(ctx)
					cancel()
				}
				it.Finish(finishRQ(Statuses.Passed))
			}
			root.Finish(finishRQ(Statuses.Passed))
		})
	}
	time.Sleep(time.Duration(rnd(15)) * time.Millisecond)
	variant := rnd(4)
	usedAbort := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(
			context.Background(),
			time.Duration(rnd(20))*time.Millisecond,
		)
		defer cancel()
		check := func(err error) {
			if errors.Is(err, ErrLaunchNotFinished) {
				t.Errorf("AbortItems matched ErrLaunchNotFinished: %v", err)
			}
		}
		switch variant {
		case 0:
			check(l.AbortItems(context.Background(), Statuses.Stopped, time.Now()))
			check(l.AbortItems(context.Background(), Statuses.Stopped, time.Now()))
		case 1:
			_ = s.Close(ctx)
			check(l.AbortItems(ctx, Statuses.Stopped, time.Now()))
		case 2:
			var w2 sync.WaitGroup
			w2.Go(func() { check(l.AbortItems(ctx, Statuses.Stopped, time.Now())) })
			w2.Go(
				func() { check(l.AbortItems(context.Background(), Statuses.Stopped, time.Now())) },
			)
			w2.Go(func() { _ = s.Close(ctx) })
			w2.Go(func() {
				rs, err := l.Finish(ctx, finishLaunchRQ(Statuses.Passed))
				if rs == nil && err == nil {
					t.Errorf("Finish: nil, nil")
				}
			})
			w2.Wait()
		case 3:
			_, _ = l.Finish(ctx, finishLaunchRQ(Statuses.Passed))
			check(l.AbortItems(context.Background(), Statuses.Stopped, time.Now()))
			usedAbort = true
			_ = l.Abort(context.Background(), Statuses.Stopped, time.Now())
		}
	}()
	finished := make(chan struct{})
	go func() { wg.Wait(); <-done; close(finished) }()
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatal("hang")
	}
	n := len(rp.launchFinished())
	if !usedAbort && n > 1 {
		t.Errorf("variant %d: %d launch finishes", variant, n)
	}
	// after AbortItems, Finish must send nothing
	rs, ferr := l.Finish(context.Background(), finishLaunchRQ(Statuses.Passed))
	if rs != nil || !errors.Is(ferr, ErrSessionClosed) {
		t.Errorf("variant %d: Finish after AbortItems: rs=%v err=%v", variant, rs, ferr)
	}
	if m := len(rp.launchFinished()); m != n {
		t.Errorf("variant %d: Finish after AbortItems sent a launch finish", variant)
	}
	requireStopped(t, s)
	assert.NotPanics(t, func() { _ = s.Close(context.Background()) })
}

// A2: a Flush that waits for a log request which Abort then cancels doesn't report success either.
func TestSession_FlushWaitingForLogsCanceledByAbortFails(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	var once sync.Once
	rp.onLog = func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		once.Do(func() { close(arrived) })
		<-r.Context().Done()
		return true
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	s.abortLogWait = 20 * time.Millisecond
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	l.Log(logRQ("hangs"))
	flushed := make(chan error, 1)
	go func() { flushed <- s.Flush(context.Background()) }()
	<-arrived

	err = l.AbortItems(t.Context(), Statuses.Stopped, time.Now())
	require.ErrorIs(t, err, ErrSessionClosed, "1 logs were not sent")
	select {
	case err = <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush did not return")
	}
	require.ErrorIs(t, err, ErrSessionClosed, "the log Flush waited for was not sent")
}

// A1: a Finish whose ctx ends while an Abort runs still says that the session was aborted.
func TestLaunch_FinishWaitingForAnAbortSaysSessionClosed(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	arrived := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	rp.onFinish = func(_ http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		once.Do(func() { close(arrived) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
		return false
	}
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	openSuites(t, l, 1)
	aborted := make(chan error, 1)
	go func() { aborted <- l.Abort(context.Background(), Statuses.Stopped, time.Now()) }()
	<-arrived

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = l.Finish(ctx, finishLaunchRQ(Statuses.Passed))
	require.ErrorIs(t, err, ErrSessionClosed)
	require.NotErrorIs(t, err, ErrLaunchNotFinished, "the launch is Abort's business")
	close(release)
	require.NoError(t, <-aborted)
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "STOPPED", rp.launchFinished()[0]["status"])
}

// The usual path: the breaker opened, Finish returned ErrLaunchNotFinished, the server is back but
// fails one more item finish. Abort still finishes the other items and the launch.
func TestLaunch_AbortAfterTheBreakerTriesEveryItem(t *testing.T) {
	t.Parallel()
	rp := newFakeRP(t)
	s := NewSession(rp.client(t), sessionNoTimer)
	l, err := s.StartLaunch(t.Context(), launchRQ("launch"))
	require.NoError(t, err)
	openSuites(t, l, 3)
	rp.set(func() { rp.onStart = failWith(http.StatusServiceUnavailable) })
	for i := range 3 {
		l.StartItem(nil, itemRQ(fmt.Sprintf("down-%d", i)))
	}
	_, err = l.Finish(t.Context(), finishLaunchRQ(Statuses.Passed))
	require.ErrorIs(t, err, ErrBreakerOpen)
	require.ErrorIs(t, err, ErrLaunchNotFinished)
	rp.set(func() { rp.onStart = nil })
	requests := failFirstFinishes(rp, 1)

	err = l.Abort(t.Context(), Statuses.Stopped, time.Now())
	require.NotErrorIs(t, err, ErrLaunchNotFinished)
	// the 3 suites and the 3 starts that got a 503 (they may be stored)
	assert.EqualValues(t, 6, requests.Load())
	assert.Len(t, rp.finishedItems(), 5)
	require.Len(t, rp.launchFinished(), 1)
	assert.Equal(t, "STOPPED", rp.launchFinished()[0]["status"])
}

/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package asyncbroker

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakePubSub records subscribe/unsubscribe calls in completion order and
// can block or delay unsubscribe, which miniredis cannot do. The 100ms
// assertions below are far below the 2s backup poll and the 5s
// unsubscribe timeout, so a pass cannot be the poll rescuing the test.
type fakePubSub struct {
	mu           sync.Mutex
	log          []string
	msgs         chan *redis.Message
	unsubEntered chan string
	unsubBlock   chan struct{}
	unsubDelay   map[string]time.Duration
	unsubErr     error
	unsubPanic   bool
	subEntered   chan string
	subBlock     chan struct{}
	subErr       error
	closeOnce    sync.Once
}

func newFakePubSub() *fakePubSub {
	return &fakePubSub{
		msgs:         make(chan *redis.Message, 16),
		unsubEntered: make(chan string, 8192),
		unsubDelay:   make(map[string]time.Duration),
		subEntered:   make(chan string, 8192),
	}
}

func (f *fakePubSub) Subscribe(ctx context.Context, channels ...string) error {
	for _, ch := range channels {
		f.subEntered <- ch
	}
	if f.subBlock != nil {
		select {
		case <-f.subBlock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range channels {
		f.log = append(f.log, "subscribe:"+ch)
	}
	return f.subErr
}

func (f *fakePubSub) Unsubscribe(ctx context.Context, channels ...string) error {
	var waitErr error
	for _, ch := range channels {
		f.unsubEntered <- ch
		if d := f.unsubDelay[ch]; d > 0 {
			timer := time.NewTimer(d)
			select {
			case <-timer.C:
			case <-ctx.Done():
				waitErr = ctx.Err()
			}
			timer.Stop()
		}
		if f.unsubBlock != nil {
			select {
			case <-f.unsubBlock:
			case <-ctx.Done():
				waitErr = ctx.Err()
			}
		}
		if f.unsubPanic {
			panic("unsubscribe panic")
		}
		f.mu.Lock()
		f.log = append(f.log, "unsubscribe:"+ch)
		f.mu.Unlock()
	}
	if waitErr != nil {
		return waitErr
	}
	return f.unsubErr
}

func (f *fakePubSub) Channel(_ ...redis.ChannelOption) <-chan *redis.Message {
	return f.msgs
}

func (f *fakePubSub) Close() error {
	f.closeOnce.Do(func() { close(f.msgs) })
	return nil
}

func (f *fakePubSub) deliver(channel string) {
	f.msgs <- &redis.Message{Channel: channel}
}

func (f *fakePubSub) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func newFakeWaiter(t *testing.T, fake *fakePubSub) (*asyncResultWaiter, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	w := &asyncResultWaiter{
		pubsub:  fake,
		prefix:  "__keyspace@0__:",
		waiters: make(map[string][]chan struct{}),
		closing: make(map[string]chan struct{}),
	}
	go w.receive(ctx, logr.Discard())
	return w, cancel
}

type registerResult struct {
	wake    <-chan struct{}
	cleanup func()
	err     error
}

func registerAsync(ctx context.Context, w *asyncResultWaiter, key string) chan registerResult {
	done := make(chan registerResult, 1)
	go func() {
		wake, cleanup, err := w.register(ctx, key)
		done <- registerResult{wake: wake, cleanup: cleanup, err: err}
	}()
	return done
}

func cleanupAsync(cleanup func()) chan struct{} {
	done := make(chan struct{})
	go func() {
		cleanup()
		close(done)
	}()
	return done
}

func recvWithin[T any](ch <-chan T, d time.Duration) (T, bool) {
	select {
	case v := <-ch:
		return v, true
	case <-time.After(d):
		var zero T
		return zero, false
	}
}

func drainUnsubEntered(fake *fakePubSub) {
	for {
		select {
		case <-fake.unsubEntered:
		default:
			return
		}
	}
}

func waitUnsubEntered(t *testing.T, fake *fakePubSub, channel string) {
	t.Helper()
	got, ok := recvWithin(fake.unsubEntered, 2*time.Second)
	require.True(t, ok, "unsubscribe for %s never entered", channel)
	require.Equal(t, channel, got)
}

func TestUnsubscribeDoesNotBlockOtherChannelWake(t *testing.T) {
	fake := newFakePubSub()
	fake.unsubBlock = make(chan struct{})
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	_, cleanupA, err := w.register(ctx, "k1")
	require.NoError(t, err)
	wakeB, cleanupB, err := w.register(ctx, "k2")
	require.NoError(t, err)

	cleanupDone := cleanupAsync(cleanupA)
	waitUnsubEntered(t, fake, w.prefix+"k1")
	fake.deliver(w.prefix + "k2")
	_, woke := recvWithin(wakeB, 100*time.Millisecond)

	close(fake.unsubBlock)
	<-cleanupDone
	cleanupB()
	require.True(t, woke, "waiter on another channel did not wake within 100ms while unsubscribe was blocked")
}

func TestRegisterOtherChannelDuringBlockedUnsubscribe(t *testing.T) {
	fake := newFakePubSub()
	fake.unsubBlock = make(chan struct{})
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	_, cleanupA, err := w.register(ctx, "k1")
	require.NoError(t, err)

	cleanupDone := cleanupAsync(cleanupA)
	waitUnsubEntered(t, fake, w.prefix+"k1")
	regDone := registerAsync(ctx, w, "k2")
	res, registered := recvWithin(regDone, 100*time.Millisecond)
	woke := false
	if registered && res.err == nil {
		fake.deliver(w.prefix + "k2")
		_, woke = recvWithin(res.wake, 100*time.Millisecond)
	}

	close(fake.unsubBlock)
	<-cleanupDone
	if !registered {
		res = <-regDone
	}
	if res.cleanup != nil {
		res.cleanup()
	}
	require.True(t, registered, "register on another channel did not return within 100ms while unsubscribe was blocked")
	require.NoError(t, res.err)
	require.True(t, woke, "waiter registered during blocked unsubscribe did not receive its wake")
}

func TestRegisterDuringUnsubscribeEndsSubscribed(t *testing.T) {
	fake := newFakePubSub()
	fake.unsubBlock = make(chan struct{})
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	_, cleanupA, err := w.register(ctx, "k1")
	require.NoError(t, err)

	cleanupDone := cleanupAsync(cleanupA)
	waitUnsubEntered(t, fake, w.prefix+"k1")
	regDone := registerAsync(ctx, w, "k1")
	earlyRes, returnedEarly := recvWithin(regDone, 100*time.Millisecond)
	if returnedEarly && earlyRes.cleanup != nil {
		earlyRes.cleanup()
	}
	close(fake.unsubBlock)
	require.False(t, returnedEarly, "same-channel register returned before the unsubscribe completed")
	<-cleanupDone
	res, ok := recvWithin(regDone, 2*time.Second)
	require.True(t, ok, "same-channel register never returned after unsubscribe completed")
	require.NoError(t, res.err)
	defer res.cleanup()

	calls := fake.calls()
	unsubIdx, lastSubIdx := -1, -1
	for i, call := range calls {
		switch call {
		case "unsubscribe:" + w.prefix + "k1":
			unsubIdx = i
		case "subscribe:" + w.prefix + "k1":
			lastSubIdx = i
		}
	}
	require.GreaterOrEqual(t, unsubIdx, 0, "calls: %v", calls)
	require.Greater(t, lastSubIdx, unsubIdx, "subscribe must be ordered after unsubscribe, calls: %v", calls)

	fake.deliver(w.prefix + "k1")
	_, woke := recvWithin(res.wake, 100*time.Millisecond)
	require.True(t, woke, "re-registered waiter did not receive its wake")
}

func TestRegisterDuringUnsubscribeContextCancel(t *testing.T) {
	fake := newFakePubSub()
	fake.unsubBlock = make(chan struct{})
	w, _ := newFakeWaiter(t, fake)

	_, cleanupA, err := w.register(t.Context(), "k1")
	require.NoError(t, err)

	cleanupDone := cleanupAsync(cleanupA)
	waitUnsubEntered(t, fake, w.prefix+"k1")
	ctxC, cancelC := context.WithCancel(t.Context())
	regDone := registerAsync(ctxC, w, "k1")
	cancelC()
	res, returned := recvWithin(regDone, 100*time.Millisecond)

	close(fake.unsubBlock)
	<-cleanupDone
	if !returned {
		res = <-regDone
	}
	if res.cleanup != nil {
		res.cleanup()
	}
	require.True(t, returned, "register did not return within 100ms of context cancellation")
	require.ErrorIs(t, res.err, context.Canceled)
	w.mu.Lock()
	remaining := len(w.waiters[w.prefix+"k1"])
	closing := len(w.closing)
	w.mu.Unlock()
	assert.Zero(t, remaining, "cancelled register left a waiter behind")
	assert.Zero(t, closing, "cancelled register left a closing entry behind")
}

func TestRegisterAfterUnsubscribeError(t *testing.T) {
	fake := newFakePubSub()
	fake.unsubErr = errors.New("unsubscribe failed")
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	_, cleanupA, err := w.register(ctx, "k1")
	require.NoError(t, err)
	cleanupA()

	wakeB, cleanupB, err := w.register(ctx, "k1")
	require.NoError(t, err)
	defer cleanupB()
	fake.deliver(w.prefix + "k1")
	_, woke := recvWithin(wakeB, 100*time.Millisecond)
	require.True(t, woke, "waiter after unsubscribe error did not receive its wake")
	w.mu.Lock()
	closing := len(w.closing)
	w.mu.Unlock()
	assert.Zero(t, closing, "unsubscribe error left a closing entry behind")
}

func TestDoubleCleanupIsNoOp(t *testing.T) {
	fake := newFakePubSub()
	w, _ := newFakeWaiter(t, fake)

	_, cleanup, err := w.register(t.Context(), "k1")
	require.NoError(t, err)
	cleanup()
	cleanup()

	unsubs := 0
	for _, call := range fake.calls() {
		if call == "unsubscribe:"+w.prefix+"k1" {
			unsubs++
		}
	}
	assert.Equal(t, 1, unsubs, "double cleanup must unsubscribe exactly once, calls: %v", fake.calls())
	w.mu.Lock()
	closing := len(w.closing)
	w.mu.Unlock()
	assert.Zero(t, closing, "double cleanup left a closing entry behind")
}

func TestCleanupNoLeak(t *testing.T) {
	baseline := runtime.NumGoroutine()
	fake := newFakePubSub()
	w, cancel := newFakeWaiter(t, fake)
	ctx := t.Context()

	_, cleanup1, err := w.register(ctx, "k1")
	require.NoError(t, err)
	_, cleanup2, err := w.register(ctx, "k2")
	require.NoError(t, err)
	cleanup1()
	cleanup2()
	cancel()

	w.mu.Lock()
	waiters := len(w.waiters)
	closing := len(w.closing)
	w.mu.Unlock()
	assert.Zero(t, waiters, "waiters map not empty after cleanup")
	assert.Zero(t, closing, "closing map not empty after cleanup")
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= baseline+1
	}, 2*time.Second, 10*time.Millisecond, "goroutines did not return to baseline")
}

func TestRegisterJoinExistingDuringBlockedUnsubscribe(t *testing.T) {
	fake := newFakePubSub()
	fake.unsubBlock = make(chan struct{})
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	_, cleanupA, err := w.register(ctx, "k1")
	require.NoError(t, err)
	_, cleanupB, err := w.register(ctx, "k2")
	require.NoError(t, err)

	cleanupDone := cleanupAsync(cleanupA)
	waitUnsubEntered(t, fake, w.prefix+"k1")
	// k2 already has a waiter: joining it must not call Subscribe, so
	// this is the prod-valid leaf (no go-redis PubSub.mu on this path),
	// unlike a fresh-channel register.
	regDone := registerAsync(ctx, w, "k2")
	res, registered := recvWithin(regDone, 100*time.Millisecond)
	woke := false
	if registered && res.err == nil {
		fake.deliver(w.prefix + "k2")
		_, woke = recvWithin(res.wake, 100*time.Millisecond)
	}

	close(fake.unsubBlock)
	<-cleanupDone
	if !registered {
		res = <-regDone
	}
	if res.cleanup != nil {
		res.cleanup()
	}
	cleanupB()
	require.True(t, registered, "join-existing register did not return within 100ms while unsubscribe was blocked")
	require.NoError(t, res.err)
	require.True(t, woke, "joined waiter did not receive its wake")
	subs := 0
	for _, call := range fake.calls() {
		if call == "subscribe:"+w.prefix+"k2" {
			subs++
		}
	}
	assert.Equal(t, 1, subs, "join-existing register must not re-subscribe, calls: %v", fake.calls())
}

func TestConcurrentDoubleCleanupUnsubscribesOnce(t *testing.T) {
	fake := newFakePubSub()
	w, _ := newFakeWaiter(t, fake)

	_, cleanup, err := w.register(t.Context(), "k1")
	require.NoError(t, err)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			cleanup()
		})
	}
	close(start)
	wg.Wait()

	unsubs := 0
	for _, call := range fake.calls() {
		if call == "unsubscribe:"+w.prefix+"k1" {
			unsubs++
		}
	}
	assert.Equal(t, 1, unsubs, "concurrent double cleanup must unsubscribe exactly once, calls: %v", fake.calls())
	w.mu.Lock()
	closing := len(w.closing)
	w.mu.Unlock()
	assert.Zero(t, closing, "concurrent double cleanup left a closing entry behind")
}

func TestCleanupPanicClearsTombstone(t *testing.T) {
	fake := newFakePubSub()
	fake.unsubPanic = true
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	_, cleanupA, err := w.register(ctx, "k1")
	require.NoError(t, err)
	require.Panics(t, cleanupA, "unsubscribe panic must propagate to the cleanup caller")

	fake.unsubPanic = false
	wakeB, cleanupB, err := w.register(ctx, "k1")
	require.NoError(t, err)
	defer cleanupB()
	fake.deliver(w.prefix + "k1")
	_, woke := recvWithin(wakeB, 100*time.Millisecond)
	require.True(t, woke, "waiter after unsubscribe panic did not receive its wake")
	w.mu.Lock()
	closing := len(w.closing)
	w.mu.Unlock()
	assert.Zero(t, closing, "unsubscribe panic left a closing entry behind")
}

// A waiter that joins while the first subscribe is still in flight must
// not be told it is subscribed before that subscribe succeeds. If the
// subscribe fails, every waiter on the channel gets the error and none
// stays registered without a subscription behind it.
func TestRegisterJoinerDuringFailedSubscribeNotStranded(t *testing.T) {
	errSubscribe := errors.New("subscribe failed")
	fake := newFakePubSub()
	fake.subBlock = make(chan struct{})
	fake.subErr = errSubscribe
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	first := registerAsync(ctx, w, "k1")
	entered, ok := recvWithin(fake.subEntered, 2*time.Second)
	require.True(t, ok, "first subscribe never entered")
	require.Equal(t, w.prefix+"k1", entered)

	joiner := registerAsync(ctx, w, "k1")
	joinerRes, returned := recvWithin(joiner, 100*time.Millisecond)

	close(fake.subBlock)
	firstRes := <-first
	if !returned {
		var done bool
		joinerRes, done = recvWithin(joiner, 2*time.Second)
		require.True(t, done, "joiner never returned after subscribe failure")
	}
	require.False(t, returned, "joiner returned before the in-flight subscribe settled")
	require.ErrorIs(t, firstRes.err, errSubscribe)
	require.ErrorIs(t, joinerRes.err, errSubscribe)
	w.mu.Lock()
	waiters := len(w.waiters[w.prefix+"k1"])
	w.mu.Unlock()
	assert.Zero(t, waiters, "failed subscribe left stranded waiters behind")

	fake.subBlock = nil
	fake.subErr = nil
	wake, cleanup, err := w.register(ctx, "k1")
	require.NoError(t, err)
	defer cleanup()
	fake.deliver(w.prefix + "k1")
	_, woke := recvWithin(wake, 100*time.Millisecond)
	require.True(t, woke, "waiter after failed subscribe did not receive its wake")
}

func TestRegisterJoinerWaitsForSubscribeAndCancel(t *testing.T) {
	fake := newFakePubSub()
	fake.subBlock = make(chan struct{})
	w, _ := newFakeWaiter(t, fake)
	ctx := t.Context()

	first := registerAsync(ctx, w, "k1")
	_, ok := recvWithin(fake.subEntered, 2*time.Second)
	require.True(t, ok, "first subscribe never entered")

	cancelCtx, cancel := context.WithCancel(ctx)
	cancelled := registerAsync(cancelCtx, w, "k1")
	cancel()
	cancelRes, done := recvWithin(cancelled, 2*time.Second)
	require.True(t, done, "cancelled joiner never returned")
	require.ErrorIs(t, cancelRes.err, context.Canceled)

	joiner := registerAsync(ctx, w, "k1")
	joinerRes, returned := recvWithin(joiner, 100*time.Millisecond)
	close(fake.subBlock)
	firstRes := <-first
	if !returned {
		var settled bool
		joinerRes, settled = recvWithin(joiner, 2*time.Second)
		require.True(t, settled, "joiner never returned after subscribe success")
	}
	require.False(t, returned, "joiner returned before the in-flight subscribe settled")
	require.NoError(t, firstRes.err)
	require.NoError(t, joinerRes.err)
	defer firstRes.cleanup()
	defer joinerRes.cleanup()
	w.mu.Lock()
	waiters := len(w.waiters[w.prefix+"k1"])
	w.mu.Unlock()
	assert.Equal(t, 2, waiters, "cancelled joiner must not stay registered")
	subs := 0
	for _, call := range fake.calls() {
		if call == "subscribe:"+w.prefix+"k1" {
			subs++
		}
	}
	assert.Equal(t, 1, subs, "joiners must share the first subscribe, calls: %v", fake.calls())
}

// BenchmarkRegisterDuringSlowUnsubscribe measures other-channel register
// latency while one channel's unsubscribe is artificially delayed. This
// is the fake-limiter regime only: no Redis round trip and no blackhole.
// Run with a fixed iteration count (for example -benchtime=20x
// -count=10); the default benchtime calibration would run the delayed
// setup an unbounded number of times. Setup and teardown are excluded
// from the timer, so ns/op and the p50/p99 metrics cover register only.
func BenchmarkRegisterDuringSlowUnsubscribe(b *testing.B) {
	for _, delay := range []time.Duration{10 * time.Millisecond, 100 * time.Millisecond} {
		for _, parked := range []int{10, 100, 1000} {
			b.Run(fmt.Sprintf("delay=%s/waiters=%d", delay, parked), func(b *testing.B) {
				fake := newFakePubSub()
				ctx, cancel := context.WithCancel(b.Context())
				defer cancel()
				w := &asyncResultWaiter{
					pubsub:  fake,
					prefix:  "__keyspace@0__:",
					waiters: make(map[string][]chan struct{}),
					closing: make(map[string]chan struct{}),
				}
				fake.unsubDelay[w.prefix+"bench-slow"] = delay
				go w.receive(ctx, logr.Discard())

				channels := min(parked, 100)
				cleanups := make([]func(), 0, parked)
				for i := range parked {
					_, cleanup, err := w.register(ctx, fmt.Sprintf("parked-%d", i%channels))
					if err != nil {
						b.Fatal(err)
					}
					cleanups = append(cleanups, cleanup)
				}
				defer func() {
					for _, cleanup := range cleanups {
						cleanup()
					}
				}()

				samples := make([]time.Duration, 0, 1024)
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					_, cleanupSlow, err := w.register(ctx, "bench-slow")
					if err != nil {
						b.Fatal(err)
					}
					slowDone := cleanupAsync(cleanupSlow)
					<-fake.unsubEntered
					b.StartTimer()
					start := time.Now()
					_, cleanupOther, err := w.register(ctx, "bench-other")
					elapsed := time.Since(start)
					b.StopTimer()
					if err != nil {
						b.Fatal(err)
					}
					samples = append(samples, elapsed)
					cleanupOther()
					<-slowDone
					drainUnsubEntered(fake)
				}

				sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
				if len(samples) > 0 {
					p50 := samples[len(samples)/2]
					p99 := samples[min(len(samples)-1, (len(samples)*99+99)/100-1)]
					b.ReportMetric(float64(p50.Microseconds())/1000, "p50-ms")
					b.ReportMetric(float64(p99.Microseconds())/1000, "p99-ms")
					// Stall bar: with a 100ms unsubscribe in flight, register
					// p99 must stay under that delay. This makes the leaf
					// bench fail wherever the shared bench gate runs it.
					if delay == 100*time.Millisecond && p99 >= 100*time.Millisecond {
						b.Fatalf("register p99 %v reached the 100ms stall bar during a 100ms unsubscribe", p99)
					}
				}
			})
		}
	}
}

// BenchmarkRegisterJoinExistingDuringSlowUnsubscribe is the prod-valid
// leaf: the timed register joins an already-subscribed channel
// (parked-0, first == false), so it never calls Subscribe and never
// takes go-redis PubSub.mu in production either. Its after-numbers
// therefore bound the real join path (fake regime: no Redis RTT, delay
// injected only in unsubscribe), unlike the fresh-channel bench above
// whose after-numbers are w.mu lock-scope proof only. Same fixed
// -benchtime=20x -count=10 discipline as the fresh bench.
func BenchmarkRegisterJoinExistingDuringSlowUnsubscribe(b *testing.B) {
	for _, delay := range []time.Duration{10 * time.Millisecond, 100 * time.Millisecond} {
		for _, parked := range []int{10, 100, 1000} {
			b.Run(fmt.Sprintf("delay=%s/waiters=%d", delay, parked), func(b *testing.B) {
				fake := newFakePubSub()
				ctx, cancel := context.WithCancel(b.Context())
				defer cancel()
				w := &asyncResultWaiter{
					pubsub:  fake,
					prefix:  "__keyspace@0__:",
					waiters: make(map[string][]chan struct{}),
					closing: make(map[string]chan struct{}),
				}
				fake.unsubDelay[w.prefix+"bench-slow"] = delay
				go w.receive(ctx, logr.Discard())

				channels := min(parked, 100)
				cleanups := make([]func(), 0, parked)
				for i := range parked {
					_, cleanup, err := w.register(ctx, fmt.Sprintf("parked-%d", i%channels))
					if err != nil {
						b.Fatal(err)
					}
					cleanups = append(cleanups, cleanup)
				}
				defer func() {
					for _, cleanup := range cleanups {
						cleanup()
					}
				}()

				samples := make([]time.Duration, 0, 1024)
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					_, cleanupSlow, err := w.register(ctx, "bench-slow")
					if err != nil {
						b.Fatal(err)
					}
					slowDone := cleanupAsync(cleanupSlow)
					<-fake.unsubEntered
					b.StartTimer()
					start := time.Now()
					_, cleanupJoin, err := w.register(ctx, "parked-0")
					elapsed := time.Since(start)
					b.StopTimer()
					if err != nil {
						b.Fatal(err)
					}
					samples = append(samples, elapsed)
					cleanupJoin()
					<-slowDone
					drainUnsubEntered(fake)
				}

				sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
				if len(samples) > 0 {
					p50 := samples[len(samples)/2]
					p99 := samples[min(len(samples)-1, (len(samples)*99+99)/100-1)]
					b.ReportMetric(float64(p50.Microseconds())/1000, "p50-ms")
					b.ReportMetric(float64(p99.Microseconds())/1000, "p99-ms")
					// Stall bar: with a 100ms unsubscribe in flight, register
					// p99 must stay under that delay. This makes the leaf
					// bench fail wherever the shared bench gate runs it.
					if delay == 100*time.Millisecond && p99 >= 100*time.Millisecond {
						b.Fatalf("register p99 %v reached the 100ms stall bar during a 100ms unsubscribe", p99)
					}
				}
			})
		}
	}
}

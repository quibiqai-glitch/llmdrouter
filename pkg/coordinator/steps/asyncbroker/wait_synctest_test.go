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
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
)

// Deterministic stall proof: the fake unsubscribe delay is 5s of fake
// time. Wake delivery and join-existing register on other channels must
// complete with zero fake time elapsed, so the result cannot depend on
// runner load, scheduler timing, or a wall-clock threshold. The bench
// histogram (BenchmarkRegisterJoinExistingDuringSlowUnsubscribe) remains
// the magnitude signal; this test is the merge gate.
func TestUnsubscribeStallSynctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFakePubSub()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := &asyncResultWaiter{
			pubsub:  fake,
			prefix:  "__keyspace@0__:",
			waiters: make(map[string][]chan struct{}),
			closing: make(map[string]chan struct{}),
		}
		fake.unsubDelay[w.prefix+"slow"] = 5 * time.Second
		go w.receive(ctx, logr.Discard())

		_, cleanupSlow, err := w.register(ctx, "slow")
		require.NoError(t, err)
		wakeOther, cleanupOther, err := w.register(ctx, "other")
		require.NoError(t, err)

		start := time.Now()
		cleanupDone := cleanupAsync(cleanupSlow)
		<-fake.unsubEntered
		synctest.Wait()

		fake.deliver(w.prefix + "other")
		synctest.Wait()
		select {
		case <-wakeOther:
		default:
			t.Fatal("other-channel wake blocked behind slow unsubscribe")
		}

		joinDone := registerAsync(w, ctx, "other")
		synctest.Wait()
		select {
		case res := <-joinDone:
			require.NoError(t, res.err)
			res.cleanup()
		default:
			t.Fatal("join-existing register blocked behind slow unsubscribe")
		}
		require.Zero(t, time.Since(start),
			"wake/join consumed fake time while unsubscribe was blocked")

		// Same-channel register stays ordered: it must not return until
		// the fake clock reaches the unsubscribe deadline.
		sameDone := registerAsync(w, ctx, "slow")
		synctest.Wait()
		select {
		case <-sameDone:
			t.Fatal("same-channel register returned before unsubscribe finished")
		default:
		}
		<-cleanupDone
		res := <-sameDone
		require.NoError(t, res.err)
		require.Equal(t, 5*time.Second, time.Since(start))
		res.cleanup()
		cleanupOther()
	})
}

// The cleanup context caps unsubscribe at 5s. With a longer fake delay
// the tombstone must still clear at the deadline so a later register on
// the same channel succeeds instead of waiting forever.
func TestUnsubscribeTimeoutClearsTombstoneSynctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFakePubSub()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := &asyncResultWaiter{
			pubsub:  fake,
			prefix:  "__keyspace@0__:",
			waiters: make(map[string][]chan struct{}),
			closing: make(map[string]chan struct{}),
		}
		fake.unsubDelay[w.prefix+"slow"] = time.Hour
		go w.receive(ctx, logr.Discard())

		_, cleanupSlow, err := w.register(ctx, "slow")
		require.NoError(t, err)
		start := time.Now()
		cleanupDone := cleanupAsync(cleanupSlow)
		<-fake.unsubEntered
		<-cleanupDone
		require.Equal(t, 5*time.Second, time.Since(start),
			"cleanup did not stop at the 5s unsubscribe deadline")

		w.mu.Lock()
		closing := len(w.closing)
		w.mu.Unlock()
		require.Zero(t, closing, "tombstone left behind after unsubscribe timeout")

		_, cleanup, err := w.register(ctx, "slow")
		require.NoError(t, err)
		fake.unsubDelay[w.prefix+"slow"] = 0
		cleanup()
	})
}

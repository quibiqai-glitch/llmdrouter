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

package kvevents //nolint:testpackage // bench drives unexported reset path

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingConsumer is the cheapest real EventConsumer: reset messages reach
// it through Pool.dispatch, the shard queue, and the worker loop, but skip
// decode and index writes. The benchmark therefore prices dispatch hashing,
// queue operations, queue-depth accounting, and worker wakeup together,
// which a bare queue-operation benchmark omits.
type countingConsumer struct {
	resets atomic.Int64
	// credits bounds in-flight messages. Without it the producer outruns
	// the workers, queue depth grows without bound, and a ring pointer is
	// re-queued while still queued, which a coalescing queue merges.
	credits chan struct{}
}

func (c *countingConsumer) ProcessEvents(context.Context, EventSource, EventBatch) error {
	return nil
}

func (c *countingConsumer) Reset(context.Context, EventSource) error {
	c.resets.Add(1)
	if c.credits != nil {
		c.credits <- struct{}{}
	}
	return nil
}

// dispatchMessages returns distinct message pointers. Reusing one pointer
// would let a coalescing queue merge queued copies and undercount work.
func dispatchMessages(endpoints int) []*RawMessage {
	const ring = 65536
	msgs := make([]*RawMessage, ring)
	for i := range msgs {
		msgs[i] = &RawMessage{
			SourceEndpoint: fmt.Sprintf("pod-%d:8000", i%endpoints),
			Sequence:       uint64(i),
			reset:          true,
		}
	}
	return msgs
}

func newDispatchPool(b *testing.B, shards int) (*Pool, *countingConsumer, context.CancelFunc) {
	b.Helper()
	cfg := DefaultConfig()
	cfg.Concurrency = shards
	consumer := &countingConsumer{}
	pool, err := NewConsumerPool(cfg, nil, consumer)
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	pool.Start(ctx)
	return pool, consumer, cancel
}

// BenchmarkPoolDispatchReset measures dispatch of reset messages: AddTask,
// FNV shard selection, queue add/get, worker loop, depth gauge, and consumer
// reset. Reset messages skip decode and index writes, so this prices the
// dispatch and queue path, not full event processing. The workload uses only
// AddTask and the consumer interface, so an interleaved run can compare queue
// designs that keep those signatures.
// endpoints=1 is the hot-shard skew case; endpoints=64 spreads across shards.
func BenchmarkPoolDispatchReset(b *testing.B) {
	for _, tc := range []struct {
		shards    int
		endpoints int
	}{
		{shards: 4, endpoints: 64},
		{shards: 4, endpoints: 1},
		{shards: 1, endpoints: 1},
	} {
		name := fmt.Sprintf("shards=%d/endpoints=%d", tc.shards, tc.endpoints)
		b.Run(name, func(b *testing.B) {
			pool, consumer, cancel := newDispatchPool(b, tc.shards)
			defer func() {
				pool.Shutdown(context.Background())
				cancel()
			}()
			msgs := dispatchMessages(tc.endpoints)
			// In-flight cap stays far below the message ring size: a ring
			// pointer is reused only after every later message on its shard
			// would have had to drain first, so a coalescing queue cannot
			// merge two live copies of one pointer.
			const inFlight = 1024
			consumer.credits = make(chan struct{}, inFlight)
			for range inFlight {
				consumer.credits <- struct{}{}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				<-consumer.credits
				pool.AddTask(msgs[i%len(msgs)])
			}
			deadline := time.Now().Add(60 * time.Second)
			for consumer.resets.Load() < int64(b.N) {
				if time.Now().After(deadline) {
					b.Fatalf("drained %d of %d messages", consumer.resets.Load(), b.N)
				}
				time.Sleep(100 * time.Microsecond)
			}
			b.StopTimer()
		})
	}
}

// TestPoolDispatchResetCountsAll pins the harness contract: every dispatched
// reset reaches the consumer exactly once, in per-endpoint sequence order.
func TestPoolDispatchResetCountsAll(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Concurrency = 4
	consumer := &orderConsumer{last: map[string]uint64{}}
	pool, err := NewConsumerPool(cfg, nil, consumer)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool.Start(ctx)
	defer pool.Shutdown(context.Background())

	const endpoints = 8
	const perEndpoint = 250
	for seq := range perEndpoint {
		for ep := range endpoints {
			pool.AddTask(&RawMessage{
				SourceEndpoint: fmt.Sprintf("pod-%d:8000", ep),
				Sequence:       uint64(seq),
				reset:          true,
			})
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for consumer.count() < endpoints*perEndpoint {
		if time.Now().After(deadline) {
			t.Fatalf("drained %d of %d", consumer.count(), endpoints*perEndpoint)
		}
		runtime.Gosched()
	}
	if consumer.outOfOrder {
		t.Fatal("per-endpoint reset order was not preserved")
	}
}

type orderConsumer struct {
	mu         sync.Mutex
	last       map[string]uint64
	seen       map[string]bool
	total      int
	outOfOrder bool
}

func (c *orderConsumer) ProcessEvents(context.Context, EventSource, EventBatch) error {
	return nil
}

func (c *orderConsumer) Reset(_ context.Context, source EventSource) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	if c.seen[source.Endpoint] && source.Sequence != c.last[source.Endpoint]+1 {
		c.outOfOrder = true
	}
	c.seen[source.Endpoint] = true
	c.last[source.Endpoint] = source.Sequence
	c.total++
	return nil
}

func (c *orderConsumer) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

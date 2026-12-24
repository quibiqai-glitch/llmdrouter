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
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/redis/go-redis/v9"
)

// resultPubSub is the pub/sub surface the waiter uses. The concrete
// implementation is *redis.PubSub.
type resultPubSub interface {
	Subscribe(ctx context.Context, channels ...string) error
	Unsubscribe(ctx context.Context, channels ...string) error
	Channel(opts ...redis.ChannelOption) <-chan *redis.Message
	Close() error
}

// asyncResultWaiter implements the multiplexed wait-mode wake-up: one Redis
// pub/sub connection per coordinator replica, on which each waiting handler
// subscribes to its own result key's keyspace-notification channel before
// parking. Same-replica delivery is structural: the only replica subscribed
// to a request's channel is the one holding its connection. Notifications
// are fire and forget, so waiters keep a slow backup poll.
type asyncResultWaiter struct {
	rdb    *redis.Client
	pubsub resultPubSub
	prefix string // keyspace channel prefix, "__keyspace@<db>__:"

	mu sync.Mutex
	// waiters holds one wake signal per parked handler. Concurrent waits on
	// the same key are legal (a client may retry a wait by id), so each
	// channel name keeps a list and the pub/sub subscription is held until
	// the last waiter leaves.
	waiters map[string][]chan struct{}
	// closing holds one done channel per channel whose last waiter left
	// and whose unsubscribe is still in flight. A register for that
	// channel waits on the done channel so its subscribe is ordered
	// after the unsubscribe. Guarded by mu.
	closing map[string]chan struct{}
	// subscribing holds the in-flight first subscribe per channel.
	// Joiners wait for it to settle instead of reporting success on a
	// subscription that may still fail. Guarded by mu.
	subscribing map[string]*subscribeCall
}

// subscribeCall is one in-flight first subscribe. err is written before
// done is closed, so waiters may read it after done fires.
type subscribeCall struct {
	done chan struct{}
	err  error
}

// asyncNotificationsEnabled reports whether the Redis server's keyspace
// notifications cover list events on keyspace channels (flags K and l, or
// the A alias for all classes).
func asyncNotificationsEnabled(ctx context.Context, rdb *redis.Client) bool {
	res, err := rdb.ConfigGet(ctx, "notify-keyspace-events").Result()
	if err != nil {
		return false
	}
	flags := res["notify-keyspace-events"]
	return strings.Contains(flags, "K") && (strings.Contains(flags, "l") || strings.Contains(flags, "A"))
}

func newAsyncResultWaiter(ctx context.Context, rdb *redis.Client, db int, logger logr.Logger) *asyncResultWaiter {
	w := &asyncResultWaiter{
		rdb:         rdb,
		prefix:      fmt.Sprintf("__keyspace@%d__:", db),
		waiters:     make(map[string][]chan struct{}),
		closing:     make(map[string]chan struct{}),
		subscribing: make(map[string]*subscribeCall),
	}
	w.pubsub = rdb.Subscribe(ctx)
	go w.receive(ctx, logger)
	return w
}

func (w *asyncResultWaiter) receive(ctx context.Context, logger logr.Logger) {
	ch := w.pubsub.Channel()
	for {
		select {
		case <-ctx.Done():
			_ = w.pubsub.Close()
			return
		case msg, ok := <-ch:
			if !ok {
				logger.Info("result waiter pub/sub channel closed")
				return
			}
			w.mu.Lock()
			for _, wake := range w.waiters[msg.Channel] {
				select {
				case wake <- struct{}{}:
				default: // waiter already signaled
				}
			}
			w.mu.Unlock()
		}
	}
}

// register subscribes to the key's notification channel and returns a wake
// channel plus a cleanup func. Callers must check the key AFTER register
// returns: a result that landed before the subscription is only found by
// that check. If the channel's previous subscription is still being torn
// down, register waits for that unsubscribe to finish before subscribing,
// so the subscribe is ordered after it on the connection. A register that
// joins while the first subscribe is still in flight waits for that
// subscribe to settle: on failure every waiter on the channel gets the
// error and none stays registered without a subscription. Context
// cancellation during either wait returns an error and registers nothing.
// Both waits happen outside w.mu, so other channels are not stalled.
func (w *asyncResultWaiter) register(ctx context.Context, key string) (<-chan struct{}, func(), error) {
	channel := w.prefix + key
	wake := make(chan struct{}, 1)
	for {
		w.mu.Lock()
		if done, ok := w.closing[channel]; ok {
			w.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		if call, ok := w.subscribing[channel]; ok {
			w.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
			if call.err != nil {
				return nil, nil, call.err
			}
			continue
		}
		first := len(w.waiters[channel]) == 0
		w.waiters[channel] = append(w.waiters[channel], wake)
		if !first {
			w.mu.Unlock()
			break
		}
		if w.subscribing == nil {
			w.subscribing = make(map[string]*subscribeCall)
		}
		call := &subscribeCall{done: make(chan struct{})}
		w.subscribing[channel] = call
		w.mu.Unlock()
		if err := w.subscribeFirst(ctx, channel, wake, call); err != nil {
			return nil, nil, err
		}
		break
	}
	cleanup := func() { w.unsubscribe(channel, wake) }
	return wake, cleanup, nil
}

// subscribeFirst runs the first subscribe for a channel and settles call
// for any joiners waiting on it. On error or panic the first waiter is
// removed, so no waiter remains registered without a subscription; a
// panic still propagates to the register caller after joiners are
// released with an error.
func (w *asyncResultWaiter) subscribeFirst(ctx context.Context, channel string, wake chan struct{}, call *subscribeCall) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("subscribe panic: %v", p)
			w.settleSubscribe(channel, wake, call, err)
			panic(p)
		}
	}()
	err = w.pubsub.Subscribe(ctx, channel)
	w.settleSubscribe(channel, wake, call, err)
	return err
}

func (w *asyncResultWaiter) settleSubscribe(channel string, wake chan struct{}, call *subscribeCall, err error) {
	w.mu.Lock()
	call.err = err
	if w.subscribing[channel] == call {
		delete(w.subscribing, channel)
	}
	if err != nil {
		_, _ = w.removeWaiter(channel, wake)
	}
	close(call.done)
	w.mu.Unlock()
}

// unsubscribe drops wake and, when it was the last waiter, tears down the
// subscription outside w.mu so a slow teardown does not stall other
// channels. The closing entry orders a same-channel register after the
// unsubscribe; it is cleared even on failure or timeout, and the next
// register's subscribe re-asserts the subscription.
func (w *asyncResultWaiter) unsubscribe(channel string, wake chan struct{}) {
	w.mu.Lock()
	remaining, removed := w.removeWaiter(channel, wake)
	if !removed || remaining > 0 {
		w.mu.Unlock()
		return
	}
	if w.closing == nil {
		w.closing = make(map[string]chan struct{})
	}
	done := make(chan struct{})
	w.closing[channel] = done
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		if w.closing[channel] == done {
			delete(w.closing, channel)
			close(done)
		}
		w.mu.Unlock()
	}()
	// Fresh context: cleanup runs on request exit, when the request
	// context may already be canceled.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = w.pubsub.Unsubscribe(ctx, channel)
}

// removeWaiter drops wake from the channel's list and reports how many
// waiters remain and whether wake was present. The caller holds w.mu.
func (w *asyncResultWaiter) removeWaiter(channel string, wake chan struct{}) (int, bool) {
	list := w.waiters[channel]
	removed := false
	for i, c := range list {
		if c == wake {
			list = append(list[:i], list[i+1:]...)
			removed = true
			break
		}
	}
	if len(list) == 0 {
		delete(w.waiters, channel)
		return 0, removed
	}
	w.waiters[channel] = list
	return len(list), removed
}

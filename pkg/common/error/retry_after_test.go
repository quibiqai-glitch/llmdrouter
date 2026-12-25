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

package error

import (
	"testing"
	"time"
)

func TestRetryAfterSeconds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		hint     time.Duration
		fraction float64
		want     int64
	}{
		{name: "zero_hint_omits", hint: 0, fraction: 0.5, want: 0},
		{name: "negative_hint_omits", hint: -time.Second, fraction: 0.5, want: 0},
		{name: "sub_second_rounds_up", hint: 500 * time.Millisecond, fraction: 0, want: 1},
		{name: "sub_second_max_jitter", hint: 500 * time.Millisecond, fraction: 0.999, want: 2},
		{name: "fractional_hint_rounds_up_not_down", hint: 5900 * time.Millisecond, fraction: 0, want: 6},
		{name: "whole_second_no_jitter", hint: 5 * time.Second, fraction: 0, want: 5},
		{name: "whole_second_max_jitter", hint: 5 * time.Second, fraction: 0.999, want: 6},
		{name: "large_hint_quarter_spread_no_jitter", hint: 60 * time.Second, fraction: 0, want: 60},
		{name: "large_hint_quarter_spread_max_jitter", hint: 60 * time.Second, fraction: 0.999, want: 75},
		{name: "large_hint_mid_jitter", hint: 60 * time.Second, fraction: 0.5, want: 68},
		{name: "one_second_hint_max_jitter_is_one_second", hint: time.Second, fraction: 0.999, want: 2},
		{name: "two_second_hint_max_jitter_is_one_second", hint: 2 * time.Second, fraction: 0.999, want: 3},
		{name: "three_second_hint_max_jitter_is_one_second", hint: 3 * time.Second, fraction: 0.999, want: 4},
		{name: "four_second_hint_max_jitter_is_one_second", hint: 4 * time.Second, fraction: 0.999, want: 5},
		{name: "spread_cap_boundary_max_jitter", hint: 120 * time.Second, fraction: 0.999, want: 150},
		{name: "spread_capped_above_boundary", hint: 121 * time.Second, fraction: 0.999, want: 151},
		{name: "daily_scale_hint_jitter_capped", hint: 24 * time.Hour, fraction: 0.999, want: 86430},
		{name: "daily_scale_hint_no_jitter", hint: 24 * time.Hour, fraction: 0, want: 86400},
		{name: "daily_scale_hint_mid_jitter", hint: 24 * time.Hour, fraction: 0.5, want: 86415},
		{name: "fraction_at_one_is_clamped", hint: 60 * time.Second, fraction: 1, want: 75},
		{name: "negative_fraction_is_clamped", hint: 60 * time.Second, fraction: -0.5, want: 60},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := retryAfterSeconds(tt.hint, tt.fraction); got != tt.want {
				t.Errorf("retryAfterSeconds(%v, %v) = %d, want %d", tt.hint, tt.fraction, got, tt.want)
			}
		})
	}
}

func TestRetryAfterSecondsNeverBelowProjection(t *testing.T) {
	t.Parallel()

	for _, hint := range []time.Duration{time.Millisecond, time.Second, 7 * time.Second, 90 * time.Second, 121 * time.Second, 24 * time.Hour} {
		base := int64(hint.Round(time.Second) / time.Second)
		if hint%time.Second != 0 {
			base = int64(hint/time.Second) + 1
		}
		spread := min(max(int64(1), base/4), int64(maxRetryAfterJitterSeconds))
		seen := map[int64]bool{}
		for range 200 {
			got := RetryAfterSeconds(hint)
			if got < base || got > base+spread {
				t.Fatalf("RetryAfterSeconds(%v) = %d, want within [%d, %d]", hint, got, base, base+spread)
			}
			seen[got] = true
		}
		if len(seen) < 2 {
			t.Errorf("RetryAfterSeconds(%v) produced one value %v in 200 draws, want decorrelated values", hint, seen)
		}
	}
}

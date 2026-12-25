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
	"math"
	"math/rand/v2"
	"time"
)

// RetryAfterSeconds converts an advisory retry delay to the RFC 9110
// delta-seconds value carried by RetryAfterHeaderKey.
//
// The projection is rounded up, never down, so a client that honours the
// hint does not retry before the projected drain or refill instant; a
// positive sub-second hint therefore yields 1, not an omitted header.
// A non-positive hint yields 0, which callers treat as "omit the header"
// (or floor to 1 where a hint is always emitted).
//
// Whole-second hints are identical for every client rejected in the same
// burst, so honouring clients retry in lockstep and re-create the burst.
// To decorrelate them, a uniform jitter is added: a quarter of the rounded
// hint, with a one-second floor so small hints still spread (a 1s hint
// emits 1 or 2) and a maxRetryAfterJitterSeconds ceiling so long hints do
// not overshoot their reset instant by a proportional amount (a daily
// budget hint gains at most 30s, not hours). Jitter is only ever added:
// the emitted value is never below the rounded projection, and never above
// it by more than the spread.
func RetryAfterSeconds(hint time.Duration) int64 {
	return retryAfterSeconds(hint, rand.Float64()) //#nosec G404 -- retry jitter, not security-sensitive
}

// maxRetryAfterJitterSeconds caps the jitter spread. Beyond a two-minute
// hint a proportional spread adds delay without decorrelating further:
// thirty seconds of spread already separates a burst across 31 distinct
// retry instants.
const maxRetryAfterJitterSeconds = 30

// retryAfterSeconds is RetryAfterSeconds with the jitter fraction in
// [0, 1) supplied by the caller, so tests can pin the endpoints.
func retryAfterSeconds(hint time.Duration, fraction float64) int64 {
	if hint <= 0 {
		return 0
	}
	base := int64(math.Ceil(hint.Seconds()))
	spread := min(max(int64(1), base/4), int64(maxRetryAfterJitterSeconds))
	if fraction < 0 {
		fraction = 0
	}
	if fraction >= 1 {
		fraction = math.Nextafter(1, 0)
	}
	return base + int64(fraction*float64(spread+1))
}

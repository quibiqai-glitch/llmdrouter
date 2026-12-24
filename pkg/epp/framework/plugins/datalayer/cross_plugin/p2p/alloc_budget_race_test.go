//go:build race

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

package p2p

// Race instrumentation allocates deterministically on these paths:
// SetBatch unchanged measures 643 allocs/op under -race vs 611 without
// (+1 per endpoint), heartbeat 26 vs 23. The ceilings keep the same
// headroom over the measured floor as the non-race ceilings (29 and 3).
const (
	setBatchAllocCeiling  = 672
	heartbeatAllocCeiling = 29
)

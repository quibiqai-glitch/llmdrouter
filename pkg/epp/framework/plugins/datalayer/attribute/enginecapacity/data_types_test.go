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

package enginecapacity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEngineCapacityCloneIsIndependent pins the Cloneable contract: mutating
// the pointed-to limits after Clone must not change the clone, and vice
// versa. A shallow clone fails this test.
func TestEngineCapacityCloneIsIndependent(t *testing.T) {
	seqs, queued := int64(256), int64(64)
	orig := &EngineCapacity{MaxNumSeqs: &seqs, MaxQueuedRequests: &queued}

	clone, ok := orig.Clone().(*EngineCapacity)
	require.True(t, ok)
	require.NotSame(t, orig.MaxNumSeqs, clone.MaxNumSeqs)
	require.NotSame(t, orig.MaxQueuedRequests, clone.MaxQueuedRequests)
	assert.Equal(t, int64(256), *clone.MaxNumSeqs)
	assert.Equal(t, int64(64), *clone.MaxQueuedRequests)

	*orig.MaxNumSeqs = 512
	*orig.MaxQueuedRequests = 128
	assert.Equal(t, int64(256), *clone.MaxNumSeqs, "clone must not follow later mutation of the original")
	assert.Equal(t, int64(64), *clone.MaxQueuedRequests)

	*clone.MaxNumSeqs = 1
	assert.Equal(t, int64(512), *orig.MaxNumSeqs, "original must not follow mutation of the clone")
}

func TestEngineCapacityCloneNilFields(t *testing.T) {
	clone, ok := (&EngineCapacity{}).Clone().(*EngineCapacity)
	require.True(t, ok)
	assert.Nil(t, clone.MaxNumSeqs)
	assert.Nil(t, clone.MaxQueuedRequests)

	var nilCap *EngineCapacity
	assert.Nil(t, nilCap.Clone())
}

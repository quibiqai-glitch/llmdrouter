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

package queue

import (
	"os"
	"testing"

	"github.com/llm-d/llm-d-router/pkg/common/testutils"
)

// TestMain fails the package suite if a test leaves a goroutine running:
// the queue's producers/consumers must all exit with their test.
func TestMain(m *testing.M) {
	os.Exit(testutils.RunMain(m))
}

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

package loader

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configapiv1 "github.com/llm-d/llm-d-router/apix/config/v1"
)

// Literal cap, not the constant: raising MaxTrustedCallerAuthMaxSkew or
// deleting the loader mirror must turn this red.
func TestValidateTrustedCallerAuth_MaxSkewCap(t *testing.T) {
	mk := func(skew *metav1.Duration) *configapiv1.EndpointPickerConfig {
		return &configapiv1.EndpointPickerConfig{
			RequestHandler: &configapiv1.RequestHandlerConfig{
				TrustedCallerAuth: &configapiv1.TrustedCallerAuthConfig{
					SecretEnv:    "TEST_SECRET",
					MaxClockSkew: skew,
				},
			},
		}
	}
	require.NoError(t, validateTrustedCallerAuth(mk(nil)))
	require.NoError(t, validateTrustedCallerAuth(mk(&metav1.Duration{Duration: 10 * time.Minute})))
	err := validateTrustedCallerAuth(mk(&metav1.Duration{Duration: 10*time.Minute + time.Second}))
	require.ErrorContains(t, err, "maxClockSkew must be at most 10m0s")
}

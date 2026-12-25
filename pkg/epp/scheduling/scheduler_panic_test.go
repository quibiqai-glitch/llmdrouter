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

package scheduling

import (
	"context"
	"errors"
	"strings"
	"testing"

	k8stypes "k8s.io/apimachinery/pkg/types"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
)

// panicProfileHandler panics from the profile-handler extension points,
// which run outside any scheduler profile.
type panicProfileHandler struct {
	panicInTypedName      bool
	panicInProcessResults bool
}

func (h *panicProfileHandler) TypedName() fwkplugin.TypedName {
	if h.panicInTypedName {
		panic("typed name panic")
	}
	return fwkplugin.TypedName{Type: "panic-profile-handler"}
}

func (h *panicProfileHandler) Pick(_ context.Context, _ *fwksched.InferenceRequest,
	profiles map[string]fwksched.SchedulerProfile,
	profileResults map[string]*fwksched.ProfileRunResult,
) map[string]fwksched.SchedulerProfile {
	if !h.panicInProcessResults {
		panic("profile picker panic")
	}
	if len(profileResults) == 0 {
		return profiles
	}
	return nil
}

func (h *panicProfileHandler) ProcessResults(_ context.Context, _ *fwksched.InferenceRequest,
	_ map[string]*fwksched.ProfileRunResult,
) (*fwksched.SchedulingResult, error) {
	panic("process results panic")
}

// panicScorer panics from Score, inside a scheduler profile.
type panicScorer struct{}

func (*panicScorer) TypedName() fwkplugin.TypedName {
	return fwkplugin.TypedName{Type: "panic-scorer"}
}

func (*panicScorer) Category() fwksched.ScorerCategory { return fwksched.Distribution }

func (*panicScorer) Score(_ context.Context, _ *fwksched.InferenceRequest,
	_ []fwksched.Endpoint,
) map[fwksched.Endpoint]float64 {
	panic("scorer panic")
}

// panicPicker panics from Pick, inside a scheduler profile.
type panicPicker struct{}

func (*panicPicker) TypedName() fwkplugin.TypedName {
	return fwkplugin.TypedName{Type: "panic-picker"}
}

func (*panicPicker) Pick(_ context.Context, _ []*fwksched.ScoredEndpoint) *fwksched.ProfileRunResult {
	panic("picker panic")
}

func TestScheduleRecoversPluginPanic(t *testing.T) {
	endpoints := newTestEndpoints("pod1")
	picker := &testPlugin{
		typedName: fwkplugin.TypedName{Type: "test-picker"},
		PickRes:   k8stypes.NamespacedName{Name: "pod1"},
	}
	goodProfile := NewSchedulerProfile().WithPicker(picker)
	panicProfile := NewSchedulerProfile().WithFilters(&panicTraceFilter{}).WithPicker(picker)
	panicScorerProfile := NewSchedulerProfile().
		WithScorers(NewWeightedScorer(&panicScorer{}, 1)).
		WithPicker(picker)
	panicPickerProfile := NewSchedulerProfile().WithPicker(&panicPicker{})

	tests := []struct {
		name      string
		handler   fwksched.ProfileHandler
		profile   fwksched.SchedulerProfile
		wantPanic string
	}{
		{"typed_name_panic", &panicProfileHandler{panicInTypedName: true}, goodProfile, "typed name panic"},
		{"filter_panic", &allProfilesTraceHandler{}, panicProfile, "filter panic"},
		{"scorer_panic", &allProfilesTraceHandler{}, panicScorerProfile, "scorer panic"},
		{"picker_panic", &allProfilesTraceHandler{}, panicPickerProfile, "picker panic"},
		{"profile_picker_panic", &panicProfileHandler{}, goodProfile, "profile picker panic"},
		{"process_results_panic", &panicProfileHandler{panicInProcessResults: true}, goodProfile, "process results panic"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resetSchedulerMetrics(t)
			scheduler := NewSchedulerWithConfig(NewSchedulerConfig(
				tc.handler,
				map[string]fwksched.SchedulerProfile{"decode": tc.profile},
			))
			result, err := scheduler.Schedule(context.Background(),
				&fwksched.InferenceRequest{TargetModel: "m1"}, endpoints)
			if result != nil {
				t.Fatalf("result = %v, want nil after plugin panic", result)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantPanic) {
				t.Fatalf("err = %v, want it to carry panic %q", err, tc.wantPanic)
			}
			// A plugin panic is an internal error, not saturation: the typed
			// code must survive so the caller does not report the request as
			// dropped for capacity reasons.
			var typed errcommon.Error
			if !errors.As(err, &typed) || typed.Code != errcommon.Internal {
				t.Fatalf("err = %v, want typed %s error", err, errcommon.Internal)
			}
			// Exactly one failure, under the plugin_panic reason: a panic
			// counted under another reason, or not counted, fails here.
			failures := counterSeries(t, failuresMetric)
			if len(failures) != 1 || failures["reason=plugin_panic"] != 1 {
				t.Fatalf("scheduler failures = %v, want exactly {reason=plugin_panic: 1}", failures)
			}
		})
	}
}

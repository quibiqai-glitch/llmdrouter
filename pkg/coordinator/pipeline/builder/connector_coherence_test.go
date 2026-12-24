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

package builder

import (
	"strings"
	"testing"

	"github.com/llm-d/llm-d-router/pkg/coordinator/config"
	"github.com/llm-d/llm-d-router/pkg/coordinator/connectors/ec"
	"github.com/llm-d/llm-d-router/pkg/coordinator/connectors/kv"
	"github.com/llm-d/llm-d-router/pkg/coordinator/gateway"
	"github.com/llm-d/llm-d-router/pkg/coordinator/steps"
)

// Bad cases assert error identity (plane, both step types, both names),
// not just err != nil: a wrong-reason error (e.g. swapped KV/EC keys)
// must fail this test, not satisfy it.
func TestValidateConnectorCoherence(t *testing.T) {
	step := func(typ, k, v string) config.StepConfig {
		if k == "" {
			return config.StepConfig{Type: typ}
		}
		return config.StepConfig{Type: typ, Params: map[string]any{k: v}}
	}
	raw := func(typ, k string, v any) config.StepConfig {
		return config.StepConfig{Type: typ, Params: map[string]any{k: v}}
	}
	bad := []struct {
		name string
		cfg  config.PipelineConfig
		want []string
	}{
		{"kv-prefill-decode-mismatch", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.NIXL),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}},
			[]string{`"prefill"`, `"decode"`, "kv_connector=" + kv.NIXL, "kv_connector=" + kv.SGLang, "KV handoff"}},
		{"ec-encode-prefill-mismatch", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.SharedStorage),
			step(steps.DecodeStepName, "", "")}},
			[]string{`"encode"`, `"prefill"`, "ec_connector=" + ec.NIXL, "ec_connector=" + ec.SharedStorage, "EC handoff"}},
		{"ec-encode-decode-mismatch-no-prefill", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.DecodeStepName, steps.ParamECConnector, ec.SharedStorage)}},
			[]string{`"encode"`, `"decode"`, "ec_connector=" + ec.NIXL, "ec_connector=" + ec.SharedStorage, "EC handoff"}},
		// Non-string connector params are a startup error, not a silent ignore.
		{"nonstring-kv-prefill", config.PipelineConfig{Steps: []config.StepConfig{
			raw(steps.PrefillStepName, steps.ParamKVConnector, 42),
			step(steps.DecodeStepName, "", "")}},
			[]string{"prefill:", "kv_connector: expected string, got int"}},
		// Type is checked even on the unused no-encode EC plane, matching
		// step construction (buildECConnector runs regardless).
		{"nonstring-ec-decode-no-encode", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, "", ""),
			raw(steps.DecodeStepName, steps.ParamECConnector, true)}},
			[]string{"decode:", "ec_connector: expected string, got bool"}},
		// Duplicate same-type steps disagreeing must not slip past a
		// per-step-type slot overwrite.
		{"duplicate-prefill-kv", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.NIXL),
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.SGLang),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}},
			[]string{`two "prefill" steps`, "kv_connector", kv.NIXL, kv.SGLang, "KV handoff"}},
		{"duplicate-decode-kv", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.NIXL),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.NIXL),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}},
			[]string{`two "decode" steps`, "kv_connector", kv.NIXL, kv.SGLang, "KV handoff"}},
		{"duplicate-encode-ec", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.EncodeStepName, steps.ParamECConnector, ec.SharedStorage),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.NIXL)}},
			[]string{`two "encode" steps`, "ec_connector", ec.NIXL, ec.SharedStorage, "EC handoff"}},
		{"duplicate-prefill-ec-with-encode", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.SharedStorage)}},
			[]string{`two "prefill" steps`, "ec_connector", ec.NIXL, ec.SharedStorage, "EC handoff"}},
		// Present "" is explicit: it resolves to the plane default
		// (kv-shared-storage) and conflicts with an explicit kv-nixl.
		{"empty-string-vs-explicit-other", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, ""),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.NIXL)}},
			[]string{`"prefill"`, `"decode"`, "kv_connector=" + kv.SharedStorage, "kv_connector=" + kv.NIXL, "KV handoff"}},
		// Present nil is explicit too: paramString maps it to "", so
		// it resolves to the plane default, not the pipeline name.
		{"nil-vs-explicit-other", config.PipelineConfig{Steps: []config.StepConfig{
			raw(steps.PrefillStepName, steps.ParamKVConnector, nil),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.NIXL)}},
			[]string{`"prefill"`, `"decode"`, "kv_connector=" + kv.SharedStorage, "kv_connector=" + kv.NIXL, "KV handoff"}},
		// An inherited duplicate must not overwrite the explicit slot:
		// prefill explicit kv-nixl plus prefill inheriting pipeline
		// kv-sglang still conflicts with decode explicit kv-sglang.
		{"duplicate-inherited-does-not-mask-explicit", config.PipelineConfig{KVConnector: kv.SGLang, Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.NIXL),
			step(steps.PrefillStepName, "", ""),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}},
			[]string{`"prefill"`, `"decode"`, "kv_connector=" + kv.NIXL, "kv_connector=" + kv.SGLang, "KV handoff"}},
		{"duplicate-decode-ec-with-encode", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.DecodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.DecodeStepName, steps.ParamECConnector, ec.SharedStorage)}},
			[]string{`two "decode" steps`, "ec_connector", ec.NIXL, ec.SharedStorage, "EC handoff"}},
		// Detach is not a pardon on the KV plane: the pipeline name is
		// built once so a bad name fails even when every step overrides
		// it with one agreeing name.
		{"bogus-pipeline-kv-detached-still-errors", config.PipelineConfig{KVConnector: "kv-bogus", Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.SGLang),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}},
			[]string{"pipeline:", `unknown kv_connector: "kv-bogus"`}},
	}
	for _, tc := range bad {
		t.Run("bad/"+tc.name, func(t *testing.T) {
			err := validatePipeline(tc.cfg)
			if err == nil {
				t.Fatalf("want error containing %q, got nil", tc.want)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing %q", err, want)
				}
			}
		})
	}
	// At least one bad case through Build, not only validatePipeline:
	// the public entry point must surface the same coherence error.
	t.Run("bad/kv-mismatch-through-build", func(t *testing.T) {
		cfg := bad[0].cfg
		_, err := Build(&config.Config{Pipeline: cfg}, gateway.New(config.GatewayConfig{}))
		if err == nil || !strings.Contains(err.Error(), "KV handoff") {
			t.Fatalf("Build: want KV handoff error, got %v", err)
		}
	})
	good := []struct {
		name string
		cfg  config.PipelineConfig
	}{
		{"pipeline-names-inherited", config.PipelineConfig{KVConnector: kv.NIXL, ECConnector: ec.NIXL, Steps: []config.StepConfig{
			step(steps.EncodeStepName, "", ""), step(steps.PrefillStepName, "", ""), step(steps.DecodeStepName, "", "")}}},
		// KV and EC choices are independent: ec-nixl with kv-shared-storage
		// is coherent within each plane.
		{"planes-independent", config.PipelineConfig{KVConnector: kv.SharedStorage, ECConnector: ec.NIXL, Steps: []config.StepConfig{
			step(steps.EncodeStepName, "", ""), step(steps.PrefillStepName, "", ""), step(steps.DecodeStepName, "", "")}}},
		// The pipeline connector is a default, not a handoff party: steps
		// overriding it with one agreeing name are accepted.
		{"agreeing-kv-overrides-detach-pipeline", config.PipelineConfig{KVConnector: kv.NIXL, Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.SGLang),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}}},
		{"agreeing-ec-overrides", config.PipelineConfig{ECConnector: ec.SharedStorage, Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.DecodeStepName, steps.ParamECConnector, ec.NIXL)}}},
		// Without an encode step the EC plane carries no handoff, so a
		// prefill/decode EC name difference is not rejected.
		{"no-encode-ec-difference", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.DecodeStepName, steps.ParamECConnector, ec.SharedStorage)}}},
		// Same for duplicate same-type EC steps with no encode step:
		// pinned accepted, not silently untested.
		{"no-encode-duplicate-ec-difference", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.SharedStorage),
			step(steps.DecodeStepName, "", "")}}},
		// Present "" on both sides resolves both to the plane default.
		{"empty-string-both-default", config.PipelineConfig{KVConnector: kv.NIXL, Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, ""),
			step(steps.DecodeStepName, steps.ParamKVConnector, "")}}},
		// Single-step pipelines have no pair to compare.
		{"prefill-only", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.NIXL)}}},
		{"decode-only", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}}},
		{"encode-only", config.PipelineConfig{Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL)}}},
		// Present nil on both sides resolves both to the plane default.
		{"nil-both-default", config.PipelineConfig{KVConnector: kv.NIXL, Steps: []config.StepConfig{
			raw(steps.PrefillStepName, steps.ParamKVConnector, nil),
			raw(steps.DecodeStepName, steps.ParamKVConnector, nil)}}},
		// Present "" on every EC party resolves all to the EC default,
		// detaching the pipeline ec-nixl.
		{"ec-empty-string-all-default", config.PipelineConfig{ECConnector: ec.NIXL, Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ""),
			step(steps.PrefillStepName, steps.ParamECConnector, ""),
			step(steps.DecodeStepName, steps.ParamECConnector, "")}}},
		// EC detach differs from KV: ec.Build takes no params map, so
		// there is no pipeline-level pre-validation, and a bogus
		// pipeline EC name fully overridden by agreeing steps is
		// accepted. Pinned so the asymmetry is a stated contract.
		{"bogus-pipeline-ec-detached-accepted", config.PipelineConfig{ECConnector: "ec-bogus", Steps: []config.StepConfig{
			step(steps.EncodeStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.NIXL),
			step(steps.DecodeStepName, steps.ParamECConnector, ec.NIXL)}}},
		// Explicit-equal steps keep the pipeline kv-sglang params:
		// params attach iff the merged name equals the pipeline name.
		{"sglang-params-explicit-equal", config.PipelineConfig{
			KVConnector:       kv.SGLang,
			KVConnectorParams: map[string]any{"bootstrap_port": 9100},
			Steps: []config.StepConfig{
				step(steps.PrefillStepName, steps.ParamKVConnector, kv.SGLang),
				step(steps.DecodeStepName, steps.ParamKVConnector, kv.SGLang)}}},
		// Both steps present "" resolve to the default and detach the
		// pipeline params uniformly; the pipeline name+params pair is
		// still valid together, so the pre-check passes.
		{"sglang-params-detached-empty-both", config.PipelineConfig{
			KVConnector:       kv.SGLang,
			KVConnectorParams: map[string]any{"bootstrap_port": 9100},
			Steps: []config.StepConfig{
				step(steps.PrefillStepName, steps.ParamKVConnector, ""),
				step(steps.DecodeStepName, steps.ParamKVConnector, "")}}},
		// A single explicit override against an inherited pipeline name
		// is a deliberate detach, not a mismatch: prefill inherits
		// pipeline kv-sglang, decode explicitly overrides to shared
		// storage (the decode-only shape).
		{"kv-decode-only-override-detach", config.PipelineConfig{KVConnector: kv.SGLang, Steps: []config.StepConfig{
			step(steps.PrefillStepName, "", ""),
			step(steps.DecodeStepName, steps.ParamKVConnector, kv.SharedStorage)}}},
		{"kv-prefill-only-override-detach", config.PipelineConfig{KVConnector: kv.NIXL, Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, kv.SGLang),
			step(steps.DecodeStepName, "", "")}}},
		// Present "" or nil as the sole explicit party resolves to the
		// plane default and detaches from the inherited pipeline name.
		{"empty-string-sole-explicit-detach", config.PipelineConfig{KVConnector: kv.NIXL, Steps: []config.StepConfig{
			step(steps.PrefillStepName, steps.ParamKVConnector, ""),
			step(steps.DecodeStepName, "", "")}}},
		{"nil-sole-explicit-detach", config.PipelineConfig{KVConnector: kv.NIXL, Steps: []config.StepConfig{
			raw(steps.PrefillStepName, steps.ParamKVConnector, nil),
			step(steps.DecodeStepName, "", "")}}},
		// Same detach rule on the EC plane with an encode step present:
		// one explicit EC override, the other parties inherit.
		{"ec-single-explicit-override-detach", config.PipelineConfig{ECConnector: ec.NIXL, Steps: []config.StepConfig{
			step(steps.EncodeStepName, "", ""),
			step(steps.PrefillStepName, steps.ParamECConnector, ec.SharedStorage),
			step(steps.DecodeStepName, "", "")}}},
		// Pipeline kv-sglang params stay with the inheriting decode
		// step when prefill alone detaches to the plane default.
		{"sglang-params-single-explicit-detach", config.PipelineConfig{
			KVConnector:       kv.SGLang,
			KVConnectorParams: map[string]any{"bootstrap_port": 9100},
			Steps: []config.StepConfig{
				step(steps.PrefillStepName, steps.ParamKVConnector, ""),
				step(steps.DecodeStepName, "", "")}}},
	}
	for _, tc := range good {
		t.Run("good/"+tc.name, func(t *testing.T) {
			if err := validatePipeline(tc.cfg); err != nil {
				t.Fatalf("validatePipeline: %v", err)
			}
			// Validator verdicts must agree with step construction: every
			// accepted config also builds its steps (and their connectors).
			if _, err := Build(&config.Config{Pipeline: tc.cfg}, gateway.New(config.GatewayConfig{})); err != nil {
				t.Fatalf("Build: %v", err)
			}
		})
	}
}

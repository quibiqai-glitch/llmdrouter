/*
Copyright 2025 The Kubernetes Authors.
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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
)

// Every declared code must have a client answer. A code without one reaches
// Envoy as an ext_proc stream error, which failure_mode_allow turns into a
// fail-open bypass of admission, fairness and model rewrite.
func TestFormatError_TotalOverDeclaredCodes(t *testing.T) {
	declared := []string{
		Unknown, BadRequest, Unauthorized, Forbidden, NotFound,
		PreconditionFailed, PayloadTooLarge, RequestTimeout, Internal,
		ServiceUnavailable, ModelServerError, ResourceExhausted,
		ModelServerClientError,
	}
	for _, code := range declared {
		got, err := FormatError(Error{Code: code, Msg: "m"}, reqcommon.APITypeCompletions, "req-1")
		if err != nil {
			t.Errorf("code %s: FormatError error = %v, want a client answer", code, err)
			continue
		}
		if got.StatusCode < 400 || got.StatusCode > 599 {
			t.Errorf("code %s: StatusCode = %d, want 4xx/5xx", code, got.StatusCode)
		}
		if got.GRPCCode == codes.OK {
			t.Errorf("code %s: GRPCCode = OK, want a stated gRPC status", code)
		}
	}
}

func TestFormatError_UnmappedFormsAnswer500WithoutLeaking(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "plain", err: errors.New("db password=hunter2 exploded")},
		{name: "unrecognized_code", err: Error{Code: "Nope", Msg: "secret detail"}},
		{name: "empty_code", err: Error{Msg: "secret detail"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FormatError(tt.err, reqcommon.APITypeCompletions, "req-1")
			if err != nil {
				t.Fatalf("FormatError error = %v, want 500 answer", err)
			}
			if got.StatusCode != http.StatusInternalServerError || got.GRPCCode != codes.Internal {
				t.Errorf("got %d/%v, want 500/Internal", got.StatusCode, got.GRPCCode)
			}
			if strings.Contains(string(got.Body), "hunter2") || strings.Contains(string(got.Body), "secret detail") {
				t.Errorf("body leaks internal message: %s", got.Body)
			}
		})
	}
}

func TestFormatError_ModelServerCodes(t *testing.T) {
	got, err := FormatError(Error{Code: ModelServerError, Msg: "upstream 503"}, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusBadGateway {
		t.Errorf("ModelServerError = %d, %v; want 502", got.StatusCode, err)
	}
	got, err = FormatError(Error{Code: ModelServerClientError, Msg: "upstream 400"}, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusBadRequest {
		t.Errorf("ModelServerClientError = %d, %v; want 400", got.StatusCode, err)
	}
}

func TestCanonicalCodeAndFormatError_UnwrapTypedError(t *testing.T) {
	base := Error{Code: ResourceExhausted, Msg: "no capacity", Headers: map[string]string{RetryAfterHeaderKey: "5"}}
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "value", err: base},
		{name: "pointer", err: &base},
		{name: "wrapped_value", err: fmt.Errorf("rejected: %w", base)},
		{name: "wrapped_pointer", err: fmt.Errorf("rejected: %w", error(&base))},
		{name: "joined", err: errors.Join(base)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := CanonicalCode(tt.err); got != ResourceExhausted {
				t.Errorf("CanonicalCode = %s, want %s", got, ResourceExhausted)
			}
			got, err := FormatError(tt.err, reqcommon.APITypeCompletions, "")
			if err != nil || got.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("FormatError = %d, %v; want 429", got.StatusCode, err)
			}
			if got.Headers[RetryAfterHeaderKey] != "5" {
				t.Errorf("Retry-After header lost: %v", got.Headers)
			}
		})
	}
}

func TestUnmapped_Classification(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "plain", err: errors.New("boom"), want: true},
		{name: "nil", err: nil, want: true},
		{name: "unknown", err: Error{Code: Unknown, Msg: "m"}, want: true},
		{name: "model_server", err: Error{Code: ModelServerError, Msg: "m"}, want: true},
		{name: "model_client", err: Error{Code: ModelServerClientError, Msg: "m"}, want: true},
		{name: "unrecognized", err: Error{Code: "Nope", Msg: "m"}, want: true},
		{name: "empty_code", err: Error{Msg: "m"}, want: true},
		{name: "bad_request", err: Error{Code: BadRequest, Msg: "m"}, want: false},
		{name: "resource_exhausted", err: Error{Code: ResourceExhausted, Msg: "m"}, want: false},
		{name: "internal", err: Error{Code: Internal, Msg: "m"}, want: false},
		{name: "wrapped_mapped", err: fmt.Errorf("wrap: %w", Error{Code: BadRequest, Msg: "m"}), want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Unmapped(tt.err); got != tt.want {
				t.Errorf("Unmapped(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// Join semantics: the first typed error in document order answers, value
// or pointer alike, so a joined 429 pointer stated first keeps its status
// and retry-after instead of losing to a later joined 400 value.
func TestFormatError_JoinFirstTypedWins(t *testing.T) {
	joined := errors.Join(
		&Error{Code: ResourceExhausted, Msg: "cap", Headers: map[string]string{RetryAfterHeaderKey: "9"}},
		Error{Code: BadRequest, Msg: "bad"},
	)
	got, err := FormatError(joined, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("FormatError(joined) = %d, %v; want 429", got.StatusCode, err)
	}
	if got.Headers[RetryAfterHeaderKey] != "9" {
		t.Errorf("Retry-After = %v, want 9 from the first joined error", got.Headers)
	}
	if Unmapped(joined) {
		t.Errorf("Unmapped(joined mapped halves) = true, want false")
	}
}

// A mapped half must not hide an unmapped half from the counter: every
// joined part is classified, in either order.
func TestUnmapped_JoinedHalvesAllCounted(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "plain_then_mapped", err: errors.Join(errors.New("boom"), Error{Code: BadRequest, Msg: "bad"}), want: true},
		{name: "mapped_then_plain", err: errors.Join(Error{Code: BadRequest, Msg: "bad"}, errors.New("boom")), want: true},
		{name: "mapped_then_unknown", err: errors.Join(Error{Code: BadRequest, Msg: "bad"}, Error{Code: Unknown, Msg: "m"}), want: true},
		{name: "mapped_then_mapped", err: errors.Join(Error{Code: BadRequest, Msg: "bad"}, &Error{Code: ResourceExhausted, Msg: "cap"}), want: false},
		{name: "wrapped_mapped", err: fmt.Errorf("rejected: %w", Error{Code: BadRequest, Msg: "bad"}), want: false},
		{name: "nested_join_plain", err: errors.Join(Error{Code: BadRequest, Msg: "bad"}, errors.Join(errors.New("boom"))), want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Unmapped(tt.err); got != tt.want {
				t.Errorf("Unmapped = %v, want %v", got, tt.want)
			}
		})
	}
}

type cyclicError struct{}

func (cyclicError) Error() string   { return "cycle" }
func (c cyclicError) Unwrap() error { return c }

// A cyclic Unwrap chain must not hang the processor: traversal is bounded
// and the error is answered as a sanitized 500.
func TestFormatError_CyclicUnwrapAnswers500(t *testing.T) {
	got, err := FormatError(cyclicError{}, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusInternalServerError {
		t.Fatalf("FormatError(cyclic) = %d, %v; want 500", got.StatusCode, err)
	}
	if !Unmapped(cyclicError{}) {
		t.Errorf("Unmapped(cyclic) = false, want true")
	}
	if code := CanonicalCode(cyclicError{}); code != Unknown {
		t.Errorf("CanonicalCode(cyclic) = %q, want Unknown", code)
	}
}

func TestFormatError_NilAndTypedNilAnswer500Sanitized(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "nil", err: nil},
		{name: "typed_nil_pointer", err: error((*Error)(nil))},
		{name: "wrapped_typed_nil_pointer", err: fmt.Errorf("wrap: %w", error((*Error)(nil)))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FormatError(tt.err, reqcommon.APITypeCompletions, "")
			if err != nil || got.StatusCode != http.StatusInternalServerError || got.GRPCCode != codes.Internal {
				t.Fatalf("FormatError = %d/%v, %v; want 500/Internal", got.StatusCode, got.GRPCCode, err)
			}
			if !strings.Contains(string(got.Body), "internal error") {
				t.Errorf("body = %s, want sanitized internal error", got.Body)
			}
		})
	}
}

// Sanitization scope: Unknown and ModelServerError keep their status but
// not their message or headers. Internal keeps its message, because the
// director builds that text for the client.
func TestFormatError_UnknownAndModelServerSanitizedInternalKept(t *testing.T) {
	got, err := FormatError(Error{Code: Unknown, Msg: "secret detail", Headers: map[string]string{"x-debug": "secret"}}, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusInternalServerError {
		t.Fatalf("FormatError(Unknown) = %d, %v; want 500", got.StatusCode, err)
	}
	if strings.Contains(string(got.Body), "secret detail") || len(got.Headers) != 0 {
		t.Errorf("Unknown answer leaks message or headers: body=%s headers=%v", got.Body, got.Headers)
	}
	got, err = FormatError(Error{Code: ModelServerError, Msg: "upstream secret"}, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusBadGateway {
		t.Fatalf("FormatError(ModelServerError) = %d, %v; want 502", got.StatusCode, err)
	}
	if strings.Contains(string(got.Body), "upstream secret") || !strings.Contains(string(got.Body), "model server error") {
		t.Errorf("ModelServerError body = %s, want generic model server error", got.Body)
	}
	got, err = FormatError(Error{Code: Internal, Msg: "stated reason"}, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusInternalServerError {
		t.Fatalf("FormatError(Internal) = %d, %v; want 500", got.StatusCode, err)
	}
	if !strings.Contains(string(got.Body), "stated reason") {
		t.Errorf("body = %s, want Internal message kept", got.Body)
	}
}

// CanonicalCode is a closed set: unrecognized and empty codes read as
// Unknown, so they cannot grow metric label cardinality.
func TestCanonicalCode_UnrecognizedAndEmptyReadUnknown(t *testing.T) {
	if got := CanonicalCode(Error{Code: "Nope", Msg: "m"}); got != Unknown {
		t.Errorf("CanonicalCode(unrecognized) = %q, want Unknown", got)
	}
	if got := CanonicalCode(Error{Msg: "m"}); got != Unknown {
		t.Errorf("CanonicalCode(empty) = %q, want Unknown", got)
	}
	if got := CanonicalCode(errors.New("plain")); got != Unknown {
		t.Errorf("CanonicalCode(plain) = %q, want Unknown", got)
	}
	if got := CanonicalCode(Error{Code: ResourceExhausted, Msg: "m"}); got != ResourceExhausted {
		t.Errorf("CanonicalCode(mapped) = %q, want ResourceExhausted", got)
	}
}

type nilUnwrapError struct{}

func (nilUnwrapError) Error() string { return "wrapper of nothing" }
func (nilUnwrapError) Unwrap() error { return nil }

type emptyJoinError struct{}

func (emptyJoinError) Error() string   { return "join of nothing" }
func (emptyJoinError) Unwrap() []error { return []error{nil, nil} }

// A wrapper around nothing has no stated client answer: it must count as
// unmapped, alone and joined beside a mapped half.
func TestUnmapped_WrapperOfNothing(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "nil_unwrap", err: nilUnwrapError{}},
		{name: "empty_join", err: emptyJoinError{}},
		{name: "mapped_then_nil_unwrap", err: errors.Join(Error{Code: BadRequest, Msg: "bad"}, nilUnwrapError{})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !Unmapped(tt.err) {
				t.Errorf("Unmapped(%v) = false, want true", tt.err)
			}
			got, err := FormatError(tt.err, reqcommon.APITypeCompletions, "")
			if err != nil || got.StatusCode < 400 {
				t.Errorf("FormatError = %d, %v; want 4xx/5xx answer", got.StatusCode, err)
			}
		})
	}
}

// A header Envoy cannot serialize must not ride the ImmediateResponse: a
// rejected reply is a stream error, which failure_mode_allow fails open.
// Invalid headers are dropped, valid ones (retry-after) survive.
func TestFormatError_InvalidHeadersDropped(t *testing.T) {
	got, err := FormatError(Error{Code: ResourceExhausted, Msg: "cap", Headers: map[string]string{
		RetryAfterHeaderKey: "5",
		"x-bad":             "a\r\nx-injected: 1",
		"bad key":           "v",
		"x-nul":             "a\x00b",
		"":                  "v",
	}}, reqcommon.APITypeCompletions, "")
	if err != nil || got.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("FormatError = %d, %v; want 429", got.StatusCode, err)
	}
	if len(got.Headers) != 1 || got.Headers[RetryAfterHeaderKey] != "5" {
		t.Errorf("headers = %v, want only retry-after=5", got.Headers)
	}
}

// Case variants of one header are one header to Envoy and net/http. Keeping
// both makes the winner depend on map iteration order downstream.
func TestFormatError_CaseVariantHeadersDeduped(t *testing.T) {
	got, err := FormatError(Error{Code: ResourceExhausted, Msg: "cap", Headers: map[string]string{
		"Retry-After": "5", "retry-after": "9",
	}}, reqcommon.APITypeCompletions, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Headers) != 1 {
		t.Errorf("headers = %v, want one retry-after", got.Headers)
	}
}

// Exact oracle: every declared code maps to one stated HTTP status.
// Range checks alone would pass a wrong-but-4xx mapping.
func TestFormatError_ExactStatusOracle(t *testing.T) {
	for code, want := range map[string]int{
		Unknown: 500, BadRequest: 400, Unauthorized: 401, Forbidden: 403,
		NotFound: 404, PreconditionFailed: 412, PayloadTooLarge: 413,
		RequestTimeout: 408, Internal: 500, ServiceUnavailable: 503,
		ModelServerError: 502, ResourceExhausted: 429, ModelServerClientError: 400,
	} {
		got, err := FormatError(Error{Code: code, Msg: "m"}, reqcommon.APITypeCompletions, "req-1")
		if err != nil || got.StatusCode != want {
			t.Errorf("code %s: got %d, %v; want %d", code, got.StatusCode, err, want)
		}
	}
}

func BenchmarkFormatError(b *testing.B) {
	for _, bm := range []struct {
		name string
		err  error
	}{
		{"mapped", Error{Code: ResourceExhausted, Msg: "no capacity"}},
		{"unmapped_plain", errors.New("boom")},
		{"joined", errors.Join(Error{Code: BadRequest, Msg: "bad"}, errors.New("boom"))},
	} {
		b.Run(bm.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := FormatError(bm.err, reqcommon.APITypeCompletions, "req-1"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

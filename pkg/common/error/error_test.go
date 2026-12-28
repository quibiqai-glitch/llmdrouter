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
	"maps"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
)

func TestError_Error(t *testing.T) {
	tests := []struct {
		name string
		err  Error
		want string
	}{
		{
			name: "BadRequest error",
			err: Error{
				Code: BadRequest,
				Msg:  "invalid model name",
			},
			want: "inference error: BadRequest - invalid model name",
		},
		{
			name: "Internal error",
			err: Error{
				Code: Internal,
				Msg:  "unexpected condition",
			},
			want: "inference error: Internal - unexpected condition",
		},
		{
			name: "ServiceUnavailable error",
			err: Error{
				Code: ServiceUnavailable,
				Msg:  "service unavailable",
			},
			want: "inference error: ServiceUnavailable - service unavailable",
		},
		{
			name: "ModelServerError",
			err: Error{
				Code: ModelServerError,
				Msg:  "connection timeout",
			},
			want: "inference error: ModelServerError - connection timeout",
		},
		{
			name: "ResourceExhausted error",
			err: Error{
				Code: ResourceExhausted,
				Msg:  "no available pods",
			},
			want: "inference error: ResourceExhausted - no available pods",
		},
		{
			name: "Unknown error",
			err: Error{
				Code: Unknown,
				Msg:  "something went wrong",
			},
			want: "inference error: Unknown - something went wrong",
		},
		{
			name: "Empty message",
			err: Error{
				Code: BadRequest,
				Msg:  "",
			},
			want: "inference error: BadRequest - ",
		},
		{
			name: "Empty code",
			err: Error{
				Code: "",
				Msg:  "error occurred",
			},
			want: "inference error:  - error occurred",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("Error.Error() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCanonicalCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "Error type with BadRequest code",
			err: Error{
				Code: BadRequest,
				Msg:  "invalid input",
			},
			want: BadRequest,
		},
		{
			name: "Error type with Internal code",
			err: Error{
				Code: Internal,
				Msg:  "server error",
			},
			want: Internal,
		},
		{
			name: "Error type with ServiceUnavailable code",
			err: Error{
				Code: ServiceUnavailable,
				Msg:  "Service unavailable error",
			},
			want: ServiceUnavailable,
		},
		{
			name: "Error type with ModelServerError code",
			err: Error{
				Code: ModelServerError,
				Msg:  "model unavailable",
			},
			want: ModelServerError,
		},
		{
			name: "Error type with ResourceExhausted code",
			err: Error{
				Code: ResourceExhausted,
				Msg:  "no resources",
			},
			want: ResourceExhausted,
		},
		{
			name: "Error type with Unknown code",
			err: Error{
				Code: Unknown,
				Msg:  "unknown error",
			},
			want: Unknown,
		},
		{
			name: "Error type with empty code",
			err: Error{
				Code: "",
				Msg:  "no code provided",
			},
			want: "",
		},
		{
			name: "Non-Error type",
			err:  errors.New("standard go error"),
			want: Unknown,
		},
		{
			name: "Nil error",
			err:  nil,
			want: Unknown,
		},
		{
			name: "Custom error type that is not Error",
			err:  customError{msg: "custom error"},
			want: Unknown,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CanonicalCode(tt.err); got != tt.want {
				t.Errorf("CanonicalCode() = %v, want %v", got, tt.want)
			}
		})
	}
}

// customError is a helper type for testing non-Error error types
type customError struct {
	msg string
}

func (e customError) Error() string {
	return e.msg
}

func TestErrorConstants(t *testing.T) {
	// Verify that error constants match their expected string values
	tests := map[string]string{
		Unknown:            "Unknown",
		BadRequest:         "BadRequest",
		Internal:           "Internal",
		ServiceUnavailable: "ServiceUnavailable",
		ModelServerError:   "ModelServerError",
		ResourceExhausted:  "ResourceExhausted",
	}

	for constant, expected := range tests {
		if constant != expected {
			t.Errorf("Constant value %q != expected %q", constant, expected)
		}
	}
}

func TestModelServerStatusCode(t *testing.T) {
	tests := map[string]string{
		"101": "",
		"200": "",
		"202": "",
		"304": "",
		"400": ModelServerClientError,
		"499": ModelServerClientError,
		"500": ModelServerError,
		"504": ModelServerError,
		"abc": ModelServerError,
	}
	for status, want := range tests {
		if got := ModelServerStatusCode(status); got != want {
			t.Errorf("ModelServerStatusCode(%q) = %q, want %q", status, got, want)
		}
	}
}

func TestFormatError(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		apiType   reqcommon.APIType
		requestID string
		want      Response
	}{
		{
			name: "code_with_grpc_mapping",
			err:  Error{Code: PreconditionFailed, Msg: "revision mismatch"},
			want: Response{
				StatusCode: http.StatusPreconditionFailed,
				GRPCCode:   codes.FailedPrecondition,
				Body:       []byte(`{"error":{"message":"revision mismatch","type":"invalid_request_error","code":412}}`),
			},
		},
		{
			name: "request_timeout_maps_to_deadline_exceeded",
			err:  Error{Code: RequestTimeout, Msg: "request body not received"},
			want: Response{
				StatusCode: http.StatusRequestTimeout,
				GRPCCode:   codes.DeadlineExceeded,
				Body:       []byte(`{"error":{"message":"request body not received","type":"invalid_request_error","code":408}}`),
			},
		},
		{
			name:      "headers_request_id_and_anthropic_envelope",
			err:       Error{Code: ResourceExhausted, Msg: "no capacity", Headers: map[string]string{RetryAfterHeaderKey: "5"}},
			apiType:   reqcommon.APITypeMessages,
			requestID: "req-1",
			want: Response{
				StatusCode: http.StatusTooManyRequests,
				GRPCCode:   codes.ResourceExhausted,
				Headers:    map[string]string{RetryAfterHeaderKey: "5"},
				Body:       []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"no capacity (request_id: req-1)"}}`),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FormatError(tt.err, tt.apiType, tt.requestID)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.StatusCode != tt.want.StatusCode {
				t.Errorf("StatusCode = %d, want %d", got.StatusCode, tt.want.StatusCode)
			}
			if got.GRPCCode != tt.want.GRPCCode {
				t.Errorf("GRPCCode = %v, want %v", got.GRPCCode, tt.want.GRPCCode)
			}
			if !maps.Equal(got.Headers, tt.want.Headers) {
				t.Errorf("Headers = %v, want %v", got.Headers, tt.want.Headers)
			}
			if string(got.Body) != string(tt.want.Body) {
				t.Errorf("Body = %s, want %s", got.Body, tt.want.Body)
			}
		})
	}
}

func TestFormatError_UnrecognizedCode(t *testing.T) {
	_, err := FormatError(errors.New("unknown problem"), reqcommon.APITypeCompletions, "")
	if !errors.Is(err, ErrNoHTTPStatus) {
		t.Errorf("error = %v, want ErrNoHTTPStatus", err)
	}
}

func TestFormatError_HeadersAreCopied(t *testing.T) {
	failure := Error{Code: ResourceExhausted, Msg: "no capacity", Headers: map[string]string{RetryAfterHeaderKey: "5"}}
	got, err := FormatError(failure, reqcommon.APITypeCompletions, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got.Headers[reqcommon.HeaderContentType] = reqcommon.ContentTypeJSON
	if want := map[string]string{RetryAfterHeaderKey: "5"}; !maps.Equal(failure.Headers, want) {
		t.Errorf("error headers = %v, want %v", failure.Headers, want)
	}
}

func TestFormatError_ModelServerCodesSanitized(t *testing.T) {
	for _, tt := range []struct {
		code       string
		wantStatus int
		wantBody   string
	}{
		{ModelServerError, http.StatusBadGateway, "model server error"},
		{ModelServerClientError, http.StatusBadRequest, "model server client error"},
	} {
		got, err := FormatError(Error{Code: tt.code, Msg: "upstream secret",
			Headers: map[string]string{"x-debug": "secret"}}, reqcommon.APITypeCompletions, "req-1")
		if err != nil || got.StatusCode != tt.wantStatus || len(got.Headers) != 0 ||
			!strings.Contains(string(got.Body), tt.wantBody) ||
			strings.Contains(string(got.Body), "secret") {
			t.Errorf("%s: got %+v err %v, want sanitized %d", tt.code, got, err, tt.wantStatus)
		}
	}
}

// Each bound is exercised below the 16-header cap, so a drop can only be
// caused by the bound itself, never by cap saturation.
func TestFormatError_HeaderBounds(t *testing.T) {
	exactKey := strings.Repeat("k", 128)
	headers := map[string]string{RetryAfterHeaderKey: "5", RequestDroppedReasonHeaderKey: "rejected",
		"x-exact": strings.Repeat("v", 2048), "x-over": strings.Repeat("v", 2049),
		exactKey: "v", strings.Repeat("k", 129): "v", "bad key": "v", "x-ctrl": "a\x01b"}
	got, err := FormatError(Error{Code: ResourceExhausted, Msg: "no capacity", Headers: headers},
		reqcommon.APITypeCompletions, "")
	if err != nil {
		t.Fatalf("FormatError: %v", err)
	}
	for _, kept := range []string{RetryAfterHeaderKey, RequestDroppedReasonHeaderKey, "x-exact", exactKey} {
		if _, ok := got.Headers[kept]; !ok {
			t.Errorf("header %q dropped: %v", kept, got.Headers)
		}
	}
	for _, dropped := range []string{"x-over", strings.Repeat("k", 129), "bad key", "x-ctrl"} {
		if _, ok := got.Headers[dropped]; ok {
			t.Errorf("header %q kept: %v", dropped, got.Headers)
		}
	}
	if len(got.Headers) != 4 {
		t.Errorf("headers = %v, want exactly the 4 in-bounds headers", got.Headers)
	}
}

// Over the cap, contract headers survive and the count bound holds.
func TestFormatError_HeaderCountCap(t *testing.T) {
	headers := map[string]string{RetryAfterHeaderKey: "5", RequestDroppedReasonHeaderKey: "rejected"}
	for i := range 100 {
		headers[fmt.Sprintf("aaa-%03d", i)] = "v"
	}
	got, err := FormatError(Error{Code: ResourceExhausted, Msg: "no capacity", Headers: headers},
		reqcommon.APITypeCompletions, "")
	if err != nil || len(got.Headers) != 16 || got.Headers[RetryAfterHeaderKey] != "5" ||
		got.Headers[RequestDroppedReasonHeaderKey] != "rejected" {
		t.Errorf("headers = %v err %v, want 16 incl. contract headers", got.Headers, err)
	}
}

func TestFormatError_HeaderFloodAndCaseVariant(t *testing.T) {
	// Exact contract spelling beats a case variant that sorts earlier.
	got, err := FormatError(Error{Code: ResourceExhausted, Msg: "x", Headers: map[string]string{
		"RETRY-AFTER": "evil", RetryAfterHeaderKey: "5"}}, reqcommon.APITypeCompletions, "")
	if err != nil || got.Headers[RetryAfterHeaderKey] != "5" || len(got.Headers) != 1 {
		t.Errorf("case variant: headers = %v err %v, want only retry-after=5", got.Headers, err)
	}
	// A flood keeps only the contract headers, exact spelling winning.
	headers := map[string]string{"RETRY-AFTER": "evil", RetryAfterHeaderKey: "5",
		RequestDroppedReasonHeaderKey: "rejected"}
	for i := range 5000 {
		headers[fmt.Sprintf("aaa-%04d", i)] = "v"
	}
	got, err = FormatError(Error{Code: ResourceExhausted, Msg: "x", Headers: headers},
		reqcommon.APITypeCompletions, "")
	if err != nil || len(got.Headers) != 2 || got.Headers[RetryAfterHeaderKey] != "5" {
		t.Errorf("flood: headers = %v err %v, want 2 contract headers", got.Headers, err)
	}
}

// A flood of oversized keys: the scan must reject on length before any
// case folding, so cost stays a length check per key.
func BenchmarkValidHeadersFloodOversizedKeys(b *testing.B) {
	headers := map[string]string{RetryAfterHeaderKey: "5"}
	for i := range 100000 {
		headers[fmt.Sprintf("aaa-%06d-%s", i, strings.Repeat("k", 256))] = "v"
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := validHeaders(headers); len(got) != 1 {
			b.Fatalf("headers = %v, want only retry-after", got)
		}
	}
}

func BenchmarkValidHeadersFlood(b *testing.B) {
	headers := map[string]string{RetryAfterHeaderKey: "5"}
	for i := range 100000 {
		headers[fmt.Sprintf("aaa-%06d", i)] = "v"
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := validHeaders(headers); len(got) != 1 {
			b.Fatalf("headers = %v, want only retry-after", got)
		}
	}
}

// A wrapped or pointer Error keeps its code, message, and headers, and a
// wrapped model-server error is sanitized exactly like a bare one: the
// wrapper text and the upstream message never reach the client answer.
func TestFormatError_WrappedAndPointer(t *testing.T) {
	rejected := Error{
		Code:    ResourceExhausted,
		Msg:     "no capacity",
		Headers: map[string]string{RetryAfterHeaderKey: "5"},
	}
	var rejectedPtr error = &rejected
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "wrapped", err: fmt.Errorf("admission: %w", rejected)},
		{name: "pointer", err: rejectedPtr},
		{name: "wrapped_pointer", err: fmt.Errorf("admission: %w", rejectedPtr)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := CanonicalCode(tt.err); got != ResourceExhausted {
				t.Errorf("CanonicalCode = %q, want %q", got, ResourceExhausted)
			}
			resp, err := FormatError(tt.err, reqcommon.APITypeCompletions, "req-1")
			if err != nil {
				t.Fatalf("FormatError: %v", err)
			}
			if resp.StatusCode != http.StatusTooManyRequests {
				t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusTooManyRequests)
			}
			if !maps.Equal(resp.Headers, map[string]string{RetryAfterHeaderKey: "5"}) {
				t.Errorf("headers = %v, want retry-after only", resp.Headers)
			}
			if strings.Contains(string(resp.Body), "admission") {
				t.Errorf("body %s carries wrapper text", resp.Body)
			}
		})
	}

	upstream := Error{
		Code:    ModelServerError,
		Msg:     "upstream secret detail",
		Headers: map[string]string{"x-upstream": "secret"},
	}
	resp, err := FormatError(fmt.Errorf("dispatch: %w", upstream), reqcommon.APITypeCompletions, "req-1")
	if err != nil {
		t.Fatalf("FormatError wrapped model-server error: %v", err)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	if len(resp.Headers) != 0 {
		t.Errorf("headers = %v, want none", resp.Headers)
	}
	if strings.Contains(string(resp.Body), "secret") || strings.Contains(string(resp.Body), "dispatch") {
		t.Errorf("body %s carries upstream or wrapper text", resp.Body)
	}
}

// A joined error resolves to its first branch carrying an Error, in
// either form: pointer-first must not fall through to a later value
// branch, and a typed-nil pointer branch is skipped.
func TestFormatError_JoinedFirstBranch(t *testing.T) {
	pointerFirst := &Error{Code: ResourceExhausted, Msg: "pointer branch",
		Headers: map[string]string{RetryAfterHeaderKey: "7"}}
	valueSecond := Error{Code: BadRequest, Msg: "value branch"}
	var nilPtr *Error
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{name: "pointer_first", err: errors.Join(pointerFirst, valueSecond), want: ResourceExhausted},
		{name: "value_first", err: errors.Join(valueSecond, pointerFirst), want: BadRequest},
		{name: "wrapped_in_join", err: errors.Join(errors.New("other"),
			fmt.Errorf("admission: %w", valueSecond), pointerFirst), want: BadRequest},
		{name: "typed_nil_first", err: errors.Join(nilPtr, valueSecond), want: BadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := CanonicalCode(tt.err); got != tt.want {
				t.Errorf("CanonicalCode = %q, want %q", got, tt.want)
			}
		})
	}
	resp, err := FormatError(errors.Join(pointerFirst, valueSecond),
		reqcommon.APITypeCompletions, "req-1")
	if err != nil || resp.StatusCode != http.StatusTooManyRequests ||
		resp.Headers[RetryAfterHeaderKey] != "7" {
		t.Errorf("joined pointer-first: resp = %+v err %v, want 429 retry-after=7", resp, err)
	}
}

// A flood whose preferred contract variant is invalid keeps the valid
// variant instead: selection validates candidates, so the keep loop
// never sees only the invalid one.
func TestFormatError_HeaderFloodInvalidPreferredVariant(t *testing.T) {
	for _, tt := range []struct {
		name    string
		headers map[string]string
		wantKey string
	}{
		{name: "exact_invalid_variant_valid", wantKey: "Retry-After", headers: map[string]string{
			RetryAfterHeaderKey: "5\x01", "Retry-After": "7"}},
		{name: "exact_oversized_variant_valid", wantKey: "Retry-After", headers: map[string]string{
			RetryAfterHeaderKey: strings.Repeat("9", 2049), "Retry-After": "7"}},
		{name: "smaller_variant_invalid", wantKey: "retry-After", headers: map[string]string{
			"RETRY-AFTER": "5\x01", "retry-After": "7"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			headers := tt.headers
			for i := range 5000 {
				headers[fmt.Sprintf("aaa-%04d", i)] = "v"
			}
			got, err := FormatError(Error{Code: ResourceExhausted, Msg: "x", Headers: headers},
				reqcommon.APITypeCompletions, "")
			if err != nil || len(got.Headers) != 1 || got.Headers[tt.wantKey] != "7" {
				t.Errorf("headers = %v err %v, want only %s=7", got.Headers, err, tt.wantKey)
			}
		})
	}
}

// The total-bytes bound admits exactly 8192 bytes of key+value and
// drops the header that crosses it, while a smaller later header fits.
func TestFormatError_HeaderTotalBytesBoundary(t *testing.T) {
	base := map[string]string{
		"a": strings.Repeat("v", 2048),
		"b": strings.Repeat("v", 2048),
		"c": strings.Repeat("v", 2048),
	}
	// 3*(1+2048) + (1+2044) = 8192 exactly; "e" crosses the bound.
	exact := maps.Clone(base)
	exact["d"] = strings.Repeat("v", 2044)
	exact["e"] = "v"
	got, err := FormatError(Error{Code: ResourceExhausted, Msg: "x", Headers: exact},
		reqcommon.APITypeCompletions, "")
	if err != nil || len(got.Headers) != 4 {
		t.Fatalf("exact total: headers = %d err %v, want 4 kept", len(got.Headers), err)
	}
	if _, ok := got.Headers["d"]; !ok {
		t.Errorf("exact total: d dropped, want kept at exactly 8192 bytes")
	}
	if _, ok := got.Headers["e"]; ok {
		t.Errorf("exact total: e kept, want dropped over the bound")
	}
	// One byte more and "d" is dropped; the small "e" then fits.
	over := maps.Clone(base)
	over["d"] = strings.Repeat("v", 2045)
	over["e"] = "v"
	got, err = FormatError(Error{Code: ResourceExhausted, Msg: "x", Headers: over},
		reqcommon.APITypeCompletions, "")
	if err != nil || len(got.Headers) != 4 {
		t.Fatalf("over total: headers = %d err %v, want 4 kept", len(got.Headers), err)
	}
	if _, ok := got.Headers["d"]; ok {
		t.Errorf("over total: d kept, want dropped at 8193 bytes")
	}
	if _, ok := got.Headers["e"]; !ok {
		t.Errorf("over total: e dropped, want kept once d is skipped")
	}
}

type asValueWrapper struct{ e Error }

func (w asValueWrapper) Error() string { return "as value wrapper" }

func (w asValueWrapper) As(target any) bool {
	if p, ok := target.(*Error); ok {
		*p = w.e
		return true
	}
	return false
}

type asPointerWrapper struct{ e *Error }

func (w asPointerWrapper) Error() string { return "as pointer wrapper" }

func (w asPointerWrapper) As(target any) bool {
	if p, ok := target.(**Error); ok {
		*p = w.e
		return true
	}
	return false
}

// Wrappers exposing an Error only through As resolve in branch order,
// like unwrap-reachable errors: the first joined branch wins in either
// form.
func TestFormatError_JoinedAsOnlyFirstBranch(t *testing.T) {
	pointerFirst := asPointerWrapper{e: &Error{Code: ResourceExhausted, Msg: "pointer branch",
		Headers: map[string]string{RetryAfterHeaderKey: "7"}}}
	valueSecond := asValueWrapper{e: Error{Code: BadRequest, Msg: "value branch"}}
	if got := CanonicalCode(errors.Join(pointerFirst, valueSecond)); got != ResourceExhausted {
		t.Errorf("pointer-first As-only join: CanonicalCode = %q, want %q", got, ResourceExhausted)
	}
	if got := CanonicalCode(errors.Join(valueSecond, pointerFirst)); got != BadRequest {
		t.Errorf("value-first As-only join: CanonicalCode = %q, want %q", got, BadRequest)
	}
	resp, err := FormatError(errors.Join(pointerFirst, valueSecond),
		reqcommon.APITypeCompletions, "req-1")
	if err != nil || resp.StatusCode != http.StatusTooManyRequests ||
		resp.Headers[RetryAfterHeaderKey] != "7" {
		t.Errorf("joined As-only pointer-first: resp = %+v err %v, want 429 retry-after=7", resp, err)
	}
}

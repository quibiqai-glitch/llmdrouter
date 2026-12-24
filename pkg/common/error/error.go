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
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"

	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
)

// RequestDroppedReasonHeaderKey is the HTTP response header that communicates the specific
// reason the EPP dropped a request.
const RequestDroppedReasonHeaderKey = "x-llm-d-request-dropped-reason"

// RetryAfterHeaderKey is the HTTP response header carrying the advisory retry delay on capacity
// rejections, in RFC 9110 delta-seconds.
const RetryAfterHeaderKey = "retry-after"

// RequestDroppedReason is the reason a request was rejected before dispatch or evicted after dispatch.
type RequestDroppedReason string

const (
	// Rejected — request never reached an inference server.
	RequestDroppedReasonSaturated        RequestDroppedReason = "rejected-saturated"
	RequestDroppedReasonFlowLimit        RequestDroppedReason = "rejected-flow-limit"
	RequestDroppedReasonNoEndpoints      RequestDroppedReason = "rejected-no-endpoints"
	RequestDroppedReasonTTLExpired       RequestDroppedReason = "rejected-ttl-expired"
	RequestDroppedReasonContextCancelled RequestDroppedReason = "rejected-context-cancelled"
	RequestDroppedReasonShuttingDown     RequestDroppedReason = "rejected-shutting-down"
	RequestDroppedReasonInternal         RequestDroppedReason = "rejected-internal"
	RequestDroppedReasonOverQuota        RequestDroppedReason = "rejected-over-quota"
	RequestDroppedReasonSizeLimit        RequestDroppedReason = "rejected-size-limit"

	// Evicted — request was dispatched to an inference server and then killed.
	// The generic "evicted" reason is the current default used by ImmediateResponseEvictor.Evict().
	// The specific sub-reasons are forward-looking for when EvictN() callers specify why they're evicting.
	RequestDroppedReasonEvicted              RequestDroppedReason = "evicted"
	RequestDroppedReasonEvictedQueuePressure RequestDroppedReason = "evicted-queue-pressure"
	RequestDroppedReasonEvictedPriority      RequestDroppedReason = "evicted-priority"
)

// Error is an error struct for errors returned by the epp/bbr server.
type Error struct {
	Code    string
	Msg     string
	Headers map[string]string
}

const (
	Unknown            = "Unknown"
	BadRequest         = "BadRequest"
	Unauthorized       = "Unauthorized"
	Forbidden          = "Forbidden"
	NotFound           = "NotFound"
	PreconditionFailed = "PreconditionFailed"
	PayloadTooLarge    = "PayloadTooLarge"
	RequestTimeout     = "RequestTimeout"
	Internal           = "Internal"
	ServiceUnavailable = "ServiceUnavailable"
	ModelServerError   = "ModelServerError"
	ResourceExhausted  = "ResourceExhausted"
	// ModelServerClientError is a 4xx response from a model server. ModelServerError is a 5xx.
	ModelServerClientError = "ModelServerClientError"
)

// Error returns a string version of the error.
func (e Error) Error() string {
	return fmt.Sprintf("inference error: %s - %s", e.Code, e.Msg)
}

// maxErrorWalk bounds error-tree traversal. A cyclic Unwrap chain would
// otherwise loop forever in AsError, CanonicalCode and Unmapped, and a
// reachable error that hangs the processor fails open by timeout. Past the
// bound the error is treated as unmapped and answered as Internal.
const maxErrorWalk = 10000

// walkErrors visits err and every error it wraps or joins, in document
// order, until visit returns false. It returns false when the walk hit
// maxErrorWalk, which means the tree is cyclic or absurdly deep.
func walkErrors(err error, visit func(error) bool) bool {
	stack := []error{err}
	for n := 0; len(stack) > 0; n++ {
		if n >= maxErrorWalk {
			return false
		}
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == nil {
			continue
		}
		if !visit(cur) {
			return true
		}
		switch u := cur.(type) {
		case interface{ Unwrap() []error }:
			children := u.Unwrap()
			for i := len(children) - 1; i >= 0; i-- {
				stack = append(stack, children[i])
			}
		case interface{ Unwrap() error }:
			if child := u.Unwrap(); child != nil {
				stack = append(stack, child)
			}
		}
	}
	return true
}

func typedError(err error) (Error, bool) {
	switch e := err.(type) {
	case Error:
		return e, true
	case *Error:
		if e != nil {
			return *e, true
		}
	}
	return Error{}, false
}

// AsError returns the first typed Error carried by err in document order,
// unwrapping wrapped and joined errors and accepting both Error and
// *Error. Document order is the errors.As rule for a single target type;
// a joined *Error stated first wins over a joined Error stated second, so
// its headers survive. The second result is false when err carries no
// typed Error.
func AsError(err error) (Error, bool) {
	var found Error
	ok := false
	walkErrors(err, func(cur error) bool {
		if e, isTyped := typedError(cur); isTyped {
			found, ok = e, true
			return false
		}
		return true
	})
	return found, ok
}

// CanonicalCode returns the error's canonical code. The set is closed: an
// unrecognized or empty code, and an error with no typed Error, all read
// as Unknown, so a dynamic code string cannot grow metric label
// cardinality through this function.
func CanonicalCode(err error) string {
	if e, ok := AsError(err); ok {
		if _, known := httpCodes[e.Code]; known {
			return e.Code
		}
	}
	return Unknown
}

// Unmapped reports whether any part of err has no stated client answer of
// its own: a plain error leaf, an unrecognized or empty code, or one of
// the codes that only classify an outcome (Unknown, ModelServerError,
// ModelServerClientError). Every joined half is checked, so a mapped half
// cannot hide an unmapped half from the counter. A wrapper around a mapped
// error is not itself unmapped. FormatError still answers these; Unmapped
// exists so callers can count how often the fallback answer is used.
func Unmapped(err error) bool {
	if err == nil {
		return true
	}
	unmapped := false
	complete := walkErrors(err, func(cur error) bool {
		if e, isTyped := typedError(cur); isTyped {
			switch e.Code {
			case Unknown, ModelServerError, ModelServerClientError:
				unmapped = true
			default:
				if _, known := httpCodes[e.Code]; !known {
					unmapped = true
				}
			}
			return !unmapped
		}
		// A plain leaf has no stated answer. A wrapper is judged by what
		// it wraps, so only leaves count here. A wrapper around nothing
		// (nil or all-nil children) wraps no answer either.
		switch u := cur.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range u.Unwrap() {
				if child != nil {
					return true
				}
			}
		case interface{ Unwrap() error }:
			if u.Unwrap() != nil {
				return true
			}
		}
		unmapped = true
		return false
	})
	return unmapped || !complete
}

// ModelServerStatusCode returns the error code for a model server response
// status, or "" when the status is not an error. A status that is not a number
// is a server error.
func ModelServerStatusCode(status string) string {
	code, err := strconv.Atoi(status)
	switch {
	case err != nil || code >= http.StatusInternalServerError:
		return ModelServerError
	case code >= http.StatusBadRequest:
		return ModelServerClientError
	default:
		return ""
	}
}

// httpCodes maps a canonical code to the HTTP status it is answered with. The
// envelope derives its error type from the status (reqcommon.ErrorEnvelope).
var httpCodes = map[string]int{
	Unknown:                http.StatusInternalServerError,
	ModelServerError:       http.StatusBadGateway,
	ModelServerClientError: http.StatusBadRequest,
	BadRequest:             http.StatusBadRequest,
	Unauthorized:           http.StatusUnauthorized,
	Forbidden:              http.StatusForbidden,
	NotFound:               http.StatusNotFound,
	PreconditionFailed:     http.StatusPreconditionFailed,
	PayloadTooLarge:        http.StatusRequestEntityTooLarge,
	RequestTimeout:         http.StatusRequestTimeout,
	ResourceExhausted:      http.StatusTooManyRequests,
	Internal:               http.StatusInternalServerError,
	ServiceUnavailable:     http.StatusServiceUnavailable,
}

// grpcCodes maps a canonical code to the gRPC status of the answer to a gRPC
// request. Without it Envoy derives the status from the HTTP status, which gives
// INTERNAL for 400, UNIMPLEMENTED for 404, UNAVAILABLE for 429, and UNKNOWN for
// 408, 412, 413 and 500. The coordinator reads a conditional-decode cache miss from
// FAILED_PRECONDITION and maps these codes back to HTTP in grpcStatusToHTTPStatus.
var grpcCodes = map[string]codes.Code{
	Unknown:                codes.Internal,
	ModelServerError:       codes.Unavailable,
	ModelServerClientError: codes.InvalidArgument,
	BadRequest:             codes.InvalidArgument,
	Unauthorized:           codes.Unauthenticated,
	Forbidden:              codes.PermissionDenied,
	NotFound:               codes.NotFound,
	PreconditionFailed:     codes.FailedPrecondition,
	PayloadTooLarge:        codes.ResourceExhausted,
	RequestTimeout:         codes.DeadlineExceeded,
	ResourceExhausted:      codes.ResourceExhausted,
	Internal:               codes.Internal,
	ServiceUnavailable:     codes.Unavailable,
}

// errorBody serializes the error in the envelope of the API the request was sent to.
// Messages quote request fragments, so HTML characters are written verbatim.
func errorBody(apiType reqcommon.APIType, e Error, httpCode int) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(reqcommon.ErrorEnvelope(apiType, httpCode, e.Msg)); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Response is the answer to a request that failed, independent of the
// transport that delivers it.
type Response struct {
	// StatusCode is the HTTP status.
	StatusCode int
	// GRPCCode is the status of the answer to a gRPC request. It is codes.OK
	// when the canonical code has no gRPC mapping, and the transport then
	// derives the status from StatusCode.
	GRPCCode codes.Code
	// Headers are a copy of the headers of the error. They do not include the
	// content type of Body, which is always reqcommon.ContentTypeJSON.
	Headers map[string]string
	// Body is the JSON error envelope of the request's API.
	Body []byte
}

// FormatError maps an error to its HTTP status, gRPC status, headers and a JSON
// body in the error envelope of apiType, with requestID appended to the
// message. The mapping is total: every declared code has an answer, and an
// error with no recognized code is answered as Internal with a generic
// message. Unknown and ModelServerError keep their status but not their
// message or headers: neither code states a client answer, so its text is
// internal detail. Every other recognized code keeps its message,
// including Internal, whose text the director builds for the client, so
// constructors of those codes must not put secrets in Msg. A transport
// must not turn a reachable error into a stream failure instead: under
// Envoy failure_mode_allow that signal is indistinguishable from an
// unreachable processor and bypasses admission and routing.
func FormatError(err error, apiType reqcommon.APIType, requestID string) (Response, error) {
	e, typed := AsError(err)
	httpCode, ok := httpCodes[e.Code]
	if !typed || !ok {
		e = Error{Code: Internal, Msg: "internal error"}
		httpCode = http.StatusInternalServerError
	}
	switch e.Code {
	case Unknown:
		e.Msg, e.Headers = "internal error", nil
	case ModelServerError:
		e.Msg, e.Headers = "model server error", nil
	}
	e.Msg = reqcommon.WithRequestID(e.Msg, requestID)
	body, encodeErr := errorBody(apiType, e, httpCode)
	if encodeErr != nil {
		return Response{}, fmt.Errorf("failed to encode error response: %w", encodeErr)
	}

	return Response{
		StatusCode: httpCode,
		GRPCCode:   grpcCodes[e.Code],
		Headers:    validHeaders(e.Headers),
		Body:       body,
	}, nil
}

// validHeaders copies headers, dropping any Envoy or net/http cannot
// serialize: an empty or non-token key, or a value holding a control
// character. A rejected ImmediateResponse is a stream error, which
// failure_mode_allow fails open, so a bad header must not ride the answer.
// Case variants of one key collapse to the first in sorted order, so the
// surviving value does not depend on map iteration order downstream.
func validHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return maps.Clone(headers)
	}
	out := make(map[string]string, len(headers))
	seen := make(map[string]struct{}, len(headers))
	for _, key := range slices.Sorted(maps.Keys(headers)) {
		value := headers[key]
		lower := strings.ToLower(key)
		if _, dup := seen[lower]; dup {
			continue
		}
		if validHeaderKey(key) && validHeaderValue(value) {
			seen[lower] = struct{}{}
			out[key] = value
		}
	}
	return out
}

func validHeaderKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '!' || c == '#' || c == '$' || c == '%' || c == '&' || c == '\'' ||
			c == '*' || c == '+' || c == '-' || c == '.' || c == '^' || c == '_' ||
			c == '`' || c == '|' || c == '~':
		default:
			return false
		}
	}
	return true
}

func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		if c := value[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

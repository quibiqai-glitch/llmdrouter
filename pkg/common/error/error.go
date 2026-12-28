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
	"errors"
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

// asError returns the first Error in err's chain, in value or pointer
// form, in chain order: a joined error is searched branch by branch, so
// errors.Join(&Error{...}, Error{...}) yields the pointer branch. A
// wrapper exposing the Error only through an As method is probed at its
// own position in the chain, so branch order holds for it too.
// Wrapping an Error therefore keeps its code, message, and headers; the
// wrapper's own text is not part of the client answer.
func asError(err error) (Error, bool) {
	if e, ok := firstError(err); ok {
		return e, true
	}
	// Unreachable while firstError probes As methods, but kept so a
	// future walk change cannot silently drop As-only wrappers.
	var e Error
	if errors.As(err, &e) {
		return e, true
	}
	var p *Error
	if errors.As(err, &p) && p != nil {
		return *p, true
	}
	return Error{}, false
}

// firstError walks err's unwrap tree in order and returns the first Error
// it reaches. A typed-nil *Error is skipped, not returned.
func firstError(err error) (Error, bool) {
	for err != nil {
		switch e := err.(type) {
		case Error:
			return e, true
		case *Error:
			if e != nil {
				return *e, true
			}
		}
		if as, ok := err.(interface{ As(any) bool }); ok {
			var e Error
			if as.As(&e) {
				return e, true
			}
			var p *Error
			if as.As(&p) && p != nil {
				return *p, true
			}
		}
		if multi, ok := err.(interface{ Unwrap() []error }); ok {
			for _, child := range multi.Unwrap() {
				if e, found := firstError(child); found {
					return e, true
				}
			}
			return Error{}, false
		}
		err = errors.Unwrap(err)
	}
	return Error{}, false
}

// CanonicalCode returns the error's ErrorCode.
func CanonicalCode(err error) string {
	if e, ok := asError(err); ok {
		return e.Code
	}
	return Unknown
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
	BadRequest:         http.StatusBadRequest,
	Unauthorized:       http.StatusUnauthorized,
	Forbidden:          http.StatusForbidden,
	NotFound:           http.StatusNotFound,
	PreconditionFailed: http.StatusPreconditionFailed,
	PayloadTooLarge:    http.StatusRequestEntityTooLarge,
	RequestTimeout:     http.StatusRequestTimeout,
	ResourceExhausted:  http.StatusTooManyRequests,
	Internal:           http.StatusInternalServerError,
	ServiceUnavailable: http.StatusServiceUnavailable,

	ModelServerError:       http.StatusBadGateway,
	ModelServerClientError: http.StatusBadRequest,
}

// grpcCodes maps a canonical code to the gRPC status of the answer to a gRPC
// request. Without it Envoy derives the status from the HTTP status, which gives
// INTERNAL for 400, UNIMPLEMENTED for 404, UNAVAILABLE for 429, and UNKNOWN for
// 408, 412, 413 and 500. The coordinator reads a conditional-decode cache miss from
// FAILED_PRECONDITION and maps these codes back to HTTP in grpcStatusToHTTPStatus.
var grpcCodes = map[string]codes.Code{
	BadRequest:         codes.InvalidArgument,
	Unauthorized:       codes.Unauthenticated,
	Forbidden:          codes.PermissionDenied,
	NotFound:           codes.NotFound,
	PreconditionFailed: codes.FailedPrecondition,
	PayloadTooLarge:    codes.ResourceExhausted,
	RequestTimeout:     codes.DeadlineExceeded,
	ResourceExhausted:  codes.ResourceExhausted,
	Internal:           codes.Internal,
	ServiceUnavailable: codes.Unavailable,

	ModelServerError:       codes.Unavailable,
	ModelServerClientError: codes.InvalidArgument,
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

// ErrNoHTTPStatus reports that an error carries no canonical code with an HTTP
// status, so it has no response to the client.
var ErrNoHTTPStatus = errors.New("error has no HTTP status")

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
// message. It returns ErrNoHTTPStatus if the error code is not recognized.
// ModelServerError and ModelServerClientError keep their status but not their
// message or headers: neither states a client answer of ours, so its text is
// upstream detail. Every other code keeps its message, so its constructors
// must not put secrets in Msg.
func FormatError(err error, apiType reqcommon.APIType, requestID string) (Response, error) {
	httpCode, ok := httpCodes[CanonicalCode(err)]
	if !ok {
		return Response{}, ErrNoHTTPStatus
	}

	e, _ := asError(err)
	switch e.Code {
	case ModelServerError:
		e.Msg, e.Headers = "model server error", nil
	case ModelServerClientError:
		e.Msg, e.Headers = "model server client error", nil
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

// Bounds on error headers, keeping the reply too small for Envoy to reject
// for size and fail open under failure_mode_allow. The largest producer
// emits four headers (dropped reason, retry-after, QoS class, and QoS
// concurrency remaining), so the count bound admits that set with room for
// correlation headers while still capping a flood. Oversized headers are
// dropped whole, never truncated.
const (
	maxErrorHeaders          = 16
	// Above this many input headers only the contract headers are kept:
	// sorting a flood to pick 16 would cost more than the reply it bounds.
	maxErrorHeaderScan       = 1024
	maxErrorHeaderBytes      = 8192
	maxErrorHeaderKeyBytes   = 128
	maxErrorHeaderValueBytes = 2048
)

// validHeaders copies headers within the bounds above, dropping any Envoy or
// net/http cannot serialize (empty or non-token key, control character in the
// value). Contract headers go first (exact spelling before case variants),
// then sorted order, so a flood cannot push retry-after past the caps;
// over-cap headers are skipped and smaller later ones may fit. Case variants
// collapse to the first valid one. A flood over maxErrorHeaderScan keeps
// only the contract headers, found by one map scan with no sort.
func validHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return maps.Clone(headers)
	}
	if len(headers) > maxErrorHeaderScan {
		contract := make(map[string]string, 2)
		for key, value := range headers {
			// Validate during selection: an invalid preferred variant
			// must not discard a valid one, because the keep loop
			// below would drop the invalid candidate and the valid
			// variant would already be gone.
			if headerPriority(key) < 2 && validHeader(key, value) {
				lower := strings.ToLower(key)
				if prev, ok := contract[lower]; !ok || key < prev {
					contract[lower] = key
				}
			}
		}
		// Exact spelling wins over any case variant, when it is valid.
		for _, name := range []string{RetryAfterHeaderKey, RequestDroppedReasonHeaderKey} {
			if value, ok := headers[name]; ok && validHeader(name, value) {
				contract[name] = name
			}
		}
		kept := make(map[string]string, len(contract))
		for _, key := range contract {
			kept[key] = headers[key]
		}
		headers = kept
	}
	keys := slices.Sorted(maps.Keys(headers))
	slices.SortStableFunc(keys, func(a, b string) int {
		return headerPriority(a) - headerPriority(b)
	})
	out := make(map[string]string, min(len(headers), maxErrorHeaders))
	seen := make(map[string]struct{}, min(len(headers), maxErrorHeaders))
	total := 0
	for _, key := range keys {
		if len(out) == maxErrorHeaders {
			break
		}
		value := headers[key]
		if len(key) > maxErrorHeaderKeyBytes ||
			len(value) > maxErrorHeaderValueBytes ||
			total+len(key)+len(value) > maxErrorHeaderBytes {
			continue
		}
		lower := strings.ToLower(key)
		if _, dup := seen[lower]; dup {
			continue
		}
		if validHeaderKey(key) && validHeaderValue(value) {
			seen[lower] = struct{}{}
			out[key] = value
			total += len(key) + len(value)
		}
	}
	return out
}

func headerPriority(key string) int {
	switch key {
	case RetryAfterHeaderKey, RequestDroppedReasonHeaderKey:
		return 0
	}
	// Length first: a flood of oversized keys must not pay a case fold
	// per key, and EqualFold allocates nothing for the keys that pass.
	if len(key) != len(RetryAfterHeaderKey) &&
		len(key) != len(RequestDroppedReasonHeaderKey) {
		return 2
	}
	if strings.EqualFold(key, RetryAfterHeaderKey) ||
		strings.EqualFold(key, RequestDroppedReasonHeaderKey) {
		return 1
	}
	return 2
}

// validHeader reports whether a header is within the per-header bounds
// and serializable. The total-bytes bound is the keep loop's concern.
func validHeader(key, value string) bool {
	return len(key) <= maxErrorHeaderKeyBytes &&
		len(value) <= maxErrorHeaderValueBytes &&
		validHeaderKey(key) && validHeaderValue(value)
}

func validHeaderKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)):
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

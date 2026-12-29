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

package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2" //nolint:revive
	. "github.com/onsi/gomega"    //nolint:revive
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/sidecar/constants"
)

func postBody(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, reqcommon.PathChatCompletions, bytes.NewReader([]byte(body)))
}

var _ = Describe("bodyAsJSON", func() {
	It("returns the raw bytes and the parsed object", func() {
		raw, parsed, err := bodyAsJSON(postBody(`{"model":"m","max_tokens":5}`))

		Expect(err).ToNot(HaveOccurred())
		Expect(string(raw)).To(Equal(`{"model":"m","max_tokens":5}`))
		Expect(parsed).To(HaveKeyWithValue("model", json.RawMessage(`"m"`)))
		Expect(parsed).To(HaveKeyWithValue("max_tokens", BeNumerically("==", 5)))
	})

	It("accepts an empty JSON object", func() {
		_, parsed, err := bodyAsJSON(postBody(`{}`))

		Expect(err).ToNot(HaveOccurred())
		Expect(parsed).ToNot(BeNil())
		Expect(parsed).To(BeEmpty())
	})

	// A parsed body is copied and written into by every connector. A nil map
	// accepts no writes, so the parser must never hand one back.
	DescribeTable("rejects a body that is not a JSON object",
		func(body string) {
			_, parsed, err := bodyAsJSON(postBody(body))

			Expect(err).To(MatchError(errInvalidJSON))
			Expect(parsed).To(BeNil())
		},
		Entry("null", `null`),
		Entry("array", `[]`),
		Entry("string", `"text"`),
		Entry("number", `7`),
		Entry("boolean", `true`),
		Entry("empty body", ``),
		Entry("malformed", `{"model":`),
	)

	It("wraps a read failure without marking it invalid JSON", func() {
		r := httptest.NewRequest(http.MethodPost, reqcommon.PathChatCompletions, errReader{})

		_, parsed, err := bodyAsJSON(r)

		Expect(err).To(MatchError(ContainSubstring("failed to read request body")))
		Expect(err).ToNot(MatchError(errInvalidJSON))
		Expect(parsed).To(BeNil())
	})

	It("returns a map that callers can clone and write into", func() {
		_, parsed, err := bodyAsJSON(postBody(`{"model":"m"}`))
		Expect(err).ToNot(HaveOccurred())

		clone := maps.Clone(parsed)
		Expect(func() { clone[reqcommon.FieldKVTransferParams] = map[string]any{} }).ToNot(Panic())
		Expect(parsed).ToNot(HaveKey(reqcommon.FieldKVTransferParams))
	})
})

var _ = Describe("readJSONBody", func() {
	var proxy *Server

	BeforeEach(func() {
		proxy = NewProxy(Config{Port: "0", KVConnector: constants.KVConnectorNIXLV2})
	})

	It("reports success and returns the parsed body", func() {
		w := httptest.NewRecorder()

		raw, parsed, ok := proxy.readJSONBody(postBody(`{"model":"m"}`), w)

		Expect(ok).To(BeTrue())
		Expect(string(raw)).To(Equal(`{"model":"m"}`))
		Expect(parsed).To(HaveKeyWithValue("model", json.RawMessage(`"m"`)))
		Expect(w.Code).To(Equal(http.StatusOK))
	})

	DescribeTable("rejects a non-boolean stream with an OpenAI-shaped 400",
		func(stream string) {
			w := httptest.NewRecorder()

			raw, parsed, ok := proxy.readJSONBody(postBody(`{"model":"m","stream":`+stream+`}`), w)

			Expect(ok).To(BeFalse())
			Expect(raw).To(BeNil())
			Expect(parsed).To(BeNil())
			Expect(w.Code).To(Equal(http.StatusBadRequest))
			Expect(expectErrorEnvelope(w.Body.Bytes())).To(Equal("stream must be a boolean"))
		},
		Entry("string true", `"true"`),
		Entry("string false", `"false"`),
		Entry("number", `1`),
		Entry("object", `{}`),
		Entry("array", `[]`),
	)

	It("accepts a null stream without changing the body", func() {
		w := httptest.NewRecorder()
		body := `{"model":"m","stream":null}`

		raw, parsed, ok := proxy.readJSONBody(postBody(body), w)

		Expect(ok).To(BeTrue())
		Expect(string(raw)).To(Equal(body))
		Expect(parsed).To(HaveKeyWithValue(reqcommon.FieldStream, BeNil()))
		Expect(w.Code).To(Equal(http.StatusOK))
	})

	DescribeTable("preserves a boolean stream",
		func(body string, stream bool) {
			w := httptest.NewRecorder()

			raw, parsed, ok := proxy.readJSONBody(postBody(body), w)

			Expect(ok).To(BeTrue())
			Expect(string(raw)).To(Equal(body))
			Expect(parsed).To(HaveKeyWithValue(reqcommon.FieldStream, stream))
			Expect(w.Code).To(Equal(http.StatusOK))
		},
		Entry("true", `{"model":"m","stream":true}`, true),
		Entry("false", `{"model":"m","stream":false}`, false),
	)

	It("answers a null body with an OpenAI-shaped 400", func() {
		w := httptest.NewRecorder()

		_, parsed, ok := proxy.readJSONBody(postBody(`null`), w)

		Expect(ok).To(BeFalse())
		Expect(parsed).To(BeNil())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(expectErrorEnvelope(w.Body.Bytes())).To(ContainSubstring("is not a JSON object"))
	})

	It("answers a read failure with an OpenAI-shaped 400", func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, reqcommon.PathChatCompletions, errReader{})

		_, _, ok := proxy.readJSONBody(r, w)

		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(expectErrorEnvelope(w.Body.Bytes())).To(And(
			ContainSubstring("failed to read request body"),
			ContainSubstring("read failed"),
		))
	})

	It("answers a refusal on the Messages path with the Anthropic envelope", func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, reqcommon.PathMessages, bytes.NewReader([]byte(`{bad`)))

		_, _, ok := proxy.readJSONBody(r, w)

		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		var got reqcommon.AnthropicErrorResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &got)).To(Succeed())
		Expect(got.Type).To(Equal("error"))
		Expect(got.Error.Type).To(Equal("invalid_request_error"))
		Expect(got.Error.Message).To(ContainSubstring("invalid JSON"))
	})

	// Clients parse the 400 with the error envelope of the API they called. Both
	// refusal paths must therefore answer with that envelope, not with a bare Go
	// string.
	DescribeTable("answers every refusal with a parseable OpenAI error envelope",
		func(newRequest func() *http.Request) {
			w := httptest.NewRecorder()

			_, _, ok := proxy.readJSONBody(newRequest(), w)
			Expect(ok).To(BeFalse())

			expectErrorEnvelope(w.Body.Bytes())
		},
		Entry("null body", func() *http.Request { return postBody(`null`) }),
		Entry("malformed body", func() *http.Request { return postBody(`{"model":`) }),
		Entry("read failure", func() *http.Request {
			return httptest.NewRequest(http.MethodPost, reqcommon.PathChatCompletions, errReader{})
		}),
	)

	// A client that hangs up before reading the refusal leaves nowhere to send
	// it, so the error goes to the log instead of the wire.
	It("logs the refusal when the response cannot be written", func() {
		logged := captureLogs(proxy, 0)

		_, _, ok := proxy.readJSONBody(withContextLogger(proxy, postBody(`null`)), errWriter{})

		Expect(ok).To(BeFalse())
		Expect(*logged).To(ContainElement(ContainSubstring("failed to send error response to client")))
	})

	// The 400 reaches only the client, so the reason is also logged for operators.
	DescribeTable("logs the refusal reason at debug level",
		func(newRequest func() *http.Request, reason string) {
			logged := captureLogs(proxy, logging.DEBUG)

			_, _, ok := proxy.readJSONBody(withContextLogger(proxy, newRequest()), httptest.NewRecorder())

			Expect(ok).To(BeFalse())
			Expect(*logged).To(ContainElement(And(ContainSubstring("invalid request body"), ContainSubstring(reason))))
		},
		Entry("null body", func() *http.Request { return postBody(`null`) }, "is not a JSON object"),
		Entry("read failure", func() *http.Request {
			return httptest.NewRequest(http.MethodPost, reqcommon.PathChatCompletions, errReader{})
		}, "read failed"),
		Entry("non-boolean stream", func() *http.Request {
			return postBody(`{"stream":"true"}`)
		}, "stream must be a boolean"),
	)

	It("does not log the refusal reason below debug level", func() {
		logged := captureLogs(proxy, logging.VERBOSE)

		_, _, ok := proxy.readJSONBody(withContextLogger(proxy, postBody(`null`)), httptest.NewRecorder())

		Expect(ok).To(BeFalse())
		Expect(*logged).ToNot(ContainElement(ContainSubstring("invalid request body")))
	})

	// The stateful-fields check is gated on the request path, not on which
	// fields happen to be present, so this proves the gate itself: the same
	// body is refused on the Responses path and forwarded elsewhere.
	statefulBody := `{"model":"m","previous_response_id":"resp-123","conversation":"conv-123","store":true,"background":true}`

	It("rejects unsupported Responses fields on the Responses path", func() {
		w := httptest.NewRecorder()

		_, _, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(statefulBody))), w)

		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring(reqcommon.FieldPreviousResponseID))
	})

	It("leaves those fields untouched on the chat-completions path", func() {
		w := httptest.NewRecorder()

		_, parsed, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathChatCompletions, bytes.NewReader([]byte(statefulBody))), w)

		Expect(ok).To(BeTrue())
		Expect(parsed).To(HaveKey(reqcommon.FieldPreviousResponseID))
		Expect(parsed).To(HaveKey(reqcommon.FieldConversation))
		Expect(parsed).To(HaveKey(reqcommon.FieldBackground))
	})

	// input stays raw in parsed, so the file_id walk decodes the array itself.
	It("rejects a file_id nested in an input content part", func() {
		w := httptest.NewRecorder()
		body := `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","file_id":"file-123"}]}]}`

		_, _, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(body))), w)

		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring(reqcommon.FieldFileID))
	})

	// background is the only stateful field here on purpose: the helper returns
	// on the first field it finds, so a body that also carries
	// previous_response_id would pass this gate on a presence check alone and
	// never exercise the bool decode.
	It("rejects background when it is the only stateful field", func() {
		w := httptest.NewRecorder()
		body := `{"model":"m","input":"hi","background":true}`

		_, _, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(body))), w)

		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring(reqcommon.FieldBackground))
	})

	It("forwards background false, which is the default", func() {
		w := httptest.NewRecorder()
		body := `{"model":"m","input":"hi","background":false}`

		_, parsed, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(body))), w)

		Expect(ok).To(BeTrue())
		Expect(parsed).To(HaveKey(reqcommon.FieldBackground))
	})

	// decodeRequestBody leaves input raw, so the file_id walk decodes the array
	// itself. A number outside float64 range must not stop that walk: the model
	// server parses the same body, so the file_id beside it has to be found.
	It("finds a file_id beside an out-of-range number", func() {
		w := httptest.NewRecorder()
		body := `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","file_id":"file-123"}]},1e999]}`

		_, _, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(body))), w)

		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring(reqcommon.FieldFileID))
	})

	It("forwards an input carrying an out-of-range number and no file_id", func() {
		w := httptest.NewRecorder()
		body := `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}],"pinned":1e999}]}`

		_, parsed, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(body))), w)

		Expect(ok).To(BeTrue(), "body=%s", w.Body.String())
		Expect(parsed).To(HaveKey(reqcommon.FieldInput))
	})

	It("forwards an input array with no file_id", func() {
		w := httptest.NewRecorder()
		body := `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`

		_, parsed, ok := proxy.readJSONBody(httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(body))), w)

		Expect(ok).To(BeTrue())
		Expect(parsed).To(HaveKey(reqcommon.FieldInput))
	})

	// Unlike a malformed body, this refusal is the router overriding a request
	// the model server would have served, so an operator has to see it without
	// raising verbosity first.
	It("logs the Responses refusal at default verbosity", func() {
		logged := captureLogs(proxy, 0)

		_, _, ok := proxy.readJSONBody(
			withContextLogger(proxy, httptest.NewRequest(http.MethodPost, reqcommon.PathResponses, bytes.NewReader([]byte(statefulBody)))), httptest.NewRecorder())

		Expect(ok).To(BeFalse())
		Expect(*logged).To(ContainElement(And(
			ContainSubstring("rejecting unsupported responses field"),
			ContainSubstring(reqcommon.FieldPreviousResponseID),
		)))
	})
})

var _ = Describe("createDecoderProxyHandler", func() {
	DescribeTable("answers a refused decoder connection with a 502 in the request's error envelope",
		func(path, want string) {
			decoder := httptest.NewServer(http.NotFoundHandler())
			decoderURL, err := url.Parse(decoder.URL)
			Expect(err).ToNot(HaveOccurred())
			decoder.Close()

			proxy := NewProxy(Config{Port: "0", DecoderURL: decoderURL, KVConnector: constants.KVConnectorNIXLV2})
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{"model":"m"}`)))

			proxy.createDecoderProxyHandler(decoderURL, false).ServeHTTP(w, r)

			resp := w.Result()
			Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
			Expect(resp.Header.Get("Content-Type")).To(Equal("application/json"))
			Expect(w.Body.String()).To(MatchJSON(want))
		},
		Entry("chat completions", reqcommon.PathChatCompletions,
			`{"error":{"message":"The decode node is not ready. Please check that the vLLM service is running and the port configuration is correct.","type":"server_error","code":502}}`),
		Entry("messages", reqcommon.PathMessages,
			`{"type":"error","error":{"type":"api_error","message":"The decode node is not ready. Please check that the vLLM service is running and the port configuration is correct."}}`),
	)

	// The catch-all route reaches the decoder without the inference handler,
	// so its requests carry no context logger.
	It("logs a decoder failure through the proxy logger when the request has no context logger", func() {
		decoder := httptest.NewServer(http.NotFoundHandler())
		decoderURL, err := url.Parse(decoder.URL)
		Expect(err).ToNot(HaveOccurred())
		decoder.Close()

		proxy := NewProxy(Config{Port: "0", DecoderURL: decoderURL})
		logged := captureLogs(proxy, 0)

		proxy.createDecoderProxyHandler(decoderURL, false).ServeHTTP(httptest.NewRecorder(),
			httptest.NewRequest(http.MethodGet, "/v1/models", nil))

		Expect(*logged).To(ContainElement(ContainSubstring("failed to connect to vLLM decoder")))
	})

	It("logs a decoder failure through the request's context logger", func() {
		decoder := httptest.NewServer(http.NotFoundHandler())
		decoderURL, err := url.Parse(decoder.URL)
		Expect(err).ToNot(HaveOccurred())
		decoder.Close()

		proxy := NewProxy(Config{Port: "0", DecoderURL: decoderURL})
		proxyLogged := captureLogs(proxy, 0)
		var requestLogged []string
		requestLogger := funcr.New(func(prefix, args string) {
			requestLogged = append(requestLogged, prefix+" "+args)
		}, funcr.Options{})
		r := postBody(`{"model":"m"}`)

		proxy.createDecoderProxyHandler(decoderURL, false).ServeHTTP(httptest.NewRecorder(),
			r.WithContext(log.IntoContext(r.Context(), requestLogger)))

		Expect(requestLogged).To(ContainElement(ContainSubstring("failed to connect to vLLM decoder")))
		Expect(*proxyLogged).To(BeEmpty())
	})

	It("names the SGLang decoder when the sglang connector is configured", func() {
		decoder := httptest.NewServer(http.NotFoundHandler())
		decoderURL, err := url.Parse(decoder.URL)
		Expect(err).ToNot(HaveOccurred())
		decoder.Close()

		proxy := NewProxy(Config{Port: "0", DecoderURL: decoderURL, KVConnector: constants.KVConnectorSGLang})
		logged := captureLogs(proxy, 0)
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, reqcommon.PathChatCompletions, bytes.NewReader([]byte(`{"model":"m"}`)))

		proxy.createDecoderProxyHandler(decoderURL, false).ServeHTTP(w, r)

		resp := w.Result()
		Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
		Expect(w.Body.String()).To(ContainSubstring("the SGLang service is running"))
		Expect(w.Body.String()).ToNot(ContainSubstring("vLLM"))
		Expect(*logged).To(ContainElement(ContainSubstring("failed to connect to SGLang decoder")))
	})
})

// httputil.ReverseProxy's default error handler answers a transport failure
// with an empty 502, which every P/D connector would relay to the client as is.
var _ = Describe("createProxyHandler", func() {
	DescribeTable("answers an unreachable target with a 502 in the request's error envelope",
		func(handler func(*Server, string) (http.Handler, error), path string, check func(body []byte)) {
			target := httptest.NewServer(http.NotFoundHandler())
			hostPort := target.Listener.Addr().String()
			target.Close()

			proxy := NewProxy(Config{Port: "0", KVConnector: constants.KVConnectorNIXLV2})
			h, err := handler(proxy, hostPort)
			Expect(err).ToNot(HaveOccurred())
			w := &bufferedResponseWriter{}
			r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{"model":"m"}`)))
			r.Header.Set(reqcommon.RequestIDHeaderKey, "req-1")

			h.ServeHTTP(w, r)

			Expect(w.statusCode).To(Equal(http.StatusBadGateway))
			Expect(w.Header().Get("Content-Type")).To(Equal("application/json"))
			check(w.bodyBytes())
		},
		Entry("prefiller on chat completions", (*Server).prefillerProxyHandler, reqcommon.PathChatCompletions, func(body []byte) {
			var got reqcommon.OpenAIErrorResponse
			Expect(json.Unmarshal(body, &got)).To(Succeed())
			Expect(got.Error.Type).To(Equal("server_error"))
			Expect(got.Error.Code).To(Equal(http.StatusBadGateway))
			Expect(got.Error.Message).To(Equal("internal error (request_id: req-1)"))
		}),
		Entry("prefiller on messages", (*Server).prefillerProxyHandler, reqcommon.PathMessages, func(body []byte) {
			var got reqcommon.AnthropicErrorResponse
			Expect(json.Unmarshal(body, &got)).To(Succeed())
			Expect(got.Type).To(Equal("error"))
			Expect(got.Error.Type).To(Equal("api_error"))
			Expect(got.Error.Message).To(Equal("internal error (request_id: req-1)"))
		}),
		Entry("encoder", (*Server).encoderProxyHandler, reqcommon.PathChatCompletions, func(body []byte) {
			var got reqcommon.OpenAIErrorResponse
			Expect(json.Unmarshal(body, &got)).To(Succeed())
			Expect(got.Error.Code).To(Equal(http.StatusBadGateway))
		}),
	)

	It("logs a target failure through the request's context logger", func() {
		target := httptest.NewServer(http.NotFoundHandler())
		hostPort := target.Listener.Addr().String()
		target.Close()

		proxy := NewProxy(Config{Port: "0", KVConnector: constants.KVConnectorNIXLV2})
		proxyLogged := captureLogs(proxy, 0)
		var requestLogged []string
		requestLogger := funcr.New(func(prefix, args string) {
			requestLogged = append(requestLogged, prefix+" "+args)
		}, funcr.Options{})
		h, err := proxy.prefillerProxyHandler(hostPort)
		Expect(err).ToNot(HaveOccurred())
		r := postBody(`{"model":"m"}`)

		h.ServeHTTP(&bufferedResponseWriter{}, r.WithContext(log.IntoContext(r.Context(), requestLogger)))

		Expect(requestLogged).To(ContainElement(ContainSubstring("http: proxy error")))
		Expect(*proxyLogged).To(BeEmpty())
	})
})

// captureLogs points the proxy logger at the returned slice, keeping entries up
// to the given verbosity.
func captureLogs(proxy *Server, verbosity int) *[]string {
	logged := &[]string{}
	proxy.logger = funcr.New(func(prefix, args string) {
		*logged = append(*logged, prefix+" "+args)
	}, funcr.Options{Verbosity: verbosity})
	return logged
}

// withContextLogger seeds the proxy's process-scoped logger into the request
// context, standing in for disaggregatedPrefillHandler's seeding so captured
// lines cover code that reads the logger from the context.
func withContextLogger(proxy *Server, r *http.Request) *http.Request {
	return r.WithContext(log.IntoContext(r.Context(), proxy.logger))
}

// expectErrorEnvelope asserts the OpenAI error envelope of a 400 and returns its
// message, so a caller can additionally check the refusal reason.
func expectErrorEnvelope(body []byte) string {
	GinkgoHelper()

	var got reqcommon.OpenAIErrorResponse
	Expect(json.Unmarshal(body, &got)).To(Succeed())
	Expect(got.Error.Type).To(Equal("invalid_request_error"))
	Expect(got.Error.Code).To(Equal(http.StatusBadRequest))
	Expect(got.Error.Message).ToNot(BeEmpty())

	return got.Error.Message
}

// errWriter accepts a status code and then fails the body write, standing in
// for a client that hangs up before it reads the response.
type errWriter struct{}

func (errWriter) Header() http.Header       { return http.Header{} }
func (errWriter) WriteHeader(int)           {}
func (errWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

var _ http.ResponseWriter = errWriter{}

// errReader fails every read, standing in for a client that drops the
// connection mid-body.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

var _ io.Reader = errReader{}

var _ = Describe("decodeRequestBody", func() {
	It("decodes inspected fields and keeps the rest as raw bytes", func() {
		tools := `[{"type":"function","function":{"parameters":{"properties":{"b":{},"a":{}}}}}]`
		parsed, err := decodeRequestBody([]byte(`{"stream":true,"max_tokens":5,"tools":` + tools + `}`))
		Expect(err).ToNot(HaveOccurred())

		Expect(parsed[reqcommon.FieldStream]).To(BeTrue())
		Expect(parsed[reqcommon.FieldMaxTokens]).To(BeNumerically("==", 5))
		Expect(parsed["tools"]).To(Equal(json.RawMessage(tools)))

		out, err := json.Marshal(parsed)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(out)).To(ContainSubstring(`"tools":` + tools))
	})

	It("rejects non-object bodies", func() {
		_, err := decodeRequestBody([]byte(`[1,2]`))
		Expect(err).To(HaveOccurred())

		_, err = decodeRequestBody([]byte(`null`))
		Expect(err).To(HaveOccurred())
	})

	It("keeps messages raw and decodes them on use", func() {
		messages := `[{"role":"user","content":"Hi"}]`
		parsed, err := decodeRequestBody([]byte(`{"messages":` + messages + `}`))
		Expect(err).ToNot(HaveOccurred())
		Expect(parsed[reqcommon.FieldMessages]).To(Equal(json.RawMessage(messages)))

		decoded, err := requestMessages(parsed)
		Expect(err).ToNot(HaveOccurred())
		Expect(decoded).To(HaveLen(1))
	})

	It("treats a null messages field as absent", func() {
		parsed, err := decodeRequestBody([]byte(`{"messages":null}`))
		Expect(err).ToNot(HaveOccurred())

		decoded, err := requestMessages(parsed)
		Expect(err).ToNot(HaveOccurred())
		Expect(decoded).To(BeNil())
	})

	It("reports a messages field that is not an array", func() {
		_, err := requestMessages(map[string]any{reqcommon.FieldMessages: json.RawMessage(`{}`)})
		Expect(err).To(HaveOccurred())

		_, err = requestMessages(map[string]any{reqcommon.FieldMessages: 5})
		Expect(err).To(HaveOccurred())
	})
})

func TestRedirectEncodedInferencePathUsesServedPaths(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := redirectEncodedInferencePath(next,
		[]string{reqcommon.PathChatCompletions},
		[]string{reqcommon.PathSGLangGenerate})

	tests := []struct {
		name     string
		target   string
		wantCode int
	}{
		{name: "served http path redirects", target: "/v1/%63hat/completions", wantCode: http.StatusTemporaryRedirect},
		{name: "served grpc path redirects", target: "/%67enerate", wantCode: http.StatusTemporaryRedirect},
		{name: "unserved audio path passes through", target: "/v1/audio/%73peech", wantCode: http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tt.target, nil)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != tt.wantCode {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantCode)
			}
		})
	}
}

// A false Content-Length must not size the buffer: math.MaxInt64 overflows it.
func TestReadBodyIgnoresOversizedContentLength(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"model":"m"}`))
	r.ContentLength = math.MaxInt64

	raw, err := readBody(r)

	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"model":"m"}` {
		t.Errorf("readBody = %q", raw)
	}
}

// GetBody lets the HTTP/2 transport replay the body after a GOAWAY or a
// REFUSED_STREAM.
func TestCloneRequestWithBodyReplaysBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("inbound"))
	body := []byte(`{"model":"m"}`)

	cloned := cloneRequestWithBody(t.Context(), r, body)

	if cloned.GetBody == nil {
		t.Fatal("GetBody is nil")
	}
	for i := range 2 {
		rc, err := cloned.GetBody()
		if err != nil {
			t.Fatal(err)
		}
		replay, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(replay, body) {
			t.Errorf("replay %d = %q, want %q", i, replay, body)
		}
	}
}

// bodyAsJSON reads the whole inference request body on every
// prefill/decode connector path. The content string pads the body to
// the named size; a long prompt is the representative large case.
func BenchmarkBodyAsJSON(b *testing.B) {
	for _, size := range []int{1 << 10, 64 << 10, 1 << 20} {
		b.Run(sizeName(size), func(b *testing.B) {
			body := []byte(`{"model":"m","messages":[{"role":"user","content":"` +
				strings.Repeat("a", size) + `"}]}`)
			rc := &resetReadCloser{Reader: bytes.NewReader(body)}
			req := &http.Request{Body: rc, ContentLength: int64(len(body))}
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				rc.Reset(body)
				raw, _, err := bodyAsJSON(req)
				if err != nil || len(raw) != len(body) {
					b.Fatalf("bodyAsJSON = %d bytes, err %v", len(raw), err)
				}
			}
		})
	}
}

func sizeName(size int) string {
	switch size {
	case 1 << 10:
		return "1KiB"
	case 64 << 10:
		return "64KiB"
	default:
		return "1MiB"
	}
}

type resetReadCloser struct{ *bytes.Reader }

func (resetReadCloser) Close() error { return nil }

// A false or absent Content-Length must not size the body buffer:
// readBody bounds the presize, so bodyAsJSON still reads the body.
func TestBodyAsJSONIgnoresFalseContentLength(t *testing.T) {
	for _, contentLength := range []int64{math.MaxInt64, -1, 1} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"model":"m"}`))
		r.ContentLength = contentLength
		raw, parsed, err := bodyAsJSON(r)
		if err != nil {
			t.Fatalf("ContentLength %d: %v", contentLength, err)
		}
		model, _ := parsed["model"].(json.RawMessage)
		if string(raw) != `{"model":"m"}` || string(model) != `"m"` {
			t.Errorf("ContentLength %d: raw %q parsed %v", contentLength, raw, parsed)
		}
	}
}

// exactSizeJSON returns a valid JSON object of exactly n bytes.
func exactSizeJSON(n int) string {
	const prefix = `{"model":"m","content":"`
	const suffix = `"}`
	return prefix + strings.Repeat("a", n-len(prefix)-len(suffix)) + suffix
}

func presizeRequest(body io.Reader, contentLength int64) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", body)
	r.ContentLength = contentLength
	return r
}

// The 4MiB bound is on the presize reserve, never on the body: a body at
// or past the bound, or one that overruns its Content-Length, still reads
// in full. cap(raw) pins the reserve because the reserve is the mechanism
// and its security bound; the fallback side is pinned only by inequality.
func TestReadBodyPresizeBoundary(t *testing.T) {
	const maxPresize = 4 << 20
	small := `{"model":"m"}`
	tests := []struct {
		name          string
		contentLength int64
		body          string
		wantCap       int
		maxCap        int
	}{
		{name: "presize_at_bound_with_small_body", contentLength: maxPresize, body: small, wantCap: maxPresize + bytes.MinRead},
		{name: "no_presize_above_bound_with_small_body", contentLength: maxPresize + 1, body: small, maxCap: 1 << 20},
		{name: "exact_bound_body", contentLength: maxPresize, body: exactSizeJSON(maxPresize), wantCap: maxPresize + bytes.MinRead},
		{name: "above_bound_body_read_in_full", contentLength: maxPresize + 1, body: exactSizeJSON(maxPresize + 1)},
		{name: "underdeclared_at_bound", contentLength: maxPresize - 1, body: exactSizeJSON(maxPresize)},
		{name: "overrun_past_bound", contentLength: maxPresize, body: exactSizeJSON(maxPresize + 1)},
		{name: "short_body_at_bound", contentLength: maxPresize, body: exactSizeJSON(maxPresize - 1), wantCap: maxPresize + bytes.MinRead},
		{name: "zero_content_length_large_body", contentLength: 0, body: exactSizeJSON(1 << 20)},
		{name: "absent_content_length_large_body", contentLength: -1, body: exactSizeJSON(1 << 20)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, parsed, err := bodyAsJSON(presizeRequest(strings.NewReader(tt.body), tt.contentLength))
			if err != nil {
				t.Fatalf("bodyAsJSON: %v", err)
			}
			model, _ := parsed["model"].(json.RawMessage)
			if len(raw) != len(tt.body) || raw[len(raw)-1] != '}' || string(model) != `"m"` {
				t.Errorf("bodyAsJSON = %d bytes, model %v, want %d bytes", len(raw), parsed["model"], len(tt.body))
			}
			if tt.wantCap != 0 && cap(raw) != tt.wantCap {
				t.Errorf("cap(raw) = %d, want %d", cap(raw), tt.wantCap)
			}
			if tt.maxCap != 0 && cap(raw) >= tt.maxCap {
				t.Errorf("cap(raw) = %d, want < %d (no reserve above the bound)", cap(raw), tt.maxCap)
			}
		})
	}
}

type chunkedBodyReader struct {
	reader io.Reader
	chunk  int
}

func (r *chunkedBodyReader) Read(p []byte) (int, error) {
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	return r.reader.Read(p)
}

// Chunk boundaries around bytes.MinRead must not grow the presized buffer
// or lose bytes.
func TestReadBodyChunkedPresize(t *testing.T) {
	for _, size := range []int{1 << 20, 4 << 20} {
		for _, chunk := range []int{bytes.MinRead - 1, bytes.MinRead, bytes.MinRead + 1} {
			body := exactSizeJSON(size)
			raw, err := readBody(presizeRequest(
				&chunkedBodyReader{reader: strings.NewReader(body), chunk: chunk}, int64(size)))
			if err != nil {
				t.Fatalf("size %d chunk %d: %v", size, chunk, err)
			}
			if !bytes.Equal(raw, []byte(body)) {
				t.Errorf("size %d chunk %d: read %d bytes, want %d exact", size, chunk, len(raw), size)
			}
			if cap(raw) != size+bytes.MinRead {
				t.Errorf("size %d chunk %d: cap(raw) = %d, want %d", size, chunk, cap(raw), size+bytes.MinRead)
			}
		}
	}
}

var errScriptedRead = errors.New("scripted read failure")

// scriptedBodyReader yields data, then fails; with together it returns the
// data and the failure from the same Read call.
type scriptedBodyReader struct {
	data     string
	together bool
	done     bool
}

func (r *scriptedBodyReader) Read(p []byte) (int, error) {
	if r.done || r.data == "" {
		return 0, errScriptedRead
	}
	r.done = true
	n := copy(p, r.data)
	if r.together {
		return n, errScriptedRead
	}
	return n, nil
}

// Both the presize and fallback paths surface a read failure the same
// way: unwrapped from readBody, wrapped by bodyAsJSON with the partial
// body discarded.
func TestBodyAsJSONReadErrors(t *testing.T) {
	const maxPresize = 4 << 20
	tests := []struct {
		name          string
		contentLength int64
		data          string
		together      bool
	}{
		{name: "presize_partial_then_error", contentLength: 100, data: "partial"},
		{name: "fallback_above_bound_partial_then_error", contentLength: maxPresize + 1, data: "partial"},
		{name: "fallback_absent_length_partial_then_error", contentLength: -1, data: "partial"},
		{name: "presize_error_at_byte_zero", contentLength: maxPresize},
		{name: "presize_data_with_error", contentLength: 100, data: "partial", together: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readBody(presizeRequest(
				&scriptedBodyReader{data: tt.data, together: tt.together}, tt.contentLength))
			if !errors.Is(err, errScriptedRead) {
				t.Errorf("readBody err = %v, want scripted read failure", err)
			}
			raw, parsed, err := bodyAsJSON(presizeRequest(
				&scriptedBodyReader{data: tt.data, together: tt.together}, tt.contentLength))
			if raw != nil || parsed != nil {
				t.Errorf("bodyAsJSON = %q, %v, want nil, nil", raw, parsed)
			}
			if !errors.Is(err, errScriptedRead) || errors.Is(err, errInvalidJSON) {
				t.Errorf("bodyAsJSON err = %v, want wrapped read failure", err)
			}
			if err == nil || !strings.Contains(err.Error(), "failed to read request body") {
				t.Errorf("bodyAsJSON err = %v, want read failure context", err)
			}
		})
	}
}

// Garbage at or past the bound is a decode failure, not a read failure,
// and an empty body is invalid JSON on both paths.
func TestBodyAsJSONInvalidAndEmptyAtBound(t *testing.T) {
	const maxPresize = 4 << 20
	for _, size := range []int{maxPresize, maxPresize + 1} {
		raw, parsed, err := bodyAsJSON(presizeRequest(
			strings.NewReader(strings.Repeat("x", size)), int64(size)))
		if raw != nil || parsed != nil || !errors.Is(err, errInvalidJSON) {
			t.Errorf("size %d: bodyAsJSON = %d bytes, %v, err %v, want invalid JSON", size, len(raw), parsed, err)
		}
		if err != nil && strings.Contains(err.Error(), "failed to read request body") {
			t.Errorf("size %d: err = %v, want decode failure only", size, err)
		}
	}
	for _, contentLength := range []int64{0, maxPresize} {
		raw, err := readBody(presizeRequest(strings.NewReader(""), contentLength))
		if err != nil || len(raw) != 0 {
			t.Errorf("ContentLength %d: readBody = %q, err %v, want empty", contentLength, raw, err)
		}
		if _, _, err := bodyAsJSON(presizeRequest(strings.NewReader(""), contentLength)); !errors.Is(err, errInvalidJSON) {
			t.Errorf("ContentLength %d: bodyAsJSON err = %v, want invalid JSON", contentLength, err)
		}
	}
}

type closeCountingBody struct {
	io.Reader
	closes *int
}

func (b closeCountingBody) Close() error {
	*b.closes++
	return nil
}

// bodyAsJSON closes the body exactly once on every outcome; readBody
// alone never closes it.
func TestBodyAsJSONClosesBodyOnce(t *testing.T) {
	tests := []struct {
		name string
		body io.Reader
	}{
		{name: "success", body: strings.NewReader(`{"model":"m"}`)},
		{name: "read_error", body: &scriptedBodyReader{data: "partial"}},
		{name: "invalid_JSON", body: strings.NewReader("x")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			closes := 0
			r := &http.Request{
				Body:          closeCountingBody{Reader: tt.body, closes: &closes},
				ContentLength: 100,
			}
			_, _, _ = bodyAsJSON(r)
			if closes != 1 {
				t.Errorf("closes = %d, want 1", closes)
			}
		})
	}
	closes := 0
	r := &http.Request{
		Body:          closeCountingBody{Reader: strings.NewReader(`{"model":"m"}`), closes: &closes},
		ContentLength: 13,
	}
	if _, err := readBody(r); err != nil {
		t.Fatal(err)
	}
	if closes != 0 {
		t.Errorf("readBody closes = %d, want 0", closes)
	}
}

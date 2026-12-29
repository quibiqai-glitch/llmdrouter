/*
Copyright 2025 The llm-d Authors.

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
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2" //nolint:revive
	. "github.com/onsi/gomega"    //nolint:revive
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/common/routing"
	"github.com/llm-d/llm-d-router/pkg/sidecar/constants"
	fwknet "github.com/llm-d/llm-d-router/test/framework/net"
	"github.com/llm-d/llm-d-router/test/sidecar/mock"
)

func newTestContext() context.Context {
	logger := zap.New(
		zap.WriteTo(GinkgoWriter),
		zap.UseDevMode(true),
	)
	log.SetLogger(logger)
	ctx := context.Background()
	log.IntoContext(ctx, logger) // not strictly needed since we called SetLogger to set default
	return ctx
}

var _ = Describe("Reverse Proxy", func() {
	When("x-prefiller-url is not present", func() {
		DescribeTable("should forward requests to decode server",

			func(path string, secureServing bool) {

				ctx := newTestContext()

				ackHandlerFn := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(200)
				})

				decodeBackend := httptest.NewServer(ackHandlerFn)
				defer decodeBackend.Close()

				targetURL, err := url.Parse(decodeBackend.URL)
				Expect(err).ToNot(HaveOccurred())

				cfg := Config{
					Port:          "0",
					DecoderURL:    targetURL,
					SecureServing: secureServing,
				}
				proxy := NewProxy(cfg)

				ctx, cancelFn := context.WithCancel(ctx)
				stoppedCh := make(chan struct{})

				go func() {
					defer GinkgoRecover()

					proxy.allowlistValidator = &AllowlistValidator{enabled: false}
					err := proxy.Start(ctx)
					Expect(err).ToNot(HaveOccurred())
					stoppedCh <- struct{}{}
				}()

				<-proxy.readyCh

				// The proxy generates its own self-signed certificate when
				// CertPath is unset, so the client has no CA to verify against.
				tr := &http.Transport{
					TLSClientConfig: &tls.Config{
						InsecureSkipVerify: true, //#nosec -- proxy's self-signed cert is not exposed to the test for trust
					},
				}
				client := &http.Client{
					Transport: tr,
					Timeout:   10 * time.Second,
				}

				proxyAddr := proxy.addr.String() + path
				if secureServing {
					proxyAddr = "https://" + proxyAddr
				} else {
					proxyAddr = "http://" + proxyAddr
				}
				resp, err := client.Get(proxyAddr)
				Expect(err).ToNot(HaveOccurred())

				_, err = io.ReadAll(resp.Body)
				Expect(err).ToNot(HaveOccurred())
				err = resp.Body.Close()
				Expect(err).ToNot(HaveOccurred())

				Expect(resp.StatusCode).To(BeNumerically("==", 200))

				cancelFn()
				<-stoppedCh
			},

			Entry("when the path is /v1/chat/completions and secure serving is false", "/v1/chat/completions", false),
			Entry("when the path is /v1/completions and secure serving is false", "/v1/completions", false),
			Entry("when the path is /v1/messages and secure serving is false", "/v1/messages", false),
			Entry("when the path is /v1/embeddings and secure serving is false", "/v1/embeddings", false),
			Entry("when the path is /score and secure serving is false", "/score", false),
			Entry("when the path is /healthz and secure serving is false", "/healthz", false),

			Entry("when the path is /v1/chat/completions and secure serving is true", "/v1/chat/completions", true),
			Entry("when the path is /v1/completions and secure serving is true", "/v1/completions", true),
			Entry("when the path is /v1/messages and secure serving is true", "/v1/messages", true),
			Entry("when the path is /v1/embeddings and secure serving is true", "/v1/embeddings", true),
			Entry("when the path is /score and secure serving is true", "/score", true),
			Entry("when the path is /healthz and secure serving is true", "/healthz", true),
		)
	})

	When("the context is cancelled while a request is in flight", func() {
		It("should return from Start only after the request completes", func() {
			ctx := newTestContext()

			decodeStarted := make(chan struct{})
			releaseDecode := make(chan struct{})
			decodeBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(decodeStarted)
				<-releaseDecode
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("decoded"))
			}))
			defer decodeBackend.Close()
			// Close waits for the decode handler, so a failed assertion must still release it.
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseDecode) }) }
			defer release()

			targetURL, err := url.Parse(decodeBackend.URL)
			Expect(err).ToNot(HaveOccurred())

			proxy := NewProxy(Config{Port: "0", DecoderURL: targetURL})
			proxy.allowlistValidator = &AllowlistValidator{enabled: false}

			ctx, cancelFn := context.WithCancel(ctx)
			defer cancelFn()
			startErr := make(chan error, 1)
			go func() { startErr <- proxy.Start(ctx) }()
			<-proxy.readyCh

			type result struct {
				status int
				body   string
				err    error
			}
			resultCh := make(chan result, 1)
			go func() {
				resp, err := http.Post("http://"+proxy.addr.String()+"/v1/completions", "application/json",
					strings.NewReader(`{"model":"m","prompt":"p"}`))
				if err != nil {
					resultCh <- result{err: err}
					return
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				resultCh <- result{status: resp.StatusCode, body: string(body), err: err}
			}()

			Eventually(decodeStarted).Should(BeClosed())
			cancelFn()
			Consistently(startErr, 300*time.Millisecond).ShouldNot(Receive())

			release()
			var res result
			Eventually(resultCh).Should(Receive(&res))
			Expect(res.err).ToNot(HaveOccurred())
			Expect(res.status).To(Equal(http.StatusOK))
			Expect(res.body).To(Equal("decoded"))
			Eventually(startErr).Should(Receive(BeNil()))
		})
	})

	When("x-prefiller-url is present", func() {
		var decodeBackend *httptest.Server
		var decodeHandler *mock.ChatCompletionHandler
		var prefillBackend *httptest.Server
		var prefillHandler *mock.ChatCompletionHandler
		var decodeURL *url.URL

		BeforeEach(func() {
			// Decoder
			decodeHandler = &mock.ChatCompletionHandler{
				Role: mock.RoleDecode,
			}
			decodeBackend = httptest.NewServer(decodeHandler)
			DeferCleanup(decodeBackend.Close)

			// Prefiller
			prefillHandler = &mock.ChatCompletionHandler{
				Role: mock.RolePrefill,
			}
			prefillBackend = httptest.NewServer(prefillHandler)
			DeferCleanup(prefillBackend.Close)

			// Proxy
			url, err := url.Parse(decodeBackend.URL)
			Expect(err).ToNot(HaveOccurred())
			decodeURL = url
		})

		When("using NIXL connector V2", func() {
			var proxy *Server

			BeforeEach(func() {
				cfg := Config{Port: "0", DecoderURL: decodeURL, KVConnector: constants.KVConnectorNIXLV2}
				proxy = NewProxy(cfg)

				decodeHandler.Connector = constants.KVConnectorNIXLV2
				prefillHandler.Connector = constants.KVConnectorNIXLV2
			})

			It("should successfully send request to 1. prefill 2. decode with the right fields (backward compatible behavior)", func() {
				ctx := newTestContext()
				ctx, cancelFn := context.WithCancel(ctx)
				stoppedCh := make(chan struct{})

				go func() {
					defer GinkgoRecover()

					proxy.allowlistValidator = &AllowlistValidator{enabled: false}
					err := proxy.Start(ctx)
					Expect(err).ToNot(HaveOccurred())
					stoppedCh <- struct{}{}
				}()

				<-proxy.readyCh
				proxyBaseAddr := "http://" + proxy.addr.String()

				By("sending a /v1/chat/completions request with prefill header")
				body := `{
        			"model": "Qwen/Qwen2-0.5B",
	        		"messages": [
    			      {"role": "user", "content": "Hello"}
        			],
        			"max_tokens": 50
				}`

				req, err := http.NewRequest(http.MethodPost, proxyBaseAddr+reqcommon.PathChatCompletions, bytes.NewReader([]byte(body)))
				Expect(err).ToNot(HaveOccurred())
				req.Header.Add(routing.PrefillEndpointHeader, prefillBackend.URL)

				_, err = http.DefaultClient.Do(req)
				Expect(err).ToNot(HaveOccurred())

				Expect(prefillHandler.RequestCount.Load()).To(BeNumerically("==", 1))

				Expect(prefillHandler.CompletionRequests).To(HaveLen(1))
				prq1 := prefillHandler.CompletionRequests[0]

				Expect(prq1).ToNot(HaveKey(reqcommon.FieldDoRemoteDecode))
				Expect(prq1).To(HaveKey(reqcommon.FieldKVTransferParams))

				prq1kv, ok := prq1[reqcommon.FieldKVTransferParams].(map[string]any)
				Expect(ok).To(BeTrue())
				Expect(prq1kv).To(HaveKeyWithValue(reqcommon.FieldDoRemoteDecode, true))

				Expect(prq1).To(HaveKeyWithValue("stream", false))
				Expect(prq1).ToNot(HaveKey("stream_options"))

				Expect(prefillHandler.CompletionResponses).To(HaveLen(1))
				prp1 := prefillHandler.CompletionResponses[0]
				Expect(prp1).To(HaveKey(reqcommon.FieldKVTransferParams))

				prp1kv, ok := prp1[reqcommon.FieldKVTransferParams].(map[string]any)
				Expect(ok).To(BeTrue())

				Expect(prp1kv).To(HaveKey(reqcommon.FieldRemoteBlockIDs))
				Expect(prp1kv).To(HaveKey(reqcommon.FieldRemoteEngineID))

				Expect(decodeHandler.RequestCount.Load()).To(BeNumerically("==", 1))
				Expect(decodeHandler.CompletionRequests).To(HaveLen(1))
				drq1 := decodeHandler.CompletionRequests[0]
				Expect(drq1).To(HaveKey(reqcommon.FieldKVTransferParams))

				drq1kv, ok := drq1[reqcommon.FieldKVTransferParams].(map[string]any)
				Expect(ok).To(BeTrue())

				Expect(drq1kv).To(HaveKey(reqcommon.FieldRemoteBlockIDs))
				Expect(drq1kv).To(HaveKey(reqcommon.FieldRemoteEngineID))

				cancelFn()
				<-stoppedCh
			})

			It("should successfully send request to 1. prefill 2. decode with the right fields", func() {
				ctx := newTestContext()
				ctx, cancelFn := context.WithCancel(ctx)
				stoppedCh := make(chan struct{})

				go func() {
					defer GinkgoRecover()

					proxy.allowlistValidator = &AllowlistValidator{enabled: false}
					err := proxy.Start(ctx)
					Expect(err).ToNot(HaveOccurred())
					stoppedCh <- struct{}{}
				}()

				<-proxy.readyCh
				proxyBaseAddr := "http://" + proxy.addr.String()

				By("sending a /v1/chat/completions request with prefill header")
				body := `{
        			"model": "Qwen/Qwen2-0.5B",
	        		"messages": [
    			      {"role": "user", "content": "Hello"}
        			],
        			"max_tokens": 50
				}`

				req, err := http.NewRequest(http.MethodPost, proxyBaseAddr+reqcommon.PathChatCompletions, bytes.NewReader([]byte(body)))
				Expect(err).ToNot(HaveOccurred())
				req.Header.Add(routing.PrefillEndpointHeader, prefillBackend.URL[len("http://"):])

				_, err = http.DefaultClient.Do(req)
				Expect(err).ToNot(HaveOccurred())

				Expect(prefillHandler.RequestCount.Load()).To(BeNumerically("==", 1))

				Expect(prefillHandler.CompletionRequests).To(HaveLen(1))
				prq1 := prefillHandler.CompletionRequests[0]

				Expect(prq1).ToNot(HaveKey(reqcommon.FieldDoRemoteDecode))
				Expect(prq1).To(HaveKey(reqcommon.FieldKVTransferParams))

				prq1kv, ok := prq1[reqcommon.FieldKVTransferParams].(map[string]any)
				Expect(ok).To(BeTrue())
				Expect(prq1kv).To(HaveKeyWithValue(reqcommon.FieldDoRemoteDecode, true))

				Expect(prq1).To(HaveKeyWithValue("stream", false))
				Expect(prq1).ToNot(HaveKey("stream_options"))

				Expect(prefillHandler.CompletionResponses).To(HaveLen(1))
				prp1 := prefillHandler.CompletionResponses[0]
				Expect(prp1).To(HaveKey(reqcommon.FieldKVTransferParams))

				prp1kv, ok := prp1[reqcommon.FieldKVTransferParams].(map[string]any)
				Expect(ok).To(BeTrue())

				Expect(prp1kv).To(HaveKey(reqcommon.FieldRemoteBlockIDs))
				Expect(prp1kv).To(HaveKey(reqcommon.FieldRemoteEngineID))

				Expect(decodeHandler.RequestCount.Load()).To(BeNumerically("==", 1))
				Expect(decodeHandler.CompletionRequests).To(HaveLen(1))
				drq1 := decodeHandler.CompletionRequests[0]
				Expect(drq1).To(HaveKey(reqcommon.FieldKVTransferParams))

				drq1kv, ok := drq1[reqcommon.FieldKVTransferParams].(map[string]any)
				Expect(ok).To(BeTrue())

				Expect(drq1kv).To(HaveKey(reqcommon.FieldRemoteBlockIDs))
				Expect(drq1kv).To(HaveKey(reqcommon.FieldRemoteEngineID))

				cancelFn()
				<-stoppedCh
			})
		})
	})
})

var _ = Describe("SSRF protection startup warning", func() {
	It("is logged once per process when protection is disabled", func() {
		var mu sync.Mutex
		var logged []string
		logger := funcr.New(func(prefix, args string) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, prefix+" "+args)
		}, funcr.Options{Verbosity: logging.DEFAULT})
		ctx, cancelFn := context.WithCancel(log.IntoContext(context.Background(), logger))
		defer cancelFn()

		// Two data parallel ranks, so two servers share the validator.
		httpLn, err := fwknet.ReserveListener()
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = httpLn.Close() })
		rankLn, err := fwknet.ReserveListener()
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = rankLn.Close() })

		decoderURL, err := url.Parse("http://localhost:8001")
		Expect(err).ToNot(HaveOccurred())

		proxy := NewProxy(Config{
			Port:             strconv.Itoa(httpLn.Addr().(*net.TCPAddr).Port),
			DecoderURL:       decoderURL,
			DataParallelSize: 2,
		})
		proxy.HTTPListener = httpLn
		proxy.DataParallelListeners = []net.Listener{rankLn}

		errCh := make(chan error, 1)
		go func() { errCh <- proxy.Start(ctx) }()

		Eventually(proxy.readyCh, "5s").Should(BeClosed())
		cancelFn()
		Eventually(errCh, "5s").Should(Receive(BeNil()))

		mu.Lock()
		defer mu.Unlock()
		var warnings []string
		for _, line := range logged {
			if strings.Contains(line, "SSRF protection is disabled") {
				warnings = append(warnings, line)
			}
		}
		Expect(warnings).To(HaveLen(1))
		Expect(warnings[0]).To(And(
			ContainSubstring("--"+enableSSRFProtection),
			ContainSubstring(routing.PrefillEndpointHeader),
			ContainSubstring(routing.EncoderEndpointsHeader),
			ContainSubstring(reqcommon.FieldRemoteKVSource),
		))
	})
})

func TestSidecarProxiesUseSharedBufferPool(t *testing.T) {
	// Position-dependent payload: a uniform body would not catch
	// permutation or offset corruption in the pooled copy buffer.
	want := make([]byte, 64*1024)
	for i := range want {
		want[i] = byte(i ^ (i >> 8))
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(want)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	s := NewProxy(Config{Port: "0", DecoderURL: upstreamURL})
	decoder := s.createDecoderProxyHandler(upstreamURL, false)
	if decoder.BufferPool != sharedProxyBufferPool {
		t.Fatal("decoder proxy must use the shared buffer pool")
	}
	prefiller, err := s.prefillerProxyHandler(upstreamURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	reverseProxy, ok := prefiller.(*httputil.ReverseProxy)
	if !ok {
		t.Fatalf("prefiller handler is %T, want *httputil.ReverseProxy", prefiller)
	}
	if reverseProxy.BufferPool != sharedProxyBufferPool {
		t.Fatal("prefiller proxy must use the shared buffer pool")
	}

	recorder := httptest.NewRecorder()
	decoder.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("proxied response status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if !bytes.Equal(recorder.Body.Bytes(), want) {
		t.Fatalf("proxied body differs from upstream body: got %d bytes, want %d identical bytes", recorder.Body.Len(), len(want))
	}
}

func TestProxyBufferPoolGetPut(t *testing.T) {
	// Literal 32768, not proxyBufferSize: the pooled size must stay equal
	// to the 32 KiB buffer httputil.ReverseProxy allocates when BufferPool
	// is nil, so a change to the constant must fail here.
	buf := sharedProxyBufferPool.Get()
	if len(buf) != 32768 || cap(buf) != 32768 {
		t.Fatalf("pool buffer len/cap = %d/%d, want 32768", len(buf), cap(buf))
	}
	sharedProxyBufferPool.Put(buf[:0])
	if got := sharedProxyBufferPool.Get(); len(got) != 32768 || cap(got) != 32768 {
		t.Fatalf("pool returned len/cap %d/%d after Put, want 32768", len(got), cap(got))
	}

	// Capacity boundaries: only an exactly-32768 buffer is retained.
	// A marker byte makes retention observable in a fresh pool; retries
	// absorb a GC clearing the pool between Put and Get.
	for _, tc := range []struct {
		capacity int
		retained bool
	}{
		{16, false},
		{32767, false},
		{32768, true},
		{32769, false},
		{64 * 1024, false},
	} {
		retained := false
		for range 3 {
			pool := &proxyBufferPool{pool: sync.Pool{New: func() any {
				buf := make([]byte, proxyBufferSize)
				return &buf
			}}}
			marked := make([]byte, tc.capacity)
			marked[0] = 0xA5
			pool.Put(marked[:0])
			got := pool.Get()
			if len(got) != 32768 || cap(got) != 32768 {
				t.Fatalf("Put cap %d: pool returned len/cap %d/%d, want 32768", tc.capacity, len(got), cap(got))
			}
			if got[0] == 0xA5 {
				retained = true
				break
			}
		}
		if retained != tc.retained {
			t.Fatalf("Put cap %d: retained = %v, want %v", tc.capacity, retained, tc.retained)
		}
	}

}

func TestPrefillerProxyByteOracle(t *testing.T) {
	// Same position-dependent oracle as the decoder leg, through the
	// prefiller handler: both legs share the pool, so both must prove
	// byte identity, not just pool identity.
	want := make([]byte, 64*1024)
	for i := range want {
		want[i] = byte(i ^ (i >> 8))
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(want)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := NewProxy(Config{Port: "0", DecoderURL: upstreamURL})
	prefiller, err := s.prefillerProxyHandler(upstreamURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	prefiller.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("proxied response status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if !bytes.Equal(recorder.Body.Bytes(), want) {
		t.Fatalf("prefiller body differs from upstream body: got %d bytes, want %d identical bytes", recorder.Body.Len(), len(want))
	}
}

func TestDecoderProxyStreamingChunkBoundaries(t *testing.T) {
	// Chunk sizes straddle the 32768 copy buffer: one byte under, one
	// byte, exactly one buffer, then a tail. A pooled buffer that is
	// resliced or offset wrong corrupts bytes at a boundary.
	want := make([]byte, 32767+1+32768+3)
	for i := range want {
		want[i] = byte(i ^ (i >> 8) ^ (i >> 16))
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream ResponseWriter is not a Flusher")
			return
		}
		rest := want
		for _, n := range []int{32767, 1, 32768, 3} {
			_, _ = w.Write(rest[:n])
			flusher.Flush()
			rest = rest[n:]
		}
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	decoder := NewProxy(Config{Port: "0", DecoderURL: upstreamURL}).createDecoderProxyHandler(upstreamURL, false)
	recorder := httptest.NewRecorder()
	decoder.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("proxied response status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if !bytes.Equal(recorder.Body.Bytes(), want) {
		t.Fatalf("streamed body differs from upstream body: got %d bytes, want %d identical bytes", recorder.Body.Len(), len(want))
	}
}

func TestProxyBufferPoolConcurrentUse(t *testing.T) {
	// Concurrent Get/Put plus parallel proxied responses with distinct
	// payloads through both legs. Run under -race in CI: a buffer handed
	// to two responses at once corrupts bytes or trips the detector.
	const workers = 16
	payloads := make([][]byte, workers)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.URL.Query().Get("id"))
		if err != nil || id < 0 || id >= workers {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(payloads[id])
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := NewProxy(Config{Port: "0", DecoderURL: upstreamURL})
	decoder := s.createDecoderProxyHandler(upstreamURL, false)
	prefiller, err := s.prefillerProxyHandler(upstreamURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	for id := range payloads {
		payloads[id] = make([]byte, 40*1024)
		for i := range payloads[id] {
			payloads[id][i] = byte(id ^ i ^ (i >> 8))
		}
	}
	var wg sync.WaitGroup
	for id := range workers {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 50 {
				buf := sharedProxyBufferPool.Get()
				buf[0] = byte(id)
				sharedProxyBufferPool.Put(buf)
			}
		}()
		go func() {
			defer wg.Done()
			var handler http.Handler = decoder
			if id%2 == 1 {
				handler = prefiller
			}
			for range 10 {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/chat/completions?id="+strconv.Itoa(id), nil))
				if recorder.Code != http.StatusOK {
					t.Errorf("worker %d: status = %d, want %d", id, recorder.Code, http.StatusOK)
					return
				}
				if !bytes.Equal(recorder.Body.Bytes(), payloads[id]) {
					t.Errorf("worker %d: body differs from its upstream payload", id)
					return
				}
			}
		}()
	}
	wg.Wait()
}

type discardResponseWriter struct{ header http.Header }

func (w *discardResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}
func (w *discardResponseWriter) Flush()                      {}

func benchmarkDecoderProxy(b *testing.B, path string, handler http.HandlerFunc) {
	upstream := httptest.NewServer(handler)
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		b.Fatal(err)
	}
	decoder := NewProxy(Config{Port: "0", DecoderURL: upstreamURL}).createDecoderProxyHandler(upstreamURL, false)
	request := httptest.NewRequest(http.MethodGet, path, nil)
	b.ReportAllocs()
	for b.Loop() {
		decoder.ServeHTTP(&discardResponseWriter{}, request.Clone(request.Context()))
	}
}

// BenchmarkDecoderProxyServeHTTP measures a proxied 64 KiB response through
// the decoder handler, including the ReverseProxy copy buffer.
func BenchmarkDecoderProxyServeHTTP(b *testing.B) {
	body := bytes.Repeat([]byte("x"), 64*1024)
	benchmarkDecoderProxy(b, "/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	})
}

// BenchmarkDecoderProxyStreamingServeHTTP measures a streamed decoder
// response: 32 flushed 1 KiB chunks. The copy buffer is held for the whole
// response, so this covers the long-lived case the fixed-size benchmark
// does not: pooling saves the same single buffer allocation per response,
// spread over the stream lifetime.
func BenchmarkDecoderProxyStreamingServeHTTP(b *testing.B) {
	chunk := bytes.Repeat([]byte("x"), 1024)
	benchmarkDecoderProxy(b, "/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		for range 32 {
			_, _ = w.Write(chunk)
			flusher.Flush()
		}
	})
}

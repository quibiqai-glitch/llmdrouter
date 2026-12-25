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
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
)

func TestProxyTransportKeyedSharing(t *testing.T) {
	s := NewProxy(Config{Port: "0"})

	httpTransport := s.newProxyTransport("http", false)
	if got := s.newProxyTransport("http", true); got != httpTransport {
		t.Fatal("plain HTTP must ignore the TLS verification flag and share one transport")
	}
	httpsVerified := s.newProxyTransport(schemeHTTPS, false)
	if got := s.newProxyTransport(schemeHTTPS, false); got != httpsVerified {
		t.Fatal("repeated HTTPS verified lookup must return the shared transport")
	}
	if got := s.newProxyTransport(schemeHTTPS, true); got == httpsVerified || got == httpTransport {
		t.Fatal("HTTPS insecure must not share the verified or HTTP transport")
	}
	if got := s.Clone().newProxyTransport("http", false); got != httpTransport {
		t.Fatal("Clone must share the transport pool with its parent")
	}
	if got := len(s.transportPool().byKey); got != 3 {
		t.Fatalf("transport pool holds %d entries, want at most 3", got)
	}
}

func TestProxyTransportConcurrentFirstUse(t *testing.T) {
	s := &Server{} // struct literal: pool must be created lazily, once.
	const workers = 32
	got := make([]http.RoundTripper, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() { got[i] = s.newProxyTransport(schemeHTTPS, true) })
	}
	wg.Wait()
	for i, transport := range got {
		if transport != got[0] {
			t.Fatalf("worker %d got a different transport", i)
		}
	}
}

func TestSidecarProxiesUseSharedBufferPool(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 64*1024))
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
	if recorder.Code != http.StatusOK || recorder.Body.Len() != 64*1024 {
		t.Fatalf("proxied response = %d with %d bytes, want 200 with %d", recorder.Code, recorder.Body.Len(), 64*1024)
	}
}

func TestProxyBufferPoolGetPut(t *testing.T) {
	buf := sharedProxyBufferPool.Get()
	if len(buf) != proxyBufferSize || cap(buf) != proxyBufferSize {
		t.Fatalf("pool buffer len/cap = %d/%d, want %d", len(buf), cap(buf), proxyBufferSize)
	}
	sharedProxyBufferPool.Put(buf[:0])
	sharedProxyBufferPool.Put(make([]byte, 16)) // wrong capacity: dropped, not pooled
	if got := sharedProxyBufferPool.Get(); len(got) != proxyBufferSize {
		t.Fatalf("pool returned %d bytes after Put", len(got))
	}
}

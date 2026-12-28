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
	"testing"
)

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

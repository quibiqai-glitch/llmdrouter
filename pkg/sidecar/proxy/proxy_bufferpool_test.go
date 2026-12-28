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
		{32767, false},
		{32768, true},
		{32769, false},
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

	// A fresh pool makes wrong-capacity retention observable: if Put kept the
	// buffer, the next Get would return it instead of allocating a new one.
	for _, capacity := range []int{16, 64 * 1024} {
		pool := &proxyBufferPool{pool: sync.Pool{New: func() any {
			buf := make([]byte, proxyBufferSize)
			return &buf
		}}}
		pool.Put(make([]byte, 0, capacity))
		if got := pool.Get(); len(got) != proxyBufferSize || cap(got) != proxyBufferSize {
			t.Fatalf("Put with capacity %d: pool returned len/cap %d/%d, want %d", capacity, len(got), cap(got), proxyBufferSize)
		}
	}
}

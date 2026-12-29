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

// Package models
package models

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/epp/datalayer"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	extmodels "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/extractor/models"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/http"
)

func TestModelDataSourceFactory_TLS(t *testing.T) {
	tests := []struct {
		name    string
		params  string
		wantErr error
	}{
		{name: "https no certs", params: `{"scheme":"https"}`},
		{name: "client cert wired to loader", params: `{"scheme":"https","clientCertPath":"/nope/c.pem","clientKeyPath":"/nope/k.pem"}`, wantErr: http.ErrLoadClientCert},
		{name: "ca path wired to loader", params: `{"scheme":"https","insecureSkipVerify":false,"caCertPath":"/nope/ca.pem"}`, wantErr: http.ErrReadCACert},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds, err := ModelDataSourceFactory("m", fwkplugin.StrictDecoder(json.RawMessage(tt.params)), nil)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.NotNil(t, ds)
		})
	}
}

func TestDatasource(t *testing.T) {
	srcPlugin, err := ModelDataSourceFactory("models-data-source",
		fwkplugin.StrictDecoder(json.RawMessage(`{"scheme":"https","path":"/models","insecureSkipVerify":true}`)), nil)
	assert.Nil(t, err, "failed to create http datasource")
	source := srcPlugin.(fwkdl.PollingDispatcher)

	extPlugin, err := extmodels.ModelServerExtractorFactory("models-data-extractor", nil, nil)
	assert.Nil(t, err, "failed to create extractor")

	cfg := &datalayer.Config{
		Sources: []datalayer.DataSourceConfig{
			{
				Plugin:     source,
				Extractors: []fwkplugin.Plugin{extPlugin},
			},
		},
	}

	pollingInterval := 50 * time.Millisecond
	runtime := datalayer.NewRuntime(pollingInterval)

	err = runtime.Configure(cfg, logr.Logger{})
	assert.Nil(t, err, "failed to configure runtime")

	ctx := context.Background()
	pod := &fwkdl.EndpointMetadata{
		ID: types.NamespacedName{
			Name:      "pod1",
			Namespace: "default",
		},
		Address: "1.2.3.4:5678",
	}

	endpoint := runtime.NewEndpoint(ctx, pod)
	assert.NotNil(t, endpoint, "failed to create endpoint")

	err = source.Dispatch(ctx, endpoint)
	assert.NotNil(t, err, "expected dispatch to fail (no real HTTP target)")
}

// models-data-source targets the inference address (Address:Port), not a
// MetricsHost that points elsewhere, as multicluster-file-discovery sets it.
func TestModelsDataSourceQueriesInferenceAddress(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		assert.Equal(t, "/v1/models", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"llama-3-8b"}]}`)
	}))
	defer srv.Close()

	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	// MetricsHost answers nothing; polling succeeds only on Address:Port.
	ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:          types.NamespacedName{Namespace: "default", Name: "ep"},
		Address:     host,
		Port:        port,
		MetricsHost: net.JoinHostPort(host, "1"),
	}, nil)

	factoryPlugin, err := ModelDataSourceFactory("models", fwkplugin.StrictDecoder(json.RawMessage(`{}`)), nil)
	require.NoError(t, err)
	factorySrc := factoryPlugin.(fwkdl.PollingDispatcher)
	assert.NoError(t, factorySrc.Dispatch(t.Context(), ep))

	directSrc, err := NewHTTPModelsDataSource("http", "/v1/models", "models")
	require.NoError(t, err)
	assert.NoError(t, directSrc.Dispatch(t.Context(), ep))

	defaultSrc, err := NewDefaultHTTPModelsDataSource("models")
	require.NoError(t, err)
	assert.NoError(t, defaultSrc.Dispatch(t.Context(), ep))
}

// sharedScrapeTTL reaches the HTTP source: endpoints that resolve to the same
// URL share one fetch per TTL, and invalid values are rejected.
func TestModelDataSourceFactory_SharedScrapeTTL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m"}]}`)
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	p, err := ModelDataSourceFactory("shared", fwkplugin.StrictDecoder(json.RawMessage(`{"interval":"1s","sharedScrapeTTL":"500ms"}`)), nil)
	require.NoError(t, err)
	src := p.(fwkdl.PollingDispatcher)
	for i := range 2 {
		ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("server-rank-%d", i)},
			// Address:Port and MetricsHost both name the server, so the test
			// holds whichever one the source dials.
			Address:     host,
			Port:        port,
			MetricsHost: net.JoinHostPort(host, port),
		}, fwkdl.NewMetrics())
		require.NoError(t, src.Dispatch(t.Context(), ep))
	}
	assert.Equal(t, int32(1), hits.Load(), "two endpoints behind one URL share one fetch")

	for _, params := range []string{
		`{"interval":"1s","sharedScrapeTTL":"bogus"}`,
		`{"interval":"1s","sharedScrapeTTL":"1s"}`,
		`{"sharedScrapeTTL":"500ms"}`,
		`{"interval":"1s","sharedScrapeTTL":"AUTO"}`,
		`{"interval":"1s","sharedScrapeTTL":" auto"}`,
		`{"interval":"1s","sharedScrapeTTL":"auto "}`,
		`{"interval":"1s","sharedScrapeTTL":"-1s"}`,
	} {
		_, err := ModelDataSourceFactory("shared", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		assert.Error(t, err, params)
	}
}

// Default ("auto") sharing, parity with metrics: 8 ranks behind one models
// URL fetch once per scrape slot (3 GETs over 3 slots, was 24), while the
// "" / "0s" escape and one-port-per-rank keep every rank fetching (24).
// Polls carry the runtime's ScrapeSlot, so counts are exact, not timed.
func TestModelDataSourceFactory_AutoSharedScrapeCounts(t *testing.T) {
	var hits atomic.Int32
	var fail atomic.Bool
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		if fail.Load() {
			w.WriteHeader(nethttp.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m"}]}`)
	}))
	srv.Listener = ln // all loopback: two-host case uses 127.0.0.1 + 127.0.0.2
	srv.Start()
	defer srv.Close()
	host, port := "127.0.0.1", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	ranks := func(host, port string, n int) []*fwkdl.EndpointMetadata {
		metas := make([]*fwkdl.EndpointMetadata, n)
		for i := range metas {
			metas[i] = &fwkdl.EndpointMetadata{
				ID:           types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("%s-rank-%d", host, i)},
				Address:      host,
				Port:         port,
				MetricsHost:  net.JoinHostPort(host, port),
				RankIndex:    i,
				RankByHeader: true,
			}
		}
		return metas
	}
	pollSlots := func(src *http.HTTPDataSource[*extmodels.ModelResponse], metas []*fwkdl.EndpointMetadata, slots int) int32 {
		t.Helper()
		before := hits.Load()
		for slot := range slots {
			for _, meta := range metas {
				ctx := fwkdl.WithScrapeSlot(t.Context(), fwkdl.ScrapeSlot{
					Index: int64(slot), End: time.Now().Add(time.Hour), Metadata: meta,
				})
				got, err := src.Poll(ctx, fwkdl.NewEndpoint(meta, nil))
				require.NoError(t, err)
				require.Len(t, got.Data, 1, "every rank reads the shared list")
				assert.Equal(t, "m", got.Data[0].ID)
			}
		}
		return hits.Load() - before
	}
	mk := func(params string) *http.HTTPDataSource[*extmodels.ModelResponse] {
		t.Helper()
		p, err := ModelDataSourceFactory("counts", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		require.NoError(t, err, params)
		return p.(*http.HTTPDataSource[*extmodels.ModelResponse])
	}

	metas8 := ranks(host, port, 8)
	def := mk(`{}`)
	_, ok := def.ScrapeHost(metas8[0])
	assert.True(t, ok, "default source must report its scrape host so the runtime polls ranks together")
	assert.Equal(t, int32(3), pollSlots(def, metas8, 3), "default {}: 8 ranks x 3 slots share one fetch per slot")
	assert.Equal(t, int32(3), pollSlots(mk(`{"sharedScrapeTTL":"auto"}`), metas8, 3), "explicit auto")
	assert.Equal(t, int32(3), pollSlots(mk(`{"interval":"200ms"}`), metas8, 3), "interval only: default still auto")
	assert.Equal(t, int32(3), pollSlots(mk(`{"sharedScrapeTTL":null}`), metas8, 3),
		"JSON null leaves the auto default in place")
	zero := mk(`{"sharedScrapeTTL":"0"}`)
	_, ok = zero.ScrapeHost(metas8[0])
	assert.False(t, ok, `"0" disables sharing like "0s"`)
	assert.Equal(t, int32(24), pollSlots(zero, metas8, 3), `"0" restores per-rank fetches`)
	for _, escape := range []string{`{"sharedScrapeTTL":"0s"}`, `{"sharedScrapeTTL":""}`} {
		src := mk(escape)
		_, ok := src.ScrapeHost(metas8[0])
		assert.False(t, ok, escape)
		assert.Equal(t, int32(24), pollSlots(src, metas8, 3), escape+": escape restores per-rank fetches")
	}
	assert.Equal(t, int32(1), pollSlots(mk(`{"interval":"20s","sharedScrapeTTL":"10s"}`), metas8, 3),
		"explicit TTL honoured, not upgraded to auto (auto would fetch once per slot)")
	assert.Equal(t, int32(3), pollSlots(mk(`{}`), metas8[:1], 3), "lone rank fetches per slot, as without sharing")
	twoHosts := append(ranks("127.0.0.1", port, 4), ranks("127.0.0.2", port, 4)...)
	assert.Equal(t, int32(6), pollSlots(mk(`{}`), twoHosts, 3), "two hosts x 4 ranks: one fetch per host per slot")

	// The models-responder default source takes no operator parameters; it
	// must carry the auto default itself.
	responder, err := NewDefaultHTTPModelsDataSource("responder")
	require.NoError(t, err)
	assert.Equal(t, int32(3), pollSlots(responder, metas8, 3), "responder default source shares")

	// A failed shared scrape is one GET and a failed poll for every rank;
	// the next slot fetches again and recovers (errors are not cached
	// across slots).
	failSrc := mk(`{}`)
	pollSlotErrs := func(slot int64) (int32, int) {
		before := hits.Load()
		errs := 0
		for _, meta := range metas8 {
			ctx := fwkdl.WithScrapeSlot(t.Context(), fwkdl.ScrapeSlot{
				Index: slot, End: time.Now().Add(time.Hour), Metadata: meta,
			})
			if _, err := failSrc.Poll(ctx, fwkdl.NewEndpoint(meta, nil)); err != nil {
				errs++
			}
		}
		return hits.Load() - before, errs
	}
	fail.Store(true)
	got, errs := pollSlotErrs(100)
	assert.Equal(t, int32(1), got, "failed shared scrape is one GET")
	assert.Equal(t, 8, errs, "failed shared scrape fails every rank on the URL")
	fail.Store(false)
	got, errs = pollSlotErrs(101)
	assert.Equal(t, int32(1), got, "recovery slot fetches once")
	assert.Zero(t, errs, "every rank recovers in the next slot")

	// One port per rank: distinct URLs never share.
	perRank := make([]*fwkdl.EndpointMetadata, 0, 8)
	for range 8 {
		one := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m"}]}`)
		}))
		defer one.Close()
		h, p, err := net.SplitHostPort(one.Listener.Addr().String())
		require.NoError(t, err)
		perRank = append(perRank, ranks(h, p, 1)[0])
	}
	assert.Equal(t, int32(24), pollSlots(mk(`{}`), perRank, 3), "one port per rank: no sharing across ports")
}

// BenchmarkModelsAutoSharedScrape measures one scrape slot for 8 ranks
// behind one models URL against a counting server with a fixed 5ms handler
// delay (one RTT). Ranks poll concurrently, as the runtime does, so wall
// time is expected to be ~flat: the claim is GETs/op (auto 1, escape0s 8),
// not latency. loneRank has no slot (runtime-faithful: a lone endpoint is
// not slot-polled) and twoHosts is 4+4 ranks on two hosts (2 GETs/op).
func BenchmarkModelsAutoSharedScrape(b *testing.B) {
	var hits atomic.Int32
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(b, err)
	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		time.Sleep(5 * time.Millisecond)
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m"}]}`)
	}))
	srv.Listener = ln
	srv.Start()
	b.Cleanup(srv.Close)
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ranks := func(host string, n int) []*fwkdl.EndpointMetadata {
		metas := make([]*fwkdl.EndpointMetadata, n)
		for i := range metas {
			metas[i] = &fwkdl.EndpointMetadata{
				ID:           types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("%s-rank-%d", host, i)},
				Address:      host,
				Port:         port,
				MetricsHost:  net.JoinHostPort(host, port),
				RankIndex:    i,
				RankByHeader: true,
			}
		}
		return metas
	}
	mk := func(params string) *http.HTTPDataSource[*extmodels.ModelResponse] {
		p, err := ModelDataSourceFactory("bench", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		require.NoError(b, err, params)
		return p.(*http.HTTPDataSource[*extmodels.ModelResponse])
	}
	metas8 := ranks("127.0.0.1", 8)
	twoHosts := append(ranks("127.0.0.1", 4), ranks("127.0.0.2", 4)...)
	rows := []struct {
		name   string
		src    *http.HTTPDataSource[*extmodels.ModelResponse]
		metas  []*fwkdl.EndpointMetadata
		slot   bool
		expect int32
	}{
		{"auto", mk(`{}`), metas8, true, 1},
		{"escape0s", mk(`{"sharedScrapeTTL":"0s"}`), metas8, true, 8},
		{"loneRank", mk(`{}`), metas8[:1], false, 1},
		{"twoHosts", mk(`{}`), twoHosts, true, 2},
	}
	for _, row := range rows {
		b.Run(row.name, func(b *testing.B) {
			var slot atomic.Int64
			pollAll := func() {
				idx := slot.Add(1)
				var wg sync.WaitGroup
				for _, meta := range row.metas {
					wg.Go(func() {
						ctx := b.Context()
						if row.slot {
							ctx = fwkdl.WithScrapeSlot(ctx, fwkdl.ScrapeSlot{Index: idx, End: time.Now().Add(time.Minute), Metadata: meta})
						}
						got, err := row.src.Poll(ctx, fwkdl.NewEndpoint(meta, nil))
						if err != nil {
							b.Error(err)
							return
						}
						if len(got.Data) != 1 {
							b.Errorf("want 1 model, got %d", len(got.Data))
						}
					})
				}
				wg.Wait()
			}
			pollAll()
			pollAll()
			hits.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				pollAll()
			}
			b.StopTimer()
			got := hits.Load()
			b.ReportMetric(float64(got)/float64(b.N), "GETs/op")
			if want := row.expect * int32(b.N); got != want {
				b.Fatalf("GETs = %d, want exactly %d (%d/op)", got, want, row.expect)
			}
		})
	}
}

// Every constructor sends VLLM_API_KEY as a Bearer token, as vLLM and SGLang
// started with --api-key require on /v1/models.
func TestModelsDataSourceSendsVLLMAPIKey(t *testing.T) {
	t.Setenv(reqcommon.VLLMAPIKeyEnvVar, "secret")
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(nethttp.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m"}]}`)
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:      types.NamespacedName{Namespace: "default", Name: "ep"},
		Address: host,
		Port:    port,
	}, nil)

	factoryPlugin, err := ModelDataSourceFactory("models", fwkplugin.StrictDecoder(json.RawMessage(`{}`)), nil)
	require.NoError(t, err)
	assert.NoError(t, factoryPlugin.(fwkdl.PollingDispatcher).Dispatch(t.Context(), ep))

	directSrc, err := NewHTTPModelsDataSource("http", "/v1/models", "models")
	require.NoError(t, err)
	assert.NoError(t, directSrc.Dispatch(t.Context(), ep))

	defaultSrc, err := NewDefaultHTTPModelsDataSource("models")
	require.NoError(t, err)
	assert.NoError(t, defaultSrc.Dispatch(t.Context(), ep))
}

func TestModelsDataSourceWithoutVLLMAPIKey(t *testing.T) {
	t.Setenv(reqcommon.VLLMAPIKeyEnvVar, "")
	var gotAuth atomic.Value
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		gotAuth.Store(r.Header.Values("Authorization"))
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m"}]}`)
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:      types.NamespacedName{Namespace: "default", Name: "ep"},
		Address: host,
		Port:    port,
	}, nil)

	src, err := NewDefaultHTTPModelsDataSource("models")
	require.NoError(t, err)
	require.NoError(t, src.Dispatch(t.Context(), ep))
	assert.Empty(t, gotAuth.Load())
}

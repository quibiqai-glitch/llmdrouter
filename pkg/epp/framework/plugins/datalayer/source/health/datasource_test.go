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

package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	"github.com/llm-d/llm-d-router/pkg/epp/datalayer"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/http"
	httpcontract "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/http/httptest"
)

func newFactorySource(t *testing.T, params string) fwkdl.PollingDispatcher {
	t.Helper()
	p, err := HealthDataSourceFactory("health", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
	require.NoError(t, err)
	return p.(fwkdl.PollingDispatcher)
}

// endpointFor returns an endpoint whose address and metrics host point at srv.
func endpointFor(t *testing.T, srv *httptest.Server) fwkdl.Endpoint {
	t.Helper()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	return fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:          types.NamespacedName{Namespace: "default", Name: "ep"},
		Address:     host,
		Port:        port,
		MetricsHost: net.JoinHostPort(host, port),
	}, nil)
}

func TestHealthDataSourceFactory(t *testing.T) {
	tests := []struct {
		name    string
		params  string
		wantErr string
		errIs   error
	}{
		{name: "defaults", params: `{}`},
		{name: "all fields", params: `{"scheme":"https","path":"/ready?x=1","port":15080,"proxyURL":"http://127.0.0.1:15081","interval":"2s"}`},
		{name: "port too low", params: `{"port":0}`, wantErr: "invalid port"},
		{name: "port too high", params: `{"port":65536}`, wantErr: "invalid port"},
		{name: "bad interval", params: `{"interval":"soon"}`, wantErr: "interval"},
		{name: "bad scheme", params: `{"scheme":"ftp"}`, wantErr: "unsupported scheme"},
		{name: "unknown field", params: `{"timeout":"1s"}`, wantErr: "unknown field"},
		{name: "client cert wired to loader", params: `{"scheme":"https","clientCertPath":"/nope/c.pem","clientKeyPath":"/nope/k.pem"}`, errIs: http.ErrLoadClientCert},
		{name: "ca path wired to loader", params: `{"scheme":"https","insecureSkipVerify":false,"caCertPath":"/nope/ca.pem"}`, errIs: http.ErrReadCACert},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := HealthDataSourceFactory("health", fwkplugin.StrictDecoder(json.RawMessage(tt.params)), nil)
			switch {
			case tt.errIs != nil:
				assert.ErrorIs(t, err, tt.errIs)
			case tt.wantErr != "":
				assert.ErrorContains(t, err, tt.wantErr)
			default:
				require.NoError(t, err)
				assert.Equal(t, fwkplugin.TypedName{Type: HealthDataSourceType, Name: "health"}, p.TypedName())
			}
		})
	}
}

func TestHealthDataSourceDispatch(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{name: "200 with empty body", status: nethttp.StatusOK},
		{name: "200 body is not parsed", status: nethttp.StatusOK, body: `{"status":"ok"}`},
		{name: "503 fails", status: nethttp.StatusServiceUnavailable, wantErr: true},
		{name: "412 fails", status: nethttp.StatusPreconditionFailed, wantErr: true},
		{name: "204 fails", status: nethttp.StatusNoContent, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
				gotPath = r.URL.RequestURI()
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			src := newFactorySource(t, `{"path":"/health?probe=1"}`)
			err := src.Dispatch(context.Background(), endpointFor(t, srv))
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, "/health?probe=1", gotPath)
		})
	}
}

func TestHealthDataSourceDefaultPath(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(nethttp.HandlerFunc(func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		gotPath = r.URL.Path
	}))
	defer srv.Close()

	src := newFactorySource(t, `{}`)
	require.NoError(t, src.Dispatch(context.Background(), endpointFor(t, srv)))
	assert.Equal(t, defaultHealthPath, gotPath)
}

func TestHealthDataSourcePortOverride(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(_ nethttp.ResponseWriter, _ *nethttp.Request) {}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	// The endpoint's own port answers nothing; the probe succeeds only on the override.
	ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:          types.NamespacedName{Namespace: "default", Name: "ep"},
		Address:     host,
		Port:        "1",
		MetricsHost: net.JoinHostPort(host, "1"),
	}, nil)
	src := newFactorySource(t, `{"port":`+port+`}`)
	assert.NoError(t, src.Dispatch(context.Background(), ep))
}

func TestHealthDataSourceProxyURL(t *testing.T) {
	var gotURL string
	proxy := httptest.NewServer(nethttp.HandlerFunc(func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		gotURL = r.URL.String()
	}))
	defer proxy.Close()

	// The endpoint address is in TEST-NET-1 and never answers: the probe only
	// succeeds if it goes through the proxy.
	ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:          types.NamespacedName{Namespace: "default", Name: "ep"},
		Address:     "192.0.2.1",
		Port:        "9080",
		MetricsHost: "192.0.2.1:9080",
	}, nil)
	src := newFactorySource(t, `{"proxyURL":"`+proxy.URL+`"}`)
	require.NoError(t, src.Dispatch(context.Background(), ep))
	assert.Equal(t, "http://192.0.2.1:9080/health", gotURL)
}

func TestHealthDataSourceUnreachable(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(_ nethttp.ResponseWriter, _ *nethttp.Request) {}))
	ep := endpointFor(t, srv)
	srv.Close()

	src := newFactorySource(t, `{}`)
	assert.Error(t, src.Dispatch(context.Background(), ep))
}

// Without a port, the probe targets the inference address (Address:Port), not
// a MetricsHost that points elsewhere, as multicluster-file-discovery sets it.
func TestHealthDataSourceProbesInferenceAddress(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(_ nethttp.ResponseWriter, _ *nethttp.Request) {}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	// MetricsHost answers nothing; the probe succeeds only on Address:Port.
	ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:          types.NamespacedName{Namespace: "default", Name: "ep"},
		Address:     host,
		Port:        port,
		MetricsHost: net.JoinHostPort(host, "1"),
	}, nil)

	factorySrc := newFactorySource(t, `{}`)
	assert.NoError(t, factorySrc.Dispatch(context.Background(), ep))

	directSrc, err := NewHTTPHealthDataSource("http", defaultHealthPath, "health")
	require.NoError(t, err)
	assert.NoError(t, directSrc.Dispatch(context.Background(), ep))
}

// A health source needs no extractor: the collector records its poll outcome
// for the endpoint-health-filter.
func TestHealthDataSourceConfiguresWithoutExtractors(t *testing.T) {
	src, err := NewHTTPHealthDataSource("http", defaultHealthPath, "health", http.WithInterval(2*time.Second))
	require.NoError(t, err)

	rt := datalayer.NewRuntime(50 * time.Millisecond)
	require.NoError(t, rt.Configure(&datalayer.Config{
		Sources: []datalayer.DataSourceConfig{{Plugin: src}},
	}, logr.Discard()))
}

func TestParseHealth_Contract(t *testing.T) {
	httpcontract.ParserContract(t, parseHealth,
		[]byte(""),
		[]byte("{}"),
		[]byte("OK"),
		[]byte(strings.Repeat("x", maxResponseBytes+1)),
	)
}

// countingReader serves n bytes, then err (io.EOF when nil), and records how
// many bytes were read.
type countingReader struct {
	n    int
	read int
	err  error
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		if c.err != nil {
			return 0, c.err
		}
		return 0, io.EOF
	}
	k := min(len(p), c.n)
	c.n -= k
	c.read += k
	return k, nil
}

// parseHealth drains a body up to maxResponseBytes, so the connection can be
// reused, and stops reading there.
func TestParseHealthDrainsBoundedBody(t *testing.T) {
	small := &countingReader{n: 1024}
	_, err := parseHealth(small)
	require.NoError(t, err)
	assert.Equal(t, 1024, small.read, "drains a body below the cap")

	large := &countingReader{n: maxResponseBytes + 4096}
	_, err = parseHealth(large)
	require.NoError(t, err)
	assert.Equal(t, maxResponseBytes, large.read, "stops at the cap")
}

func TestParseHealthWrapsReadError(t *testing.T) {
	readErr := errors.New("connection reset")
	_, err := parseHealth(&countingReader{n: 10, err: readErr})
	assert.ErrorIs(t, err, readErr)
}

// sharedScrapeTTL reaches the HTTP source: endpoints that resolve to the same
// URL share one probe per TTL, and invalid values are rejected.
func TestHealthDataSourceFactory_SharedScrapeTTL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "")
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	p, err := HealthDataSourceFactory("shared", fwkplugin.StrictDecoder(json.RawMessage(`{"interval":"1s","sharedScrapeTTL":"500ms"}`)), nil)
	require.NoError(t, err)
	src := p.(fwkdl.PollingDispatcher)
	for i := range 2 {
		ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
			ID:      types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("server-rank-%d", i)},
			Address: host,
			Port:    port,
		}, fwkdl.NewMetrics())
		require.NoError(t, src.Dispatch(t.Context(), ep))
	}
	assert.Equal(t, int32(1), hits.Load(), "two endpoints behind one URL share one probe")

	for _, params := range []string{
		`{"interval":"1s","sharedScrapeTTL":"bogus"}`,
		`{"interval":"1s","sharedScrapeTTL":"1s"}`,
		`{"sharedScrapeTTL":"500ms"}`,
		`{"interval":"1s","sharedScrapeTTL":"AUTO"}`,
		`{"interval":"1s","sharedScrapeTTL":" auto"}`,
		`{"interval":"1s","sharedScrapeTTL":"auto "}`,
		`{"interval":"1s","sharedScrapeTTL":"-1s"}`,
	} {
		_, err := HealthDataSourceFactory("shared", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		assert.Error(t, err, params)
	}
}

// Default ("auto") sharing, parity with metrics/models/dcgm: 8 ranks behind
// one health URL probe once per scrape slot (3 GETs over 3 slots, was 24),
// while the "" / "0s" escape keeps every rank probing (24). A failed shared
// probe counts as a failed poll for every rank on the URL, from one GET.
// Polls carry the runtime's ScrapeSlot, so counts are exact, not timed.
func TestHealthDataSourceFactory_AutoSharedScrapeCounts(t *testing.T) {
	var hits atomic.Int32
	var fail atomic.Bool
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		if fail.Load() {
			w.WriteHeader(nethttp.StatusInternalServerError)
		}
	}))
	srv.Listener = ln // all loopback: two-host case uses 127.0.0.1 + 127.0.0.2
	srv.Start()
	defer srv.Close()
	host, port := "127.0.0.1", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	ranks := func(host string, n int) []*fwkdl.EndpointMetadata {
		metas := make([]*fwkdl.EndpointMetadata, n)
		for i := range metas {
			metas[i] = &fwkdl.EndpointMetadata{
				ID:           types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("%s-rank-%d", host, i)},
				Address:      host,
				Port:         port,
				RankIndex:    i,
				RankByHeader: true,
			}
		}
		return metas
	}
	pollSlots := func(src *http.HTTPDataSource[Status], metas []*fwkdl.EndpointMetadata, slots int) (int32, int) {
		t.Helper()
		before := hits.Load()
		errs := 0
		for slot := range slots {
			for _, meta := range metas {
				ctx := fwkdl.WithScrapeSlot(t.Context(), fwkdl.ScrapeSlot{
					Index: int64(slot), End: time.Now().Add(time.Hour), Metadata: meta,
				})
				if _, err := src.Poll(ctx, fwkdl.NewEndpoint(meta, nil)); err != nil {
					errs++
				}
			}
		}
		return hits.Load() - before, errs
	}
	mk := func(params string) *http.HTTPDataSource[Status] {
		t.Helper()
		p, err := HealthDataSourceFactory("counts", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		require.NoError(t, err, params)
		return p.(*http.HTTPDataSource[Status])
	}

	metas8 := ranks(host, 8)
	def := mk(`{}`)
	_, ok := def.ScrapeHost(metas8[0])
	assert.True(t, ok, "default source must report its scrape host so the runtime polls ranks together")
	got, errs := pollSlots(def, metas8, 3)
	assert.Equal(t, int32(3), got, "default {}: 8 ranks x 3 slots share one probe per slot")
	assert.Zero(t, errs)
	got, _ = pollSlots(mk(`{"sharedScrapeTTL":"auto"}`), metas8, 3)
	assert.Equal(t, int32(3), got, "explicit auto")
	got, _ = pollSlots(mk(`{"interval":"200ms"}`), metas8, 3)
	assert.Equal(t, int32(3), got, "interval only: default still auto")
	got, _ = pollSlots(mk(`{"sharedScrapeTTL":null}`), metas8, 3)
	assert.Equal(t, int32(3), got, "JSON null leaves the auto default in place")
	zero := mk(`{"sharedScrapeTTL":"0"}`)
	_, ok = zero.ScrapeHost(metas8[0])
	assert.False(t, ok, `"0" disables sharing like "0s"`)
	got, _ = pollSlots(zero, metas8, 3)
	assert.Equal(t, int32(24), got, `"0" restores per-rank probes`)
	for _, escape := range []string{`{"sharedScrapeTTL":"0s"}`, `{"sharedScrapeTTL":""}`} {
		src := mk(escape)
		_, ok := src.ScrapeHost(metas8[0])
		assert.False(t, ok, escape)
		got, _ = pollSlots(src, metas8, 3)
		assert.Equal(t, int32(24), got, escape+": escape restores per-rank probes")
	}
	got, _ = pollSlots(mk(`{"interval":"20s","sharedScrapeTTL":"10s"}`), metas8, 3)
	assert.Equal(t, int32(1), got, "explicit TTL honoured, not upgraded to auto")
	got, _ = pollSlots(mk(`{}`), metas8[:1], 3)
	assert.Equal(t, int32(3), got, "lone rank probes per slot, as without sharing")
	twoHosts := append(ranks("127.0.0.1", 4), ranks("127.0.0.2", 4)...)
	got, _ = pollSlots(mk(`{}`), twoHosts, 3)
	assert.Equal(t, int32(6), got, "two hosts x 4 ranks: one probe per host per slot")

	// Failure and recovery on one source: a failed shared probe is one
	// GET failing every rank, and the next slot probes again and recovers
	// (errors are not cached across slots).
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
	got, errs = pollSlotErrs(100)
	assert.Equal(t, int32(1), got, "failed shared probe is one GET")
	assert.Equal(t, 8, errs, "failed shared probe fails every rank on the URL")
	fail.Store(false)
	got, errs = pollSlotErrs(101)
	assert.Equal(t, int32(1), got, "recovery slot probes once")
	assert.Zero(t, errs, "every rank recovers in the next slot")
}

// BenchmarkHealthAutoSharedScrape mirrors the models/dcgm rows: 8 ranks
// behind one health URL against a counting server with a fixed 5ms handler
// delay (one RTT). Ranks poll concurrently, as the runtime does, so wall
// time is expected to be ~flat: the claim is GETs/op (auto 1, escape0s 8),
// not latency. loneRank has no slot (runtime-faithful: a lone endpoint is
// not slot-polled) and twoHosts is 4+4 ranks on two hosts (2 GETs/op).
func BenchmarkHealthAutoSharedScrape(b *testing.B) {
	var hits atomic.Int32
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(b, err)
	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		time.Sleep(5 * time.Millisecond)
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
	mk := func(params string) *http.HTTPDataSource[Status] {
		p, err := HealthDataSourceFactory("bench", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		require.NoError(b, err, params)
		return p.(*http.HTTPDataSource[Status])
	}
	metas8 := ranks("127.0.0.1", 8)
	twoHosts := append(ranks("127.0.0.1", 4), ranks("127.0.0.2", 4)...)
	rows := []struct {
		name   string
		src    *http.HTTPDataSource[Status]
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
						if _, err := row.src.Poll(ctx, fwkdl.NewEndpoint(meta, nil)); err != nil {
							b.Error(err)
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

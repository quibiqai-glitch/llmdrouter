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

package dcgm

import (
	"encoding/json"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	extdcgm "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/extractor/dcgm"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/http"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/metrics"
)

func TestDCGMDataSourceFactory_Defaults(t *testing.T) {
	p, err := DCGMDataSourceFactory("test", fwkplugin.StrictDecoder(nil), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil plugin")
	}
	if got := p.TypedName().Type; got != DCGMDataSourceType {
		t.Errorf("Type = %q, want %q", got, DCGMDataSourceType)
	}
	if got := p.TypedName().Name; got != "test" {
		t.Errorf("Name = %q, want %q", got, "test")
	}
}

func TestDCGMDataSourceFactory_CustomParams(t *testing.T) {
	raw := []byte(`{"scheme":"https","path":"/gpu","port":9500,"insecureSkipVerify":false,"useNodeAddress":true}`)
	p, err := DCGMDataSourceFactory("custom", fwkplugin.StrictDecoder(raw), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil plugin")
	}
	if got := p.TypedName().Name; got != "custom" {
		t.Errorf("Name = %q, want %q", got, "custom")
	}
}

func TestDCGMDataSourceFactory_InvalidScheme(t *testing.T) {
	raw := []byte(`{"scheme":"grpc"}`)
	_, err := DCGMDataSourceFactory("test", fwkplugin.StrictDecoder(raw), nil)
	if err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
}

func TestDCGMDataSourceFactory_InvalidJSON(t *testing.T) {
	raw := []byte(`{invalid`)
	_, err := DCGMDataSourceFactory("test", fwkplugin.StrictDecoder(raw), nil)
	if err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}

func TestDCGMDataSourceFactory_UnknownField(t *testing.T) {
	raw := []byte(`{"scheme":"http","bogus":"value"}`)
	_, err := DCGMDataSourceFactory("test", fwkplugin.StrictDecoder(raw), nil)
	if err == nil {
		t.Fatal("expected error for unknown field (strict decoding)")
	}
}

func TestNewHTTPDCGMDataSource(t *testing.T) {
	ds, err := NewHTTPDCGMDataSource("http", "/metrics", 9400, "direct")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ds.TypedName().Type; got != DCGMDataSourceType {
		t.Errorf("Type = %q, want %q", got, DCGMDataSourceType)
	}
	if got := ds.TypedName().Name; got != "direct" {
		t.Errorf("Name = %q, want %q", got, "direct")
	}
}

func TestNewHTTPDCGMDataSource_WithUseNodeAddress(t *testing.T) {
	ds, err := NewHTTPDCGMDataSource("http", "/metrics", 9400, "node", http.WithUseNodeAddress())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ds == nil {
		t.Fatal("expected non-nil data source")
	}
}

func TestDCGMSourceParsesFamiliesOfBoundExtractors(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `# TYPE DCGM_FI_DEV_GPU_UTIL gauge
DCGM_FI_DEV_GPU_UTIL{pod="worker"} 73
# TYPE DCGM_FI_DEV_GPU_TEMP gauge
DCGM_FI_DEV_GPU_TEMP{pod="worker"} 42
`)
	}))
	t.Cleanup(srv.Close)
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	p, err := DCGMDataSourceFactory("dcgm", fwkplugin.StrictDecoder(json.RawMessage(`{"port":`+port+`}`)), nil)
	require.NoError(t, err)
	n, err := strconv.Atoi(port)
	require.NoError(t, err)
	direct, err := NewHTTPDCGMDataSource("http", "/metrics", n, "direct")
	require.NoError(t, err)

	type opaqueExtractor struct {
		fwkdl.PollingExtractor[metrics.PrometheusMetricMap]
	}
	for _, src := range []*http.HTTPDataSource[metrics.PrometheusMetricMap]{
		p.(*http.HTTPDataSource[metrics.PrometheusMetricMap]), direct,
	} {
		t.Run(src.TypedName().Name, func(t *testing.T) {
			ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{Address: host}, nil)
			got, err := src.Poll(t.Context(), ep)
			require.NoError(t, err)
			assert.Contains(t, got, "DCGM_FI_DEV_GPU_TEMP")
			assert.Contains(t, got, "DCGM_FI_DEV_GPU_UTIL")

			require.NoError(t, src.AppendExtractor(extdcgm.NewDCGMExtractor()))
			got, err = src.Poll(t.Context(), ep)
			require.NoError(t, err)
			assert.NotContains(t, got, "DCGM_FI_DEV_GPU_TEMP")
			samples := got["DCGM_FI_DEV_GPU_UTIL"].GetMetric()
			require.Len(t, samples, 1)
			assert.InDelta(t, 73, samples[0].GetGauge().GetValue(), 0)
			require.Len(t, samples[0].GetLabel(), 1)
			assert.Equal(t, "worker", samples[0].GetLabel()[0].GetValue())

			require.NoError(t, src.AppendExtractor(opaqueExtractor{extdcgm.NewDCGMExtractor()}))
			got, err = src.Poll(t.Context(), ep)
			require.NoError(t, err)
			assert.Contains(t, got, "DCGM_FI_DEV_GPU_TEMP")
			assert.Contains(t, got, "DCGM_FI_DEV_GPU_UTIL")
		})
	}
}

// sharedScrapeTTL reaches the HTTP source: endpoints that resolve to the same
// URL share one scrape per TTL, and invalid values are rejected.
func TestDCGMDataSourceFactory_SharedScrapeTTL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "# TYPE DCGM_FI_DEV_GPU_UTIL gauge\nDCGM_FI_DEV_GPU_UTIL 1\n")
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	p, err := DCGMDataSourceFactory("shared", fwkplugin.StrictDecoder(json.RawMessage(`{"port":`+port+`,"interval":"1s","sharedScrapeTTL":"500ms"}`)), nil)
	require.NoError(t, err)
	src := p.(fwkdl.PollingDispatcher)
	for i := range 2 {
		ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
			ID:      types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("server-rank-%d", i)},
			Address: host,
		}, fwkdl.NewMetrics())
		require.NoError(t, src.Dispatch(t.Context(), ep))
	}
	assert.Equal(t, int32(1), hits.Load(), "two endpoints behind one URL share one scrape")

	for _, params := range []string{
		`{"interval":"1s","sharedScrapeTTL":"bogus"}`,
		`{"interval":"1s","sharedScrapeTTL":"1s"}`,
		`{"sharedScrapeTTL":"500ms"}`,
		`{"interval":"1s","sharedScrapeTTL":"AUTO"}`,
		`{"interval":"1s","sharedScrapeTTL":" auto"}`,
		`{"interval":"1s","sharedScrapeTTL":"auto "}`,
		`{"interval":"1s","sharedScrapeTTL":"-1s"}`,
	} {
		_, err := DCGMDataSourceFactory("shared", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		assert.Error(t, err, params)
	}
}

func newDCGMTestSource(t *testing.T, body string) (*http.HTTPDataSource[metrics.PrometheusMetricMap], fwkdl.Endpoint) {
	t.Helper()
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	n, err := strconv.Atoi(port)
	require.NoError(t, err)
	src, err := NewHTTPDCGMDataSource("http", "/metrics", n, "dcgm")
	require.NoError(t, err)
	return src, fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{Address: host}, fwkdl.NewMetrics())
}

func TestDCGMSourceRejectsInvalidSample(t *testing.T) {
	src, endpoint := newDCGMTestSource(t, "DCGM_FI_DEV_GPU_UTIL invalid\n")
	got, err := src.Poll(t.Context(), endpoint)
	require.Error(t, err)
	require.Empty(t, got)
}

// A scrape that reaches the cap may contain a partial sample.
func TestDCGMSourceCapsResponse(t *testing.T) {
	sample := "DCGM_FI_DEV_GPU_UTIL 42\n"
	body := sample + strings.Repeat(" ", (8<<20)-len(sample)) + "not a metrics line {{{\n"
	src, endpoint := newDCGMTestSource(t, body)

	got, err := src.Poll(t.Context(), endpoint)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Empty(t, got)

	require.NoError(t, src.AppendExtractor(extdcgm.NewDCGMExtractor()))
	got, err = src.Poll(t.Context(), endpoint)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Empty(t, got)
}

func BenchmarkDCGMPoll(b *testing.B) {
	var page strings.Builder
	for _, field := range []string{
		"GPU_UTIL", "GPU_TEMP", "POWER_USAGE", "SM_CLOCK", "MEM_CLOCK",
		"FB_FREE", "FB_USED", "MEM_COPY_UTIL", "ENC_UTIL", "DEC_UTIL",
	} {
		fmt.Fprintf(&page, "# TYPE DCGM_FI_DEV_%s gauge\n", field)
		for gpu := range 8 {
			fmt.Fprintf(&page, "DCGM_FI_DEV_%s{gpu=\"%d\",pod=\"worker-%d\",namespace=\"default\"} 42\n", field, gpu, gpu)
		}
	}
	body := page.String()
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, body)
	}))
	b.Cleanup(srv.Close)
	src, err := NewHTTPDCGMDataSource("http", "/metrics", 0, "dcgm")
	require.NoError(b, err)
	ep := fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{MetricsHost: srv.Listener.Addr().String()}, nil)
	poll := func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := src.Poll(b.Context(), ep); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("full", poll)
	require.NoError(b, src.AppendExtractor(extdcgm.NewDCGMExtractor()))
	b.Run("filtered", poll)
}

// Default ("auto") sharing, parity with metrics: 8 ranks behind one DCGM
// URL fetch once per scrape slot (3 GETs over 3 slots, was 24), while the
// "" / "0s" escape keeps every rank fetching (24). Polls carry the
// runtime's ScrapeSlot, so counts are exact, not timed. Only "port" is
// overridden from the defaults, to reach the counting server.
func TestDCGMDataSourceFactory_AutoSharedScrapeCounts(t *testing.T) {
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
		_, _ = io.WriteString(w, "# TYPE DCGM_FI_DEV_GPU_UTIL gauge\n"+
			"DCGM_FI_DEV_GPU_UTIL{pod=\"a\"} 1\nDCGM_FI_DEV_GPU_UTIL{pod=\"b\"} 2\n")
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
				NodeAddress:  host,
				RankIndex:    i,
				RankByHeader: true,
			}
		}
		return metas
	}
	pollSlots := func(src *http.HTTPDataSource[metrics.PrometheusMetricMap], metas []*fwkdl.EndpointMetadata, slots int) int32 {
		t.Helper()
		before := hits.Load()
		for slot := range slots {
			for _, meta := range metas {
				ctx := fwkdl.WithScrapeSlot(t.Context(), fwkdl.ScrapeSlot{
					Index: int64(slot), End: time.Now().Add(time.Hour), Metadata: meta,
				})
				got, err := src.Poll(ctx, fwkdl.NewEndpoint(meta, nil))
				require.NoError(t, err)
				// The shared payload reaches every rank intact (both pods'
				// series); per-pod filtering is the extractor's, unchanged.
				require.Len(t, got["DCGM_FI_DEV_GPU_UTIL"].GetMetric(), 2)
			}
		}
		return hits.Load() - before
	}
	mk := func(params string) *http.HTTPDataSource[metrics.PrometheusMetricMap] {
		t.Helper()
		p, err := DCGMDataSourceFactory("counts", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		require.NoError(t, err, params)
		return p.(*http.HTTPDataSource[metrics.PrometheusMetricMap])
	}
	withPort := func(extra string) string {
		if extra == "" {
			return `{"port":` + port + `}`
		}
		return `{"port":` + port + `,` + extra + `}`
	}

	metas8 := ranks(host, 8)
	def := mk(withPort(""))
	_, ok := def.ScrapeHost(metas8[0])
	assert.True(t, ok, "default source must report its scrape host so the runtime polls ranks together")
	assert.Equal(t, int32(3), pollSlots(def, metas8, 3), "default: 8 ranks x 3 slots share one fetch per slot")
	assert.Equal(t, int32(3), pollSlots(mk(withPort(`"sharedScrapeTTL":"auto"`)), metas8, 3), "explicit auto")
	assert.Equal(t, int32(3), pollSlots(mk(withPort(`"interval":"200ms"`)), metas8, 3), "interval only: default still auto")
	assert.Equal(t, int32(3), pollSlots(mk(withPort(`"sharedScrapeTTL":null`)), metas8, 3),
		"JSON null leaves the auto default in place")
	zero := mk(withPort(`"sharedScrapeTTL":"0"`))
	_, ok = zero.ScrapeHost(metas8[0])
	assert.False(t, ok, `"0" disables sharing like "0s"`)
	assert.Equal(t, int32(24), pollSlots(zero, metas8, 3), `"0" restores per-rank fetches`)
	for _, escape := range []string{`"sharedScrapeTTL":"0s"`, `"sharedScrapeTTL":""`} {
		src := mk(withPort(escape))
		_, ok := src.ScrapeHost(metas8[0])
		assert.False(t, ok, escape)
		assert.Equal(t, int32(24), pollSlots(src, metas8, 3), escape+": escape restores per-rank fetches")
	}
	assert.Equal(t, int32(1), pollSlots(mk(withPort(`"interval":"20s","sharedScrapeTTL":"10s"`)), metas8, 3),
		"explicit TTL honoured, not upgraded to auto (auto would fetch once per slot)")
	assert.Equal(t, int32(3), pollSlots(mk(withPort("")), metas8[:1], 3), "lone rank fetches per slot, as without sharing")
	twoHosts := append(ranks("127.0.0.1", 4), ranks("127.0.0.2", 4)...)
	assert.Equal(t, int32(6), pollSlots(mk(withPort("")), twoHosts, 3), "two hosts x 4 ranks: one fetch per host per slot")

	// A failed shared scrape is one GET and a failed poll for every
	// endpoint; the next slot fetches again and recovers.
	failSrc := mk(withPort(""))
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
	assert.Equal(t, 8, errs, "failed shared scrape fails every endpoint on the URL")
	fail.Store(false)
	got, errs = pollSlotErrs(101)
	assert.Equal(t, int32(1), got, "recovery slot fetches once")
	assert.Zero(t, errs, "every endpoint recovers in the next slot")

	// useNodeAddress: pods on one node resolve to the same node URL and
	// share it, whatever their pod addresses are.
	nodePods := ranks("127.0.0.1", 8)
	for i, meta := range nodePods {
		meta.Address = fmt.Sprintf("10.0.0.%d", i+1)
	}
	assert.Equal(t, int32(3), pollSlots(mk(withPort(`"useNodeAddress":true`)), nodePods, 3),
		"useNodeAddress: 8 pods on one node share one fetch per slot")
}

// BenchmarkDCGMAutoSharedScrape is the DCGM twin of
// BenchmarkModelsAutoSharedScrape: 8 ranks, one URL, counting server with a
// fixed 5ms handler delay, concurrent polls. GETs/op is the claim (auto 1,
// escape0s 8, loneRank 1, twoHosts 2); wall time is expected ~flat.
func BenchmarkDCGMAutoSharedScrape(b *testing.B) {
	var hits atomic.Int32
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(b, err)
	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		hits.Add(1)
		time.Sleep(5 * time.Millisecond)
		_, _ = io.WriteString(w, "# TYPE DCGM_FI_DEV_GPU_UTIL gauge\nDCGM_FI_DEV_GPU_UTIL{pod=\"a\"} 1\n")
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
				NodeAddress:  host,
				RankIndex:    i,
				RankByHeader: true,
			}
		}
		return metas
	}
	mk := func(extra string) *http.HTTPDataSource[metrics.PrometheusMetricMap] {
		params := `{"port":` + port + `}`
		if extra != "" {
			params = `{"port":` + port + `,` + extra + `}`
		}
		p, err := DCGMDataSourceFactory("bench", fwkplugin.StrictDecoder(json.RawMessage(params)), nil)
		require.NoError(b, err, params)
		return p.(*http.HTTPDataSource[metrics.PrometheusMetricMap])
	}
	metas8 := ranks("127.0.0.1", 8)
	twoHosts := append(ranks("127.0.0.1", 4), ranks("127.0.0.2", 4)...)
	rows := []struct {
		name   string
		src    *http.HTTPDataSource[metrics.PrometheusMetricMap]
		metas  []*fwkdl.EndpointMetadata
		slot   bool
		expect int32
	}{
		{"auto", mk(""), metas8, true, 1},
		{"escape0s", mk(`"sharedScrapeTTL":"0s"`), metas8, true, 8},
		{"loneRank", mk(""), metas8[:1], false, 1},
		{"twoHosts", mk(""), twoHosts, true, 2},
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

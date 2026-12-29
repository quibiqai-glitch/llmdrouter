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

package http

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/llm-d/llm-d-router/internal/tlsprofile"
	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

var ErrExtractorTypeMismatch = errors.New("extractor type mismatch")

// defaultStepTimeout bounds each Poll and each Extract independently so a slow
// extractor cannot starve sibling extractors of their tick budget.
const defaultStepTimeout = time.Second

// filterFallbackReprobeInterval is how long a base scrape URL stays on
// unfiltered fallback after returning an empty 200 payload for a filtered
// query, before re-probing with extra query parameters.
const filterFallbackReprobeInterval = 5 * time.Minute

// authFailureLogInterval bounds the log of polls rejected with 401 or 403 to
// one line per interval per source. The poll error counter carries the
// per-poll signal.
const authFailureLogInterval = time.Minute

// HTTPDataSource is a typed polling dispatcher. T is the data type the source
// produces; bound extractors must implement Extractor[PollInput[T]].
type HTTPDataSource[T any] struct {
	typedName fwkplugin.TypedName
	scheme    string
	path      string
	rawPath   string
	// rawQuery is the query string of the configured path, if any.
	rawQuery   string
	pathsLabel string
	merge      func(parts []any, paths []string) any
	// portOverride, when non-zero, replaces the port in the endpoint's
	// MetricsHost with this value. This allows a source to target a
	// different port on the same pod (e.g. DCGM Exporter on :9400)
	// without changing the endpoint metadata set by the discovery layer.
	portOverride int
	// useNodeAddress, when true, scrapes NodeAddress:portOverride instead
	// of the pod IP. Used for node-level exporters (e.g. DCGM DaemonSet).
	useNodeAddress bool
	// useInferenceEndpoint, when true and portOverride is zero, targets the
	// endpoint's inference address (Address:Port) instead of its MetricsHost.
	// Used by sources that probe the model server itself (e.g. health).
	useInferenceEndpoint bool
	// interval is the desired scrape period; zero means every base tick.
	interval time.Duration
	// onExtractor, when set, observes each extractor bound to the source.
	onExtractor func(fwkplugin.Plugin)
	// rawQueryProvider, when set, returns the pre-encoded extra query string
	// appended to an endpoint's scraped URLs (for example Prometheus ?name[]=... filters).
	rawQueryProvider func(*fwkdl.EndpointMetadata) string
	// retryUnfilteredOnEmpty, when set alongside rawQueryProvider, retries a
	// filtered scrape once without extra query parameters if it reports the
	// endpoint's parsed response as incomplete (e.g. legacy multiprocess Prometheus
	// endpoints that return an empty 200 body for ?name[]=) and memoizes the
	// fallback per base scrape URL for filterFallbackReprobeInterval so subsequent
	// ticks do not double-fetch. It returns how many required families the response
	// holds and whether it holds all of them.
	retryUnfilteredOnEmpty func(*fwkdl.EndpointMetadata, any) (int, bool)
	// filterIgnoredParser, when set, replaces parser for filtered requests and wraps the
	// result in ignoredFilterResult (see WithFilterIgnoredParser).
	filterIgnoredParser   func(io.Reader) (any, error)
	filterFallbackMu      sync.RWMutex
	filterFallbackUntil   map[string]time.Time
	filterFallbackSweepAt time.Time

	client Client
	// parser converts the response body to T. MUST NOT return (zero, nil) for nilable T;
	// the dispatcher does not validate.
	parser func(io.Reader) (T, error)

	mu   sync.RWMutex
	exts []fwkdl.PollingExtractor[T]
	// sharers are those of exts that share their scrapes with other EPP replicas.
	sharers []fwkdl.ScrapeSharer

	// certWatcher, when set, watches the mTLS client certificate so pooled
	// connections are dropped when it rotates. Start runs it. Loading the
	// leaf and roots per handshake is the TLS profile's job.
	certWatcher *certwatcher.CertWatcher
	startOnce   sync.Once

	// shared, when set, lets endpoints that resolve to the same URL share one
	// fetch per TTL (see WithSharedScrape) or per scrape slot (see
	// WithAutoSharedScrape).
	shared *sharedScrape

	authFailureLog rate.Sometimes
}

// TLSOptions configures the https transport. The zero value verifies the target
// against the system CA pool with no client certificate.
//
// SkipVerify is an operator opt-in for environments where the target presents a
// certificate the operator trusts by other means (a private CA, a known
// self-signed peer in dev/test). Enabling it asserts that the operator has
// independently verified the target identity; do not use SkipVerify to talk to
// endpoints whose certificate cannot be authenticated out of band.
type TLSOptions struct {
	// SkipVerify disables verification of the target's server certificate
	// when CACertPath is empty. See the TLSOptions doc for the threat model
	// this assumes.
	SkipVerify bool
	// CACertPath is a PEM CA bundle used to verify the target instead of the
	// system pool. Setting it enables verification even when SkipVerify is set.
	// Must be an absolute path.
	CACertPath string
	// ClientCertPath and ClientKeyPath present a client certificate for mTLS.
	// Both must be set together. Paths must be absolute.
	ClientCertPath string
	ClientKeyPath  string
	// ServerName, when set, is the name verified on the target's
	// certificate instead of the dial address (targets are pod IPs,
	// certificates carry DNS or SPIFFE names). Combined with SkipVerify
	// (and no CACertPath) it is allowed and SNI-only: sent in the
	// ClientHello, never verified.
	ServerName string
	// AllowedURIPrefixes, when non-empty, additionally requires the
	// target leaf to carry a URI SAN with one of these prefixes
	// (boundary-aware, e.g. "spiffe://cluster.local/ns/llm-d/sa/model"
	// does not authorize ".../sa/model-evil"). With ServerName empty the
	// DNS check is skipped and the URI identity alone authorizes.
	AllowedURIPrefixes []string
}

// Option configures optional behaviour on an HTTPDataSource.
type Option func(*options)

type options struct {
	portOverride           int
	useNodeAddress         bool
	useInferenceEndpoint   bool
	interval               time.Duration
	proxyURL               *url.URL
	onExtractor            func(fwkplugin.Plugin)
	rawQueryProvider       func(*fwkdl.EndpointMetadata) string
	retryUnfilteredOnEmpty func(*fwkdl.EndpointMetadata, any) (int, bool)
	filterIgnoredParser    func(io.Reader) (any, error)
	pathsLabel             string
	merge                  func(parts []any, paths []string) any
	sharedScrapeTTL        time.Duration
	autoSharedScrape       bool
	authorization          string
}

// WithPortOverride makes the source scrape podIP:port instead of the
// endpoint's MetricsHost. Use this when a sidecar (e.g. DCGM Exporter)
// listens on a different port than the inference server.
func WithPortOverride(port int) Option {
	return func(o *options) { o.portOverride = port }
}

// WithUseNodeAddress makes the source scrape nodeIP:portOverride instead
// of podIP:portOverride. Requires a non-zero portOverride and a non-empty
// NodeAddress on the endpoint metadata.
func WithUseNodeAddress() Option {
	return func(o *options) { o.useNodeAddress = true }
}

// WithUseInferenceEndpoint makes the source target the endpoint's inference
// address (Address:Port) instead of its MetricsHost when no port override is
// set. MetricsHost is used when the endpoint has no address or port. Use this
// for sources that probe the model server rather than its metrics, which some
// discovery modes serve elsewhere (e.g. multicluster-file-discovery).
func WithUseInferenceEndpoint() Option {
	return func(o *options) { o.useInferenceEndpoint = true }
}

// WithInterval sets the desired scrape period for this source. The datalayer
// runtime converts it to base-tick multiples at configure time. Zero means
// every base tick (the default).
func WithInterval(d time.Duration) Option {
	return func(o *options) { o.interval = d }
}

// WithProxyURL sends the source's requests through the HTTP proxy at proxyURL
// instead of dialing the endpoint. The request still names the endpoint, so a
// proxy such as a sidecar that adds mTLS can forward it. Other sources keep
// dialing directly.
func WithProxyURL(proxyURL *url.URL) Option {
	return func(o *options) { o.proxyURL = proxyURL }
}

// WithAuthorization sends value as the Authorization header of every request,
// for example "Bearer <token>" for a model server started with --api-key. An
// empty value sends no header.
func WithAuthorization(value string) Option {
	return func(o *options) { o.authorization = value }
}

// ParseProxyURLOption parses a proxy URL from plugin parameters and returns a
// WithProxyURL Option. An empty string returns a no-op Option so callers can
// always append the result.
func ParseProxyURLOption(raw string) (Option, error) {
	if raw == "" {
		return func(*options) {}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid proxy URL %q: must be http:// or https:// with a host", raw)
	}
	return WithProxyURL(u), nil
}

// WithExtractorObserver calls fn with each extractor bound to the source, so a source can
// adapt its parser to what the extractors read. fn runs under the source's lock.
func WithExtractorObserver(fn func(fwkplugin.Plugin)) Option {
	return func(o *options) { o.onExtractor = fn }
}

// WithRawQueryProvider attaches a function returning, from an endpoint's metadata, a
// pre-encoded extra query string (without leading '?') to append to its scraped URLs
// while preserving any existing path query string verbatim. Returning "" leaves the URL
// unchanged.
func WithRawQueryProvider(fn func(*fwkdl.EndpointMetadata) string) Option {
	return func(o *options) { o.rawQueryProvider = fn }
}

// WithRetryUnfilteredOnEmpty retries a filtered scrape once without the extra query
// string when required reports that the parsed payload lacks a family the endpoint
// needs. required returns how many of the endpoint's required families the payload
// holds and whether it holds all of them. Poll keeps the unfiltered answer and memoizes
// the fallback unless it holds fewer required families than the filtered one.
// A filtered request rejected with HTTP 400, 413, 414 or 431 is also retried once
// unfiltered and memoized.
func WithRetryUnfilteredOnEmpty(required func(*fwkdl.EndpointMetadata, any) (found int, complete bool)) Option {
	return func(o *options) { o.retryUnfilteredOnEmpty = required }
}

// WithFilterIgnoredParser replaces the source's parser with parse, which also reports
// whether the server ignored the extra query and sent the full response. With
// WithRetryUnfilteredOnEmpty set, Poll keeps such a response instead of fetching it
// again unfiltered, and memoizes the fallback per base scrape URL.
func WithFilterIgnoredParser(parse func(io.Reader) (any, bool, error)) Option {
	if parse == nil {
		return func(o *options) { o.filterIgnoredParser = nil }
	}
	// The flag travels with the result so endpoints sharing a scrape all see it. Only an
	// ignored filter is boxed; Poll reads an unwrapped result as honored.
	wrapped := func(r io.Reader) (any, error) {
		res, ignored, err := parse(r)
		if err != nil || !ignored {
			return res, err
		}
		return ignoredFilterResult{res: res, ignored: true}, nil
	}
	return func(o *options) { o.filterIgnoredParser = wrapped }
}

// WithEndpointPaths scrapes the comma-separated paths in an endpoint's label instead of path, merging the payloads.
// merge gets each payload with the path it came from.
func WithEndpointPaths(label string, merge func(parts []any, paths []string) any) Option {
	return func(o *options) {
		o.pathsLabel = label
		o.merge = merge
	}
}

// ParseIntervalOption parses a duration string from plugin parameters and
// returns a WithInterval Option. An empty string returns a no-op Option
// so callers can always append the result.
func ParseIntervalOption(raw string) (Option, error) {
	if raw == "" {
		return func(*options) {}, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid interval %q: %w", raw, err)
	}
	return WithInterval(d), nil
}

// WithSharedScrape lets the source's endpoints that resolve to the same URL
// share one fetch: a result is reused by any endpoint that polls the same URL
// within ttl, and concurrent requests for it are coalesced. Use it when one
// model server is split into several endpoints behind one address, such as one
// endpoint per data-parallel rank, so the server is fetched once per ttl rather
// than once per endpoint. The source must set an explicit interval, and ttl
// must be shorter than it, or an endpoint would reuse its own previous result.
// Extractors bound to the source, and a WithEndpointPaths merge function, must
// treat the payloads as read-only: the cache holds each path's payload before
// merge. Zero disables sharing.
func WithSharedScrape(ttl time.Duration) Option {
	return func(o *options) { o.sharedScrapeTTL = ttl }
}

// WithAutoSharedScrape is WithSharedScrape without a TTL to choose: the runtime
// polls the endpoints of one host and port together, once per interval, and
// those that resolve to the same URL share that interval's fetch. An endpoint's
// first poll, the first after its address changed, and one after a poll that
// overran the interval can fetch again. It needs no explicit interval. It takes
// precedence over WithSharedScrape.
func WithAutoSharedScrape() Option {
	return func(o *options) { o.autoSharedScrape = true }
}

// ParseSharedScrapeOption parses a duration string from plugin parameters and
// returns a WithSharedScrape Option. An empty string returns a no-op Option so
// callers can always append the result.
func ParseSharedScrapeOption(raw string) (Option, error) {
	if raw == "" {
		return func(*options) {}, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid sharedScrapeTTL %q: %w", raw, err)
	}
	return WithSharedScrape(d), nil
}

// NewHTTPDataSource constructs a typed polling dispatcher. For https, tlsOpts configures
// server verification (CACertPath) and optional mTLS (ClientCertPath/ClientKeyPath).
func NewHTTPDataSource[T any](scheme, path string, tlsOpts TLSOptions,
	pluginType, pluginName string, parser func(io.Reader) (T, error),
	opts ...Option) (*HTTPDataSource[T], error) {
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme: %s", scheme)
	}
	if scheme == "http" && (tlsOpts.ServerName != "" || len(tlsOpts.AllowedURIPrefixes) > 0) {
		// Identity fields are new in this slice; silently dropping them
		// on http would leave the operator believing identity is
		// enforced when no TLS handshake ever runs.
		return nil, errors.New("serverName/allowedURIPrefixes require https scheme; identity fields would be silently ignored on http")
	}
	if tlsOpts.CACertPath != "" && !filepath.IsAbs(tlsOpts.CACertPath) {
		return nil, fmt.Errorf("CACertPath must be an absolute filesystem path: %q", tlsOpts.CACertPath)
	}
	if tlsOpts.ClientCertPath != "" && !filepath.IsAbs(tlsOpts.ClientCertPath) {
		return nil, fmt.Errorf("ClientCertPath must be an absolute filesystem path: %q", tlsOpts.ClientCertPath)
	}
	if tlsOpts.ClientKeyPath != "" && !filepath.IsAbs(tlsOpts.ClientKeyPath) {
		return nil, fmt.Errorf("ClientKeyPath must be an absolute filesystem path: %q", tlsOpts.ClientKeyPath)
	}

	var cfg options
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.useNodeAddress && cfg.portOverride == 0 {
		return nil, errors.New("WithUseNodeAddress requires a non-zero WithPortOverride")
	}
	if cfg.interval < 0 {
		return nil, fmt.Errorf("interval must be non-negative, got %s", cfg.interval)
	}
	if cfg.sharedScrapeTTL < 0 {
		return nil, fmt.Errorf("sharedScrapeTTL must be non-negative, got %s", cfg.sharedScrapeTTL)
	}
	if cfg.sharedScrapeTTL > 0 && !cfg.autoSharedScrape {
		// Without an explicit interval the source runs every base tick (as
		// short as 50ms), so a longer ttl would silently stretch each
		// endpoint's refresh period to the ttl.
		if cfg.interval == 0 {
			return nil, fmt.Errorf("sharedScrapeTTL %s requires an explicit interval", cfg.sharedScrapeTTL)
		}
		if cfg.sharedScrapeTTL >= cfg.interval {
			return nil, fmt.Errorf("sharedScrapeTTL %s must be shorter than interval %s", cfg.sharedScrapeTTL, cfg.interval)
		}
	}
	target, err := parsePath(path)
	if err != nil {
		return nil, err
	}
	if cfg.pathsLabel != "" && cfg.merge == nil {
		return nil, errors.New("WithEndpointPaths requires a merge function")
	}

	cl := &client{
		Client: http.Client{
			Timeout:   timeout,
			Transport: baseTransport,
			// A scraped endpoint picks the redirect target, so following one would let
			// a pod point the scrape at any address the EPP can reach.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		authorization: cfg.authorization,
	}
	var watcher *certwatcher.CertWatcher
	if scheme == "https" || cfg.proxyURL != nil {
		// baseTransport is shared by every source; a source that changes it gets a copy.
		transport := baseTransport.Clone()
		if cfg.proxyURL != nil {
			transport.Proxy = http.ProxyURL(cfg.proxyURL)
		}
		cl.Transport = transport
		if scheme == "https" {
			// TLSTransport builds TLS from the shared profile, so
			// this datasource and the router backend use the same
			// construction.
			rt, cw, err := TLSTransport(transport, tlsOpts)
			if err != nil {
				return nil, err
			}
			cl.Transport = rt
			watcher = cw
			if tlsOpts.SkipVerify && tlsOpts.CACertPath == "" {
				log.Log.Info("insecureSkipVerify: target certificate is not verified",
					"source", pluginType+"/"+pluginName)
			}
		}
	}
	shared := newSharedScrapeOrNil(cfg.sharedScrapeTTL)
	if cfg.autoSharedScrape {
		shared = newSharedScrape(0)
	}
	return &HTTPDataSource[T]{
		typedName:              fwkplugin.TypedName{Type: pluginType, Name: pluginName},
		scheme:                 scheme,
		path:                   target.Path,
		rawPath:                target.RawPath,
		rawQuery:               target.RawQuery,
		portOverride:           cfg.portOverride,
		useNodeAddress:         cfg.useNodeAddress,
		useInferenceEndpoint:   cfg.useInferenceEndpoint,
		interval:               cfg.interval,
		onExtractor:            cfg.onExtractor,
		rawQueryProvider:       cfg.rawQueryProvider,
		retryUnfilteredOnEmpty: cfg.retryUnfilteredOnEmpty,
		filterIgnoredParser:    cfg.filterIgnoredParser,
		client:                 cl,
		parser:                 parser,
		certWatcher:            watcher,
		pathsLabel:             cfg.pathsLabel,
		merge:                  cfg.merge,
		shared:                 shared,
		authFailureLog:         rate.Sometimes{Interval: authFailureLogInterval},
	}, nil
}

func newSharedScrapeOrNil(ttl time.Duration) *sharedScrape {
	if ttl <= 0 {
		return nil
	}
	return newSharedScrape(ttl)
}

func (s *HTTPDataSource[T]) endpointPaths(meta *fwkdl.EndpointMetadata) ([]*url.URL, error) {
	if s.pathsLabel == "" || meta == nil || meta.Labels[s.pathsLabel] == "" {
		return []*url.URL{nil}, nil
	}
	var paths []*url.URL
	seen := map[string]bool{}
	for _, p := range strings.Split(meta.Labels[s.pathsLabel], ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		u, err := parsePath(p)
		if err != nil {
			return nil, fmt.Errorf("endpoint label %s: %w", s.pathsLabel, err)
		}
		// The request drops an empty query ("/metrics?"), so the pool name does too, and
		// entries that send the same request are one pool.
		u.ForceQuery = false
		if seen[u.String()] {
			continue
		}
		seen[u.String()] = true
		paths = append(paths, u)
	}
	if len(paths) == 0 {
		return []*url.URL{nil}, nil
	}
	return paths, nil
}

func parsePath(path string) (*url.URL, error) {
	target, err := url.Parse(path)
	if err == nil {
		_, err = url.ParseQuery(target.RawQuery)
	}
	if err != nil {
		return nil, fmt.Errorf("invalid path %q: %w", path, err)
	}
	if target.Scheme != "" || target.Opaque != "" || target.User != nil || target.Host != "" || target.Fragment != "" {
		return nil, fmt.Errorf("invalid path %q: must be a URL path with optional query string", path)
	}
	return target, nil
}

// TLSTransport sets the TLS client config of t from opts, building it
// from the shared TLS profile (internal/tlsprofile) via tlsClientConfig:
// rotating CA roots re-verified per handshake, optional URI-prefix
// identity, and a rotating mTLS leaf. NewHTTPDataSource and the
// router backend both call it. t must be
// fully configured before the call: when a client certificate or a CA
// bundle is set, the returned transport sends requests through t and
// re-clones it when the leaf or bundle rotates, so pooled connections
// handshaken under the previous leaf or roots are dropped. It also
// returns the watcher that serves the certificate; rotations on disk
// are read only while its Start runs. The caller's DialContext and
// TLSHandshakeTimeout are preserved. NextProtos is set to h2/http1.1
// only when t.ForceAttemptHTTP2 is set (cmd/router's gRPC backend):
// offering h2 on a transport that cannot speak it would break the
// datasource scrape path, which leaves ALPN unset.
func TLSTransport(t *http.Transport, opts TLSOptions) (http.RoundTripper, *certwatcher.CertWatcher, error) {
	tlsCfg, cw, err := tlsClientConfig(opts)
	if err != nil {
		return nil, nil, err
	}
	if t.ForceAttemptHTTP2 && len(tlsCfg.NextProtos) == 0 {
		tlsCfg.NextProtos = []string{"h2", "http/1.1"}
	}
	t.TLSClientConfig = tlsCfg
	// Inject the dial host as verification name so a verified dial of
	// a pod IP checks the IP SAN;
	// crypto/tls alone reports no ServerName for IP literals.
	// DialTLSContext serves non-proxied requests only (net/http
	// semantics): a proxied request to a verified IP target with no
	// ServerName fails closed, never open.
	dial := t.DialContext
	if dial == nil {
		dial = baseDialer.DialContext
	}
	handshakeTimeout := t.TLSHandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = tlsHandshakeTimeout
	}
	t.DialTLSContext = tlsprofile.DialTLSContext(tlsCfg, dial, handshakeTimeout)
	if cw == nil && opts.CACertPath == "" {
		return t, nil, nil
	}
	// Drop pooled connections when the leaf (watcher) or the CA bundle
	// (stamp check in RoundTrip) rotates: per-handshake profile
	// loading alone cannot evict a keep-alive connection handshaken
	// under the previous leaf or roots.
	rt := &rotatingTransport{caPath: opts.CACertPath}
	rt.caStamp = stampFile(opts.CACertPath)
	rt.current.Store(t)
	if cw != nil {
		cw.RegisterCallback(func(tls.Certificate) { rt.rotate() })
	}
	return rt, cw, nil
}

// rotatingTransport delegates to a transport that is replaced whenever the client
// certificate or the CA bundle rotates, so keep-alive connections handshaken
// under the previous leaf or roots are not reused. Connections in flight at
// rotation finish on the old transport and are then reaped by its idle timeout.
// Leaf rotation arrives via the cert watcher callback; CA rotation is detected
// by stat-ing caPath before each request (the watcher cannot watch a bundle).
type rotatingTransport struct {
	mu      sync.Mutex // serializes rotate and the CA stamp
	current atomic.Pointer[http.Transport]
	caPath  string
	caStamp fileStamp
}

type fileStamp struct {
	size    int64
	modNano int64
	ok      bool
}

func stampFile(path string) fileStamp {
	if path == "" {
		return fileStamp{}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{size: fi.Size(), modNano: fi.ModTime().UnixNano(), ok: true}
}

func (t *rotatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.caPath != "" {
		stamp := stampFile(t.caPath)
		t.mu.Lock()
		if stamp != t.caStamp {
			t.caStamp = stamp
			t.rotateLocked()
		}
		t.mu.Unlock()
	}
	return t.current.Load().RoundTrip(req)
}

func (t *rotatingTransport) rotate() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rotateLocked()
}

func (t *rotatingTransport) rotateLocked() {
	old := t.current.Load()
	t.current.Store(old.Clone())
	old.CloseIdleConnections()
}

// Start runs the client certificate watcher, if any, until ctx is done. It does
// not block, and calls after the first are no-ops.
func (s *HTTPDataSource[T]) Start(ctx context.Context) error {
	if s.certWatcher == nil {
		return nil
	}
	s.startOnce.Do(func() {
		go func() {
			if err := s.certWatcher.Start(ctx); err != nil {
				log.FromContext(ctx).Error(err, "client certificate watcher stopped", "source", s.typedName)
			}
		}()
	})
	return nil
}

var (
	ErrReadCACert     = errors.New("reading CA cert")
	ErrNoValidCACerts = errors.New("no valid CA certs")
	ErrLoadClientCert = errors.New("loading client cert")
)

// caCertPool loads a PEM CA bundle for TLS verification.
// Callers must validate that path is an absolute filesystem path (NewHTTPDataSource
// enforces this on TLSOptions.CACertPath).
func caCertPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path) //#nosec -- path is operator-configured and validated as absolute in NewHTTPDataSource
	if err != nil {
		return nil, fmt.Errorf("%w %s: %w", ErrReadCACert, path, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%w in %s", ErrNoValidCACerts, path)
	}
	return pool, nil
}

// tlsClientConfig builds the dialer tls.Config from the shared TLS profile
// (internal/tlsprofile): server verification via CACertPath (rotating roots),
// the system pool (zero value), or explicit SkipVerify with no CA; plus a
// rotating mTLS client certificate when the pair is set. Setting CACertPath
// enables verification even when SkipVerify is set. With neither ServerName
// nor AllowedURIPrefixes, verification uses the dial hostname, as before.
// The returned watcher only evicts pooled connections on leaf rotation; the
// profile loads leaf and roots per handshake.
func tlsClientConfig(opts TLSOptions) (*tls.Config, *certwatcher.CertWatcher, error) {
	if (opts.ClientCertPath == "") != (opts.ClientKeyPath == "") {
		return nil, nil, fmt.Errorf("%w: clientCertPath and clientKeyPath must be set together", ErrLoadClientCert)
	}
	if opts.CACertPath != "" {
		// Eager validation keeps the legacy error identity; the profile
		// re-reads the bundle per handshake so rotation lands.
		if _, err := caCertPool(opts.CACertPath); err != nil {
			return nil, nil, err
		}
	}
	src := tlsprofile.Source{
		CertFile:           opts.ClientCertPath,
		KeyFile:            opts.ClientKeyPath,
		CAFile:             opts.CACertPath,
		ServerName:         opts.ServerName,
		AllowedURIPrefixes: opts.AllowedURIPrefixes,
		SystemRoots:        opts.CACertPath == "" && !opts.SkipVerify,
		InsecureSkipVerify: opts.SkipVerify && opts.CACertPath == "",
	}
	cfg, err := src.ClientConfig()
	if err != nil {
		switch {
		case errors.Is(err, tlsprofile.ErrReadCA):
			return nil, nil, fmt.Errorf("%w %s: %w", ErrReadCACert, opts.CACertPath, err)
		case errors.Is(err, tlsprofile.ErrNoValidCA):
			return nil, nil, fmt.Errorf("%w in %s: %w", ErrNoValidCACerts, opts.CACertPath, err)
		case errors.Is(err, tlsprofile.ErrLoadLeaf):
			return nil, nil, fmt.Errorf("%w: %w", ErrLoadClientCert, err)
		default:
			return nil, nil, err
		}
	}
	if opts.ClientCertPath == "" {
		return cfg, nil, nil
	}
	cw, err := certwatcher.New(opts.ClientCertPath, opts.ClientKeyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrLoadClientCert, err)
	}
	return cfg, cw, nil
}

func (s *HTTPDataSource[T]) TypedName() fwkplugin.TypedName { return s.typedName }
func (s *HTTPDataSource[T]) Interval() time.Duration        { return s.interval }

var _ fwkdl.ScrapeHostProvider = (*HTTPDataSource[any])(nil)

// ScrapeHost returns the host and port the source scrapes for meta. ok is false
// unless the source was built with WithAutoSharedScrape and has no TTL.
func (s *HTTPDataSource[T]) ScrapeHost(meta *fwkdl.EndpointMetadata) (host string, ok bool) {
	if s.shared == nil || s.shared.ttl > 0 {
		return "", false
	}
	return s.getEndpoint(meta).Host, true
}

// Poll fetches and parses one tick. Exposed for tests; runtime uses Dispatch.
func (s *HTTPDataSource[T]) Poll(ctx context.Context, ep fwkdl.Endpoint) (T, error) {
	data, _, err := s.poll(ctx, ep)
	return data, err
}

// poll is Poll that also returns when a shared scrape (sharedScrapeTTL) was
// fetched: the earliest fetch across the endpoint's paths. A cached result
// keeps the time of the fetch that produced it. Zero when nothing is shared.
func (s *HTTPDataSource[T]) poll(ctx context.Context, ep fwkdl.Endpoint) (T, time.Time, error) {
	var zero T
	meta := ep.GetMetadata()
	target := s.getEndpoint(meta)
	paths, err := s.endpointPaths(meta)
	if err != nil {
		return zero, time.Time{}, err
	}
	var extraRawQuery string
	var fallbackNow time.Time
	if s.rawQueryProvider != nil {
		extraRawQuery = s.rawQueryProvider(meta)
		if extraRawQuery != "" && s.retryUnfilteredOnEmpty != nil {
			fallbackNow = time.Now()
		}
	}
	parse := func(r io.Reader) (any, error) { return s.parser(r) }
	var raw any
	var fetched time.Time
	if len(paths) == 1 {
		raw, fetched, err = s.pollPath(ctx, meta, target, paths[0], extraRawQuery, fallbackNow, parse)
	} else {
		results, errs := make([]any, len(paths)), make([]error, len(paths))
		// Only a shared scrape reports fetch times; unshared polls skip the slice.
		var times []time.Time
		if s.shared != nil {
			times = make([]time.Time, len(paths))
		}
		// Capture copies so the single-path poll keeps its query and timestamp on the stack.
		extra, now := extraRawQuery, fallbackNow
		var wg sync.WaitGroup
		for i, p := range paths {
			wg.Go(func() {
				var at time.Time
				results[i], at, errs[i] = s.pollPath(ctx, meta, target, p, extra, now, parse)
				if times != nil {
					times[i] = at
				}
			})
		}
		wg.Wait()
		err = errors.Join(errs...)
		if err == nil {
			names := make([]string, len(paths))
			for i, p := range paths {
				// The escaped path and query: entries that differ only in the query, or in an
				// escaped "?", are separate pools. A URL-safe path without a query keeps its name.
				names[i] = p.String()
			}
			raw = s.merge(results, names)
			if times != nil {
				fetched = slices.MinFunc(times, time.Time.Compare)
			}
		}
	}
	// The client's errors name the URL, not the endpoint, because endpoints
	// that share a scrape also share its error.
	if err != nil {
		return zero, time.Time{}, fmt.Errorf("%s: %w", meta.GetID(), err)
	}
	// Defensive: unreachable with the current Client (parser passthrough); remove with Client[T] refactor.
	typed, ok := raw.(T)
	if !ok {
		return zero, time.Time{}, fmt.Errorf("HTTPDataSource %s: parser returned %T, expected %T", s.typedName, raw, zero)
	}
	return typed, fetched, nil
}

func (s *HTTPDataSource[T]) pollPath(ctx context.Context, meta *fwkdl.EndpointMetadata, target, p *url.URL,
	extraRawQuery string, fallbackNow time.Time, parse func(io.Reader) (any, error)) (any, time.Time, error) {
	u := *target
	if p != nil {
		u.Path, u.RawPath, u.RawQuery = p.Path, p.RawPath, p.RawQuery
	}
	var baseURLKey string
	origRawQuery := u.RawQuery
	applyFilter := extraRawQuery != ""
	if applyFilter && s.retryUnfilteredOnEmpty != nil {
		baseURLKey = u.String()
		if s.isFilterFallbackActive(baseURLKey, fallbackNow) {
			applyFilter = false
		}
	}
	if applyFilter {
		u.RawQuery = appendRawQuery(origRawQuery, extraRawQuery)
	}
	// fetch reports the fetch time of a shared scrape; zero when nothing is shared.
	fetch := func(reqURL url.URL, filtered bool) (any, bool, time.Time, error) {
		reqCopy := reqURL
		parseFn := parse
		// Only a filtered fetch with the retry check set reads the flag; others skip the wrapper.
		if filtered && s.retryUnfilteredOnEmpty != nil && s.filterIgnoredParser != nil {
			parseFn = s.filterIgnoredParser
		}
		get := func(ctx context.Context) (any, error) { return s.client.Get(ctx, &reqCopy, meta, parseFn) }
		var res any
		var at time.Time
		var err error
		if s.shared != nil && s.shared.shares(ctx, meta) {
			res, at, err = s.shared.get(ctx, reqCopy.String(), get)
		} else {
			res, err = get(ctx)
		}
		if r, ok := res.(ignoredFilterResult); ok {
			return r.res, r.ignored, at, err
		}
		return res, false, at, err
	}
	res, ignored, at, err := fetch(u, applyFilter)
	var status *statusError
	checked := err == nil && applyFilter && s.retryUnfilteredOnEmpty != nil
	found, complete := 0, true
	if checked {
		found, complete = s.retryUnfilteredOnEmpty(meta, res)
	}
	switch {
	case applyFilter && errors.As(err, &status) && rejectsQuery(status.code) && s.retryUnfilteredOnEmpty != nil:
		// A server or proxy refused the query itself; the unfiltered URL may still work.
		u.RawQuery = origRawQuery
		res, _, at, err = fetch(u, false)
		s.recordFilterFallback(ctx, baseURLKey, time.Now(), "server rejected name[] query")
	case checked && ignored:
		// The server sent the full response, so an unfiltered retry cannot add a family:
		// keep it and skip the filter until the re-probe.
		s.recordFilterFallback(ctx, baseURLKey, time.Now(), "server ignored the filter query")
	case !complete:
		// Endpoint returned an empty or incomplete 200 payload for a filtered query
		// (e.g. multiprocess Prometheus without support_collectors_without_names);
		// fall back to an unfiltered scrape and memoize per base scrape URL.
		u.RawQuery = origRawQuery
		filtered, filteredAt := res, at
		res, _, at, err = fetch(u, false)
		switch {
		case err != nil && ctx.Err() != nil:
			// The poll itself was cancelled or timed out: surface it. The incomplete filtered
			// answer settles the probe whatever the retry did.
			s.recordFilterFallback(ctx, baseURLKey, time.Now(), "filtered scrape empty or incomplete")
		case err != nil && found > 0:
			// The unfiltered scrape failed: keep the usable partial answer and probe again next tick.
			res, at, err = filtered, filteredAt, nil
		case err != nil:
			s.recordFilterFallback(ctx, baseURLKey, time.Now(), "filtered scrape empty or incomplete")
		default:
			if retryFound, retryComplete := s.retryUnfilteredOnEmpty(meta, res); retryComplete || retryFound >= found {
				s.recordFilterFallback(ctx, baseURLKey, time.Now(), "filtered scrape empty or incomplete")
			} else {
				// The full response holds fewer required families than the filtered one.
				res, at = filtered, filteredAt
			}
		}
	}
	if err != nil && p != nil {
		err = fmt.Errorf("%s: %w", p.EscapedPath(), err)
	}
	return res, at, err
}

// Dispatch polls the endpoint and fans the result out to every bound
// extractor. Each step (Poll and each Extract) runs under its own
// defaultStepTimeout so one slow extractor does not starve siblings.
//
// Return contract: a non-nil return indicates a poll-level failure (the
// dispatcher could not produce data). Per-extractor failures are recorded
// in LlmdDataLayerExtractErrorsTotal and do NOT surface as a returned error.
// This keeps the collector's poll/extract counters cleanly separated.
// ErrPollSkipped means that another EPP replica scrapes the endpoint.
func (s *HTTPDataSource[T]) Dispatch(ctx context.Context, ep fwkdl.Endpoint) error {
	s.mu.RLock()
	sharers := s.sharers
	allShare := len(sharers) > 0 && len(sharers) == len(s.exts)
	s.mu.RUnlock()
	if allShare && !s.needsScrape(ep, sharers) {
		return fwkdl.ErrPollSkipped
	}
	pollCtx, cancelPoll := context.WithTimeout(ctx, defaultStepTimeout)
	data, scrapeTime, err := s.poll(pollCtx, ep)
	cancelPoll()
	if err != nil {
		var status *statusError
		if errors.As(err, &status) && (status.code == http.StatusUnauthorized || status.code == http.StatusForbidden) {
			s.authFailureLog.Do(func() {
				log.FromContext(ctx).Error(err, "endpoint rejected the poll with 401 or 403", "source", s.typedName)
			})
		}
		return err
	}
	s.mu.RLock()
	exts := slices.Clone(s.exts)
	s.mu.RUnlock()
	in := fwkdl.PollInput[T]{Payload: data, Endpoint: ep, ScrapeTime: scrapeTime}
	for _, ext := range exts {
		if ctx.Err() != nil {
			return nil
		}
		extCtx, cancelExt := context.WithTimeout(ctx, defaultStepTimeout)
		s.runExtractor(extCtx, ext, in)
		cancelExt()
	}
	return nil
}

// needsScrape reports whether any of the sharers needs this replica to scrape
// the endpoint. Data-parallel ranks behind one port have one URL.
func (s *HTTPDataSource[T]) needsScrape(ep fwkdl.Endpoint, sharers []fwkdl.ScrapeSharer) bool {
	target := s.getEndpoint(ep.GetMetadata()).String()
	for _, sharer := range sharers {
		if sharer.NeedsScrape(ep, target) {
			return true
		}
	}
	return false
}

// runExtractor invokes ext under panic recovery; both failures and panics increment LlmdDataLayerExtractErrorsTotal.
func (s *HTTPDataSource[T]) runExtractor(ctx context.Context, ext fwkdl.PollingExtractor[T], in fwkdl.PollInput[T]) {
	logger := log.FromContext(ctx)
	srcType := s.typedName.Type
	extType := ext.TypedName().Type
	defer func() {
		if r := recover(); r != nil {
			metrics.RecordDataLayerExtractError(srcType, extType)
			logger.Error(fmt.Errorf("%v", r), "extractor panicked",
				"source", s.typedName, "extractor", ext.TypedName(), "stack", string(debug.Stack()))
		}
	}()
	if err := ext.Extract(ctx, in); err != nil {
		metrics.RecordDataLayerExtractError(srcType, extType)
		logger.V(logging.DEBUG).Info("extract failed", "source", s.typedName, "extractor", ext.TypedName(), "err", err)
	}
}

// AppendExtractor binds ext as a typed PollingExtractor[T]. Duplicate-Type detection
// is the caller's responsibility (see runtime.Configure); this is a pure append.
func (s *HTTPDataSource[T]) AppendExtractor(ext fwkplugin.Plugin) error {
	typed, ok := ext.(fwkdl.PollingExtractor[T])
	if !ok {
		return fmt.Errorf("%w: extractor %s: expected %s, got %T",
			ErrExtractorTypeMismatch, ext.TypedName(), reflect.TypeFor[fwkdl.PollingExtractor[T]](), ext)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exts = append(s.exts, typed)
	if sharer, ok := ext.(fwkdl.ScrapeSharer); ok && sharer.SharesScrapes() {
		s.sharers = append(s.sharers, sharer)
	}
	if s.onExtractor != nil {
		s.onExtractor(ext)
	}
	return nil
}

func (s *HTTPDataSource[T]) getEndpoint(ep Addressable) *url.URL {
	host := ep.GetMetricsHost()
	switch {
	case s.portOverride > 0:
		ip := ep.GetIPAddress()
		if s.useNodeAddress {
			if nodeIP := ep.GetNodeAddress(); nodeIP != "" {
				ip = nodeIP
			}
		}
		host = net.JoinHostPort(ip, strconv.Itoa(s.portOverride))
	case s.useInferenceEndpoint && ep.GetIPAddress() != "" && ep.GetPort() != "":
		host = net.JoinHostPort(ep.GetIPAddress(), ep.GetPort())
	}
	return &url.URL{Scheme: s.scheme, Host: host, Path: s.path, RawPath: s.rawPath, RawQuery: s.rawQuery}
}

func appendRawQuery(existing, extra string) string {
	if existing == "" {
		return extra
	}
	return existing + "&" + extra
}

func (s *HTTPDataSource[T]) isFilterFallbackActive(key string, now time.Time) bool {
	if key == "" {
		return false
	}
	s.filterFallbackMu.RLock()
	until, ok := s.filterFallbackUntil[key]
	s.filterFallbackMu.RUnlock()
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	s.filterFallbackMu.Lock()
	if cur, exists := s.filterFallbackUntil[key]; exists && !now.Before(cur) {
		delete(s.filterFallbackUntil, key)
	}
	s.filterFallbackMu.Unlock()
	return false
}

// rejectsQuery reports whether status is how servers and proxies refuse a malformed or
// oversized request line.
func rejectsQuery(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusRequestURITooLong,
		http.StatusRequestHeaderFieldsTooLarge:
		return true
	}
	return false
}

// ignoredFilterResult is a parsed response and whether the server ignored the filter query.
type ignoredFilterResult struct {
	res     any
	ignored bool
}

// redactScrapeURL keeps scheme, host and path: the query and userinfo may carry credentials.
func redactScrapeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

func (s *HTTPDataSource[T]) recordFilterFallback(ctx context.Context, key string, now time.Time, reason string) {
	if key == "" {
		return
	}
	s.filterFallbackMu.Lock()
	if s.filterFallbackUntil == nil {
		s.filterFallbackUntil = make(map[string]time.Time)
	}
	alreadyActive := now.Before(s.filterFallbackUntil[key])
	s.filterFallbackUntil[key] = now.Add(filterFallbackReprobeInterval)
	if !now.Before(s.filterFallbackSweepAt) {
		for k, exp := range s.filterFallbackUntil {
			if !now.Before(exp) {
				delete(s.filterFallbackUntil, k)
			}
		}
		s.filterFallbackSweepAt = now.Add(filterFallbackReprobeInterval)
	}
	s.filterFallbackMu.Unlock()
	if !alreadyActive {
		if v := log.FromContext(ctx).V(logging.DEFAULT); v.Enabled() {
			v.Info("scraping unfiltered", "reason", reason,
				"url", redactScrapeURL(key), "reprobeAfter", filterFallbackReprobeInterval)
		}
	}
}

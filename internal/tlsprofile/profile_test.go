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

package tlsprofile

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePEM(t *testing.T, name string, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A missing file must carry the same sentinel as an invalid one:
// callers match on ErrLoadLeaf/ErrReadCA for the commonest failure.
func TestClientConfigMissingFilesCarrySentinels(t *testing.T) {
	if _, err := (Source{CertFile: "/nope/c.pem", KeyFile: "/nope/k.pem", SystemRoots: true}).ClientConfig(); !errors.Is(err, ErrLoadLeaf) {
		t.Fatalf("missing leaf: got %v, want ErrLoadLeaf", err)
	}
	if _, err := (Source{CAFile: "/nope/ca.pem"}).ClientConfig(); !errors.Is(err, ErrReadCA) {
		t.Fatalf("missing CA: got %v, want ErrReadCA", err)
	}
	if _, err := (Source{CAFile: "/nope/ca.pem"}).DelegatedListener(); !errors.Is(err, ErrReadCA) {
		t.Fatalf("missing delegated CA: got %v, want ErrReadCA", err)
	}
}

func TestClientConfigVerifiedModes(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	caPath := writePEM(t, "ca.pem", srv.Certificate().Raw)

	cfg, err := (Source{CAFile: caPath}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RootCAs == nil || cfg.VerifyConnection == nil {
		t.Fatal("CA mode must carry RootCAs and VerifyConnection")
	}
	if cfg.ClientSessionCache == nil {
		t.Fatal("leafless dialer should resume sessions")
	}

	cfg, err = (Source{SystemRoots: true}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InsecureSkipVerify || cfg.RootCAs != nil || cfg.VerifyConnection == nil {
		t.Fatal("system-roots mode must read as verified with nil RootCAs")
	}

	cfg, err = (Source{InsecureSkipVerify: true}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.InsecureSkipVerify || cfg.VerifyConnection != nil {
		t.Fatal("explicit skip mode must not pretend to verify")
	}
}

// Dialing a verified peer by IP must verify the IP SAN, as the legacy
// static check did; the bare config fails closed, DialTLSContext
// injects the dial host.
func TestDialTLSContextVerifiesIPSAN(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	// A distinct CA: httptest TLS servers all share one certificate,
	// so a second server would not be a different trust root.
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "other-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	otherDER, err := x509.CreateCertificate(rand.Reader, otherTmpl, otherTmpl, &otherKey.PublicKey, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := (Source{CAFile: writePEM(t, "ca.pem", srv.Certificate().Raw)}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.Dial("tcp", u.Host, cfg); err == nil {
		t.Fatal("bare config dialed by IP must fail closed, not skip name verification")
	}
	dial := DialTLSContext(cfg, (&net.Dialer{}).DialContext, 0)
	conn, err := dial(context.Background(), "tcp", u.Host)
	if err != nil {
		t.Fatalf("dial by IP with configured CA: %v", err)
	}
	_ = conn.Close()

	badCfg, err := (Source{CAFile: writePEM(t, "bad-ca.pem", otherDER)}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DialTLSContext(badCfg, nil, 0)(context.Background(), "tcp", u.Host); err == nil {
		t.Fatal("peer signed by a different CA must be rejected")
	}
}

// Strict mTLS must bind identity, not just chain: ServerName is never
// checked on a client certificate, so accepting it alone would leave
// chain-only authorization behind a validating-looking config.
func TestValidateStrictRequiresIdentityPrefix(t *testing.T) {
	base := Source{CertFile: "c.pem", KeyFile: "k.pem", CAFile: "ca.pem"}
	if err := base.Validate(); err == nil {
		t.Fatal("strict mTLS without allowedURIPrefixes must fail")
	}
	base.ServerName = "epp.example"
	if err := base.Validate(); err == nil {
		t.Fatal("strict mTLS with serverName must fail; it is dialer-only")
	}
	base.ServerName = ""
	base.AllowedURIPrefixes = []string{"spiffe://cluster.local/ns/llm-d/sa/epp"}
	if err := base.Validate(); err != nil {
		t.Fatalf("strict mTLS with identity prefix: %v", err)
	}
}

func TestValidateCommonRejectsBadPrefixesSuitesAndFloor(t *testing.T) {
	for _, prefix := range []string{"", " ", "spiffe://", "/", "spiffe://cluster.local/ns/x?y=1", "spiffe://user@cluster.local/ns/x", " spiffe://cluster.local/ns/x"} {
		src := Source{SystemRoots: true, AllowedURIPrefixes: []string{prefix}}
		if err := src.ValidateClient(); err == nil {
			t.Fatalf("prefix %q must be rejected", prefix)
		}
	}
	for _, src := range []Source{
		{SystemRoots: true, MinVersion: 0x0305},
		{SystemRoots: true, CipherSuites: []uint16{tls.TLS_RSA_WITH_RC4_128_SHA}},
		{SystemRoots: true, CipherSuites: []uint16{0xffff}},
		{SystemRoots: true, CipherSuites: []uint16{tls.TLS_AES_128_GCM_SHA256}},
	} {
		if err := src.ValidateClient(); err == nil {
			t.Fatalf("source %+v must be rejected", src)
		}
	}
	ok := Source{SystemRoots: true, MinVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}}
	if err := ok.ValidateClient(); err != nil {
		t.Fatalf("secure suite and TLS 1.3 floor: %v", err)
	}
}

func TestCheckIdentityBoundaryAndAmbiguity(t *testing.T) {
	src := Source{AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/llm-d/sa/epp"}}
	leaf := func(ids ...string) *x509.Certificate {
		cert := &x509.Certificate{}
		for _, id := range ids {
			u, err := url.Parse(id)
			if err != nil {
				t.Fatal(err)
			}
			cert.URIs = append(cert.URIs, u)
		}
		return cert
	}
	if err := src.checkIdentity(leaf("spiffe://cluster.local/ns/llm-d/sa/epp")); err != nil {
		t.Fatalf("exact identity: %v", err)
	}
	if err := src.checkIdentity(leaf("spiffe://cluster.local/ns/llm-d/sa/epp-evil")); err == nil {
		t.Fatal("prefix sibling epp-evil must not authorize")
	}
	if err := src.checkIdentity(leaf("spiffe://cluster.local/ns/llm-d/sa/epp", "spiffe://cluster.local/ns/other/sa/x")); err == nil {
		t.Fatal("ambiguous leaf with two URI SANs must not authorize")
	}
	if err := src.checkIdentity(leaf()); err == nil {
		t.Fatal("leaf without URI SAN must not authorize")
	}
}

func TestDialTLSContextNilConfig(t *testing.T) {
	if _, err := DialTLSContext(nil, nil, 0)(context.Background(), "tcp", "127.0.0.1:443"); err == nil {
		t.Fatal("nil config must error, not panic")
	}
}

// Config crypto/tls would silently ignore, or that can never match
// a certificate, must fail at construction instead of looking
// enforced while doing nothing.
func TestValidateCommonRejectsSilentConfig(t *testing.T) {
	for _, src := range []Source{
		// An insecure suite is rejected even under a TLS 1.3 floor,
		// where the list would otherwise be inert.
		{SystemRoots: true, MinVersion: tls.VersionTLS13, CipherSuites: []uint16{tls.TLS_RSA_WITH_RC4_128_SHA}},
		{SystemRoots: true, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://CLUSTER.local/ns/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/%2e%2e/sa/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/../sa/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/x", "spiffe://cluster.local/ns/x"}},
		{SystemRoots: true, ServerName: "epp.example:443"},
		{SystemRoots: true, ServerName: "https://epp.example"},
		{SystemRoots: true, ServerName: " epp.example"},
	} {
		if err := src.ValidateClient(); err == nil {
			t.Fatalf("source %+v must be rejected", src)
		}
	}
	for _, protos := range [][]string{{""}, {" h2"}, {"h2", "h2"}} {
		src := Source{Leaf: &tls.Certificate{}, NextProtos: protos}
		if err := src.ValidateListener(); err == nil {
			t.Fatalf("nextProtos %q must be rejected", protos)
		}
	}
	for _, src := range []Source{
		{SystemRoots: true, ServerName: "::1"},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/llm-d/sa/"}},
		// Existing coordinator/EPP configs set a TLS 1.3 floor and a
		// cipher list together; the list is inert at that floor but
		// must not fail startup.
		{SystemRoots: true, MinVersion: tls.VersionTLS13, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}},
	} {
		if err := src.ValidateClient(); err != nil {
			t.Fatalf("source %+v must pass: %v", src, err)
		}
	}
}

// Same-size rotation with preserved mtime must land within
// fileCacheMaxAge, not never.
func TestFileCacheMaxAgeBoundsStaleness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	loads := 0
	cache := &fileCache[int]{
		paths: []string{path},
		now:   func() time.Time { return now },
		load: func() (int, error) {
			loads++
			return loads, nil
		},
	}
	for _, step := range []struct {
		advance time.Duration
		want    int
	}{
		{0, 1},
		{30 * time.Second, 1},
		{31 * time.Second, 2},
	} {
		now = now.Add(step.advance)
		got, err := cache.get()
		if err != nil || got != step.want {
			t.Fatalf("advance %v: got %d, %v; want %d", step.advance, got, err, step.want)
		}
	}
	now = now.Add(-time.Hour)
	if got, err := cache.get(); err != nil || got != 3 {
		t.Fatalf("backwards clock must reload: got %d, %v; want 3", got, err)
	}
}

func TestTicketKeyRingRotatesAndDrops(t *testing.T) {
	now := time.Now()
	ring := &ticketKeyRing{
		keys:      [][32]byte{{1}},
		rotatedAt: now,
		now:       func() time.Time { return now },
		interval:  time.Hour,
	}
	if keys := ring.current(); len(keys) != 1 || keys[0] != [32]byte{1} {
		t.Fatalf("before interval: got %v", keys)
	}
	now = now.Add(61 * time.Minute)
	keys := ring.current()
	if len(keys) != 2 || keys[1] != [32]byte{1} || keys[0] == [32]byte{1} {
		t.Fatalf("after first rotation: got %v", keys)
	}
	first := keys[0]
	now = now.Add(61 * time.Minute)
	keys = ring.current()
	if len(keys) != 2 || keys[1] != first || keys[0] == first {
		t.Fatalf("after second rotation oldest must drop: got %v", keys)
	}
}

// A dialer presenting a leaf must not resume: the resumed session
// would keep presenting the leaf from the original handshake past
// rotation, expiry or revocation.
func TestLeafDialerHasNoSessionCache(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "leaf"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := (Source{CertFile: certPath, KeyFile: keyPath, SystemRoots: true}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientSessionCache != nil {
		t.Fatal("leaf dialer must not resume sessions")
	}
	if cfg.GetClientCertificate == nil {
		t.Fatal("leaf dialer must present the rotating leaf")
	}
}

func TestDelegatedListenerChainsPriorHooks(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	mutate, err := (Source{CAFile: writePEM(t, "ca.pem", srv.Certificate().Raw)}).DelegatedListener()
	if err != nil {
		t.Fatal(err)
	}
	prevVerifyCalled := false
	cfg := &tls.Config{
		VerifyConnection: func(tls.ConnectionState) error {
			prevVerifyCalled = true
			return nil
		},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{NextProtos: []string{"h2"}}, nil
		},
	}
	mutate(cfg)
	got, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.NextProtos) != 1 || got.NextProtos[0] != "h2" {
		t.Fatalf("prior GetConfigForClient config must survive: %v", got.NextProtos)
	}
	if got.ClientCAs == nil || got.ClientAuth != tls.RequireAndVerifyClientCert || got.VerifyConnection == nil {
		t.Fatal("profile client-auth fields must be set on the prior config")
	}
	if err := got.VerifyConnection(tls.ConnectionState{}); err == nil {
		t.Fatal("peer with no certificate must be rejected")
	}
	if prevVerifyCalled {
		t.Fatal("prior VerifyConnection must run only after profile verification passes")
	}
}

// Names/prefixes/ALPN that can never verify or negotiate
// must fail at construction, not look enforced while doing nothing.
func TestValidateRejectsNeverMatchForms(t *testing.T) {
	for _, src := range []Source{
		{SystemRoots: true, ServerName: "*.example.com"},
		{SystemRoots: true, ServerName: "[::1]"},
		{SystemRoots: true, ServerName: "exa_mple.com"},
		{SystemRoots: true, ServerName: "example..com"},
		{SystemRoots: true, ServerName: "-bad.example.com"},
		{SystemRoots: true, ServerName: "münchen.example"},
		{SystemRoots: true, AllowedURIPrefixes: []string{"SPIFFE://cluster.local/ns/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local:443/ns/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/x?"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/x#"}},
	} {
		if err := src.ValidateClient(); err == nil {
			t.Fatalf("source %+v must be rejected", src)
		}
	}
	for _, src := range []Source{
		{SystemRoots: true, ServerName: "epp.example.com."},
		{SystemRoots: true, ServerName: "epp-1.example.com"},
	} {
		if err := src.ValidateClient(); err != nil {
			t.Fatalf("source %+v must pass: %v", src, err)
		}
	}
	for _, protos := range [][]string{{"h 2"}, {"h2\t"}} {
		src := Source{Leaf: &tls.Certificate{}, NextProtos: protos}
		if err := src.ValidateListener(); err == nil {
			t.Fatalf("nextProtos %q must be rejected", protos)
		}
	}
}

func TestTicketKeyRingIdleAndBackwardsClock(t *testing.T) {
	now := time.Now()
	ring := &ticketKeyRing{keys: [][32]byte{{1}}, rotatedAt: now, now: func() time.Time { return now }, interval: time.Hour}
	now = now.Add(49 * time.Hour)
	if keys := ring.current(); len(keys) != 1 || keys[0] == [32]byte{1} {
		t.Fatalf("idle past grace must drop old key: got %v", keys)
	}
	now = now.Add(-time.Hour)
	if keys := ring.current(); len(keys) != 2 {
		t.Fatalf("backwards clock must rotate, keeping previous: got %v", keys)
	}
}

// Chain verification failure must carry the same error type
// crypto/tls returns, or cmd/router's errors.As check breaks when the
// profile sits inside TLSTransport (ca_overrides_skip_verify).
func TestVerifyPeerErrorType(t *testing.T) {
	src := Source{}
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{{}}}
	err := src.verifyPeer(state, x509.NewCertPool(), x509.ExtKeyUsageServerAuth, "epp.example.com")
	var verifyErr *tls.CertificateVerificationError
	if !errors.As(err, &verifyErr) {
		t.Fatalf("verifyPeer error = %v (%T), want *tls.CertificateVerificationError in chain", err, err)
	}
	if len(verifyErr.UnverifiedCertificates) != 1 {
		t.Fatalf("UnverifiedCertificates = %d, want 1", len(verifyErr.UnverifiedCertificates))
	}
}

func TestVerifyPeerNilRootsFailsClosed(t *testing.T) {
	src := Source{}
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{{}}}
	err := src.verifyPeer(state, nil, x509.ExtKeyUsageServerAuth, "epp.example.com")
	if err == nil || err.Error() != "tlsprofile: verify peer: no roots configured" {
		t.Fatalf("nil roots must fail closed, not widen to system roots: %v", err)
	}
}

// A rotation landing during load must not be cached as current.
func TestFileCacheTornLoadNotCached(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	loads := 0
	cache := &fileCache[int]{paths: []string{path}, load: func() (int, error) {
		loads++
		if loads == 1 {
			if err := os.WriteFile(path, []byte("bb"), 0o600); err != nil {
				return 0, err
			}
		}
		return loads, nil
	}}
	if got, err := cache.get(); err != nil || got != 1 {
		t.Fatalf("first get: %d, %v", got, err)
	}
	if got, err := cache.get(); err != nil || got != 2 {
		t.Fatalf("torn load must reload next get: %d, %v", got, err)
	}
}

// Per-SNI config must not bypass the profile floor, a prior
// VerifyPeerCertificate must not be silently dropped, and
// overwriting the base hook after mutation must not void checks.
func TestDelegatedListenerSNIFloorAndPeerHook(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	mutate, err := (Source{CAFile: writePEM(t, "ca.pem", srv.Certificate().Raw), MinVersion: tls.VersionTLS13}).DelegatedListener()
	if err != nil {
		t.Fatal(err)
	}
	peerCalled := false
	cfg := &tls.Config{
		VerifyPeerCertificate: func([][]byte, [][]*x509.Certificate) error { peerCalled = true; return nil },
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS12}, nil
		},
	}
	mutate(cfg)
	cfg.VerifyConnection = func(tls.ConnectionState) error { return nil }
	got, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if got.MinVersion != tls.VersionTLS13 || got.MaxVersion != 0 {
		t.Fatalf("SNI config bypassed floor: min=%#x max=%#x", got.MinVersion, got.MaxVersion)
	}
	if err := got.VerifyConnection(tls.ConnectionState{}); err == nil {
		t.Fatal("peer with no certificate must be rejected despite base overwrite")
	}
	if peerCalled {
		t.Fatal("prior VerifyPeerCertificate must run only after profile verification")
	}
}

func TestConfigSlicesNotAliased(t *testing.T) {
	suites := []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}
	cfg, err := (Source{SystemRoots: true, CipherSuites: suites}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	suites[0] = tls.TLS_RSA_WITH_RC4_128_SHA
	if cfg.CipherSuites[0] == tls.TLS_RSA_WITH_RC4_128_SHA {
		t.Fatal("caller mutation must not reach the built config")
	}
}

// Allowlist validation. Punctuation/control ServerNames and
// underscore/wildcard/space identity prefixes can never match a SAN.
func TestValidateRejectsPunctuationAndControlForms(t *testing.T) {
	for _, src := range []Source{
		{SystemRoots: true, ServerName: "epp!.example.com"},
		{SystemRoots: true, ServerName: "epp\x01.example.com"},
		{SystemRoots: true, ServerName: "epp#.example.com"},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster_local/ns/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://*.cluster.local/ns/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local./ns/x"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/x y"}},
		{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster..local/ns/x"}},
	} {
		if err := src.ValidateClient(); err == nil {
			t.Fatalf("source %+v must be rejected", src)
		}
	}
}

// Mutating the caller's prefix slice after construction must not
// widen (or narrow) identity authorization on the live config.
func TestAllowedURIPrefixesNotAliased(t *testing.T) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := url.Parse("spiffe://cluster.local/ns/llm-d/sa/epp")
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "epp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, URIs: []*url.URL{id},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	prefixes := []string{"spiffe://cluster.local/ns/llm-d/sa/epp"}
	cfg, err := (Source{CAFile: writePEM(t, "ca.pem", caDER), AllowedURIPrefixes: prefixes}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	prefixes[0] = "spiffe://cluster.local/ns/other/sa/x"
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{leafCert}}
	if err := cfg.VerifyConnection(state); err != nil {
		t.Fatalf("caller mutation must not change live authorization: %v", err)
	}
}

func TestLeafNotAliased(t *testing.T) {
	leaf := &tls.Certificate{Certificate: [][]byte{{1, 2, 3}}}
	cfg, err := (Source{Leaf: leaf}).ListenerConfig()
	if err != nil {
		t.Fatal(err)
	}
	leaf.Certificate[0][0] = 9
	got, err := cfg.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Certificate[0][0] != 1 {
		t.Fatal("caller mutation must not reach the presented leaf")
	}
}

// A delegated owner's insecure suites/groups must not bypass the
// profile secure list on the base or per-SNI config.
func TestDelegatedListenerFiltersOwnerSuites(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	mutate, err := (Source{CAFile: writePEM(t, "ca.pem", srv.Certificate().Raw)}).DelegatedListener()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &tls.Config{
		CipherSuites:     []uint16{tls.TLS_RSA_WITH_RC4_128_SHA, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
		CurvePreferences: []tls.CurveID{0x9999, tls.X25519},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{CipherSuites: []uint16{tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA}}, nil
		},
	}
	mutate(cfg)
	if len(cfg.CipherSuites) != 1 || cfg.CipherSuites[0] != tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 {
		t.Fatalf("owner RC4 must be dropped, secure kept: %v", cfg.CipherSuites)
	}
	if len(cfg.CurvePreferences) != 1 || cfg.CurvePreferences[0] != tls.X25519 {
		t.Fatalf("owner bogus group must be dropped: %v", cfg.CurvePreferences)
	}
	got, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.CipherSuites) != 0 {
		t.Fatalf("per-SNI 3DES must be dropped to defaults: %v", got.CipherSuites)
	}
}

// System-roots identity mode: a clone that drops VerifyConnection
// must still statically verify, not dial unverified.
func TestSystemRootsIdentityCarriesRootCAs(t *testing.T) {
	if _, err := x509.SystemCertPool(); err != nil {
		t.Skipf("no system roots in this environment: %v", err)
	}
	cfg, err := (Source{SystemRoots: true, AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/x"}}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RootCAs == nil || cfg.VerifyConnection == nil {
		t.Fatal("system-roots identity mode must carry RootCAs snapshot and VerifyConnection")
	}
}

func FuzzValidateURIPrefix(f *testing.F) {
	for _, seed := range []string{
		"spiffe://cluster.local/ns/llm-d/sa/epp", "spiffe://cluster.local",
		"spiffe://cluster_local/ns/x", "https://example.com/a b", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, prefix string) {
		if err := validateURIPrefix(prefix); err != nil {
			return
		}
		u, err := url.Parse(prefix)
		if err != nil || u.Scheme != strings.ToLower(u.Scheme) || !validIdentityHost(u.Host) ||
			u.Path == "" || u.Path == "/" || strings.ContainsAny(prefix, "%?#\\") {
			t.Fatalf("accepted prefix %q violates identity form", prefix)
		}
	})
}

func FuzzValidateServerName(f *testing.F) {
	for _, seed := range []string{"epp.example.com", "epp.example.com.", "*.example.com", "127.0.0.1", "::1", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if err := validateServerName(name); err != nil {
			return
		}
		for _, r := range name {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') &&
				r != '-' && r != '.' && r != ':' {
				t.Fatalf("accepted serverName %q has never-match byte %q", name, r)
			}
		}
	})
}

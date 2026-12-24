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

// Package tlsprofile builds the one transport-security profile shared by
// every llm-d-router listener and dialer: TLS 1.2+ (1.3 preferred),
// chain verification where the selected mode requires it, optional peer
// identity authorization beyond chain validation, and trust roots / leaf
// certificates that rotate from disk without a process restart. Modes
// that accept any client or dial unverified stay explicit opt-ins.
//
// It is stdlib-only on purpose: the profile must be usable from the EPP,
// the coordinator, the sidecar and plugins without import cycles, and its
// tests must not need the Kubernetes dependency graph.
package tlsprofile

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Source describes one TLS identity on disk. CertFile/KeyFile are the
// leaf pair this process presents; CAFile is the bundle peers are verified
// against. All three may rotate in place (cert-manager / SPIFFE CSI /
// projected secrets); the configs returned here pick up new contents on
// the next handshake.
//
// ServerConfig (and Validate) require the full mTLS triple. ClientConfig
// additionally accepts dialer modes a scrape client needs and a listener
// must never get: no client leaf, system roots, or explicit unverified
// dialing (see ValidateClient). The dialer relaxations never apply to
// ServerConfig.
type Source struct {
	CertFile string
	KeyFile  string
	CAFile   string
	// ServerName is the name verified on the peer's certificate when
	// dialing by IP (peer discovery yields pod IPs, certificates carry
	// DNS or SPIFFE names). Dialer-only: strict mTLS (Validate)
	// rejects it and requires AllowedURIPrefixes instead, because
	// the server side never checks a client certificate DNS SAN.
	// ClientConfig alone also accepts
	// neither, meaning verify against the dial hostname (the name the
	// transport puts in the handshake), preserving CA-only and
	// zero-value dialers that verified the dial address before this
	// profile existed; a handshake with no dial name then fails closed.
	// The dial name reaches VerifyConnection only via DialTLSContext
	// (or SNI for DNS names): crypto/tls reports an empty
	// ConnectionState.ServerName for IP literals, so a bare
	// ClientConfig dialed by IP fails closed instead of verifying
	// the IP SAN the legacy static check verified.
	ServerName string
	// AllowedURIPrefixes, when non-empty, additionally requires the
	// peer leaf to carry a URI SAN with one of these prefixes, e.g.
	// "spiffe://cluster.local/ns/llm-d/sa/epp". Chain validation alone
	// authorizes every workload the CA ever issued to; this binds the
	// channel to an identity class.
	AllowedURIPrefixes []string
	// SystemRoots (dialer only) verifies the peer against the system
	// root pool, resolved per handshake, instead of CAFile. Exactly one
	// of CAFile, SystemRoots and InsecureSkipVerify selects how a dialer
	// treats the peer certificate; none set is an error, never a silent
	// unverified dial.
	SystemRoots bool
	// InsecureSkipVerify (dialer only) is the only way to get unverified
	// dialing. It is mutually exclusive with CAFile and SystemRoots, so
	// configuring a CA always turns verification on. A leaf pair may
	// still be presented to the unverified peer (existing scrape
	// behaviour); AllowedURIPrefixes may not be combined with it, since
	// no identity check would run. ServerName may be combined with it
	// and is then SNI-only: sent in the ClientHello, never verified.
	// Callers must log a warning naming
	// the source when they set it.
	InsecureSkipVerify bool
	// FIPS rejects cipher suites outside the FIPS 140-3 approved set
	// (ChaCha20-Poly1305, 3DES, RC4) at config time instead of letting
	// them negotiate silently. It does not by itself make a build
	// FIPS-validated; see the RFC for GOFIPS140/GODEBUG requirements.
	FIPS bool
	// MinVersion defaults to TLS 1.2; values below are rejected.
	MinVersion   uint16
	CipherSuites []uint16
	// Leaf is an in-memory leaf for ListenerConfig only (self-signed
	// fallback, or a pair the caller loaded once because cert reload is
	// disabled). Mutually exclusive with CertFile/KeyFile: file leaves
	// rotate per handshake, an in-memory leaf never does.
	Leaf *tls.Certificate
	// NextProtos is the ALPN list for ListenerConfig/ServerConfig
	// (e.g. ["h2"] for the ext-proc gRPC listener). Dialers reject it
	// rather than silently ignoring it.
	NextProtos []string
}

var nonFIPSSuites = map[uint16]string{
	tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305:   "TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305",
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305: "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305",
	tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA:          "TLS_RSA_WITH_3DES_EDE_CBC_SHA",
	tls.TLS_RSA_WITH_RC4_128_SHA:               "TLS_RSA_WITH_RC4_128_SHA",
	tls.TLS_ECDHE_RSA_WITH_RC4_128_SHA:         "TLS_ECDHE_RSA_WITH_RC4_128_SHA",
	tls.TLS_ECDHE_ECDSA_WITH_RC4_128_SHA:       "TLS_ECDHE_ECDSA_WITH_RC4_128_SHA",
}

// Validate fails closed on configurations that would silently weaken the
// channel: missing files, sub-1.2 floors, non-FIPS suites under FIPS.
func (s Source) Validate() error {
	if s.SystemRoots || s.InsecureSkipVerify {
		return errors.New("tlsprofile: systemRoots and insecureSkipVerify are dialer-only and must not be set for mTLS")
	}
	if s.Leaf != nil {
		return errors.New("tlsprofile: leaf is listener-only and must not be set for mTLS")
	}
	if s.CertFile == "" || s.KeyFile == "" || s.CAFile == "" {
		return errors.New("tlsprofile: certFile, keyFile and caFile are all required for mTLS")
	}
	if s.ServerName != "" {
		return errors.New("tlsprofile: serverName is dialer-only and must not be set for mTLS; it is never checked on a client certificate")
	}
	if len(s.AllowedURIPrefixes) == 0 {
		return errors.New("tlsprofile: allowedURIPrefixes is required for mTLS; chain validation alone authorizes every workload the CA issued to")
	}
	return s.validateCommon()
}

// ValidateClient checks a dialer Source. The leaf pair is optional as a
// pair (both set: present it, rotating; both empty: present none; exactly
// one: error). Exactly one peer-verification mode must be selected:
// CAFile, SystemRoots, or InsecureSkipVerify. Verified modes accept an
// empty ServerName with no AllowedURIPrefixes, meaning verify the dial
// hostname; with prefixes and no ServerName the DNS check is skipped and
// the URI identity alone authorizes the peer.
func (s Source) ValidateClient() error {
	if s.Leaf != nil || len(s.NextProtos) > 0 {
		return errors.New("tlsprofile: leaf and nextProtos are listener-only and must not be set for a dialer")
	}
	if (s.CertFile == "") != (s.KeyFile == "") {
		return errors.New("tlsprofile: certFile and keyFile must be set together")
	}
	modes := 0
	for _, set := range []bool{s.CAFile != "", s.SystemRoots, s.InsecureSkipVerify} {
		if set {
			modes++
		}
	}
	if modes != 1 {
		return errors.New("tlsprofile: exactly one of caFile, systemRoots or insecureSkipVerify must be set for a dialer")
	}
	if s.InsecureSkipVerify && len(s.AllowedURIPrefixes) > 0 {
		return errors.New("tlsprofile: allowedURIPrefixes cannot be combined with insecureSkipVerify; no identity check would run")
	}
	return s.validateCommon()
}

// ValidateListener checks a listener Source whose client authentication
// is operator opt-in, as on the ext-proc serving listener today: CAFile
// set requires and verifies a client certificate (AllowedURIPrefixes
// then additionally binds identity); CAFile empty accepts any client
// and prefixes are rejected, since no identity check would run. This
// never flips a default: it expresses exactly the two states the
// existing --client-ca-file flag already selects. The strict mTLS
// contract stays in Validate/ServerConfig. Exactly one leaf source is
// required: CertFile+KeyFile (rotating) or Leaf (static in-memory).
// ServerName is a dialer field and is rejected, not ignored.
func (s Source) ValidateListener() error {
	if s.SystemRoots || s.InsecureSkipVerify {
		return errors.New("tlsprofile: systemRoots and insecureSkipVerify are dialer-only and must not be set for a listener")
	}
	if s.ServerName != "" {
		return errors.New("tlsprofile: serverName is dialer-only and must not be set for a listener")
	}
	fileLeaf := s.CertFile != "" || s.KeyFile != ""
	if fileLeaf && (s.CertFile == "" || s.KeyFile == "") {
		return errors.New("tlsprofile: certFile and keyFile must be set together")
	}
	if fileLeaf == (s.Leaf != nil) {
		return errors.New("tlsprofile: exactly one of certFile+keyFile or leaf must be set for a listener")
	}
	if s.CAFile == "" && len(s.AllowedURIPrefixes) > 0 {
		return errors.New("tlsprofile: allowedURIPrefixes requires caFile; no identity check would run without client authentication")
	}
	return s.validateCommon()
}

// ValidateDelegatedListener checks a listener Source whose leaf is owned
// by an external framework that only accepts a func(*tls.Config) mutator
// (controller-runtime's metrics server: it loads/watches the CertDir leaf
// itself, after running TLSOpts). There is no leaf to validate here, so
// CertFile/KeyFile/Leaf are rejected rather than silently ignored --
// setting them would look like profile leaf rotation that never happens.
// Client authentication keeps ValidateListener's two states: CAFile set
// requires and verifies a client certificate (prefixes then bind
// identity), CAFile empty accepts any client and prefixes are rejected.
// ServerName and the dialer modes are rejected, not ignored.
func (s Source) ValidateDelegatedListener() error {
	if s.SystemRoots || s.InsecureSkipVerify {
		return errors.New("tlsprofile: systemRoots and insecureSkipVerify are dialer-only and must not be set for a listener")
	}
	if s.ServerName != "" {
		return errors.New("tlsprofile: serverName is dialer-only and must not be set for a listener")
	}
	if s.CertFile != "" || s.KeyFile != "" || s.Leaf != nil {
		return errors.New("tlsprofile: certFile, keyFile and leaf must not be set for a delegated listener; the external owner loads the leaf")
	}
	if s.CAFile == "" && len(s.AllowedURIPrefixes) > 0 {
		return errors.New("tlsprofile: allowedURIPrefixes requires caFile; no identity check would run without client authentication")
	}
	return s.validateCommon()
}

func (s Source) validateCommon() error {
	if err := validateServerName(s.ServerName); err != nil {
		return err
	}
	seenProtos := make(map[string]bool, len(s.NextProtos))
	for _, proto := range s.NextProtos {
		if proto == "" || len(proto) > 255 || seenProtos[proto] ||
			strings.ContainsFunc(proto, func(r rune) bool { return r < '!' || r > '~' }) {
			return fmt.Errorf("tlsprofile: nextProtos entry %q must be 1-255 printable ASCII bytes without spaces, and unique", proto)
		}
		seenProtos[proto] = true
	}
	seenPrefixes := make(map[string]bool, len(s.AllowedURIPrefixes))
	for _, prefix := range s.AllowedURIPrefixes {
		if seenPrefixes[prefix] {
			return fmt.Errorf("tlsprofile: allowedURIPrefixes entry %q is duplicated", prefix)
		}
		seenPrefixes[prefix] = true
		if err := validateURIPrefix(prefix); err != nil {
			return err
		}
	}
	switch s.MinVersion {
	case 0, tls.VersionTLS12, tls.VersionTLS13:
	default:
		return fmt.Errorf("tlsprofile: minVersion %#x is not TLS 1.2 or TLS 1.3", s.MinVersion)
	}
	if s.MinVersion == tls.VersionTLS13 && len(s.CipherSuites) > 0 {
		// CipherSuites configures TLS 1.2 only; under a TLS 1.3
		// floor crypto/tls silently ignores the list, so the
		// operator's suite restriction would not exist.
		return errors.New("tlsprofile: cipherSuites cannot be combined with a TLS 1.3 floor; suites are TLS 1.2-only and would be ignored")
	}
	seenSuites := make(map[uint16]bool, len(s.CipherSuites))
	for _, suite := range s.CipherSuites {
		if seenSuites[suite] {
			return fmt.Errorf("tlsprofile: cipher suite %#x is duplicated", suite)
		}
		seenSuites[suite] = true
		// Only Go's secure TLS 1.2 list may be configured. Unknown
		// IDs and TLS 1.3 suite IDs are silently ignored by
		// crypto/tls, and the insecure list (RC4, 3DES, CBC) must
		// not be reachable through a passthrough flag.
		if !isSecureSuite(suite) {
			return fmt.Errorf("tlsprofile: cipher suite %#x is not a secure TLS 1.2 suite", suite)
		}
		if s.FIPS {
			if name, bad := nonFIPSSuites[suite]; bad {
				return fmt.Errorf("tlsprofile: cipher suite %s is not FIPS-approved", name)
			}
		}
	}
	return nil
}

// validateServerName rejects names crypto/tls/x509 can never verify:
// URLs and host:port forms, bracketed IPs, wildcards, underscores,
// empty labels and non-ASCII (no IDNA conversion happens on this path,
// so a Unicode name never matches a punycode SAN). A single trailing
// dot (FQDN root) and IP literals pass.
func validateServerName(name string) error {
	if name == "" || net.ParseIP(name) != nil {
		return nil
	}
	// Allowlist, not blocklist: punctuation and control bytes a
	// blocklist misses (e.g. "epp!.example", "epp\x01.example")
	// can never appear in a DNS SAN either.
	bad := false
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') &&
			(r < '0' || r > '9') && r != '-' && r != '.' {
			bad = true
		}
	}
	if !bad {
		for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
			if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				bad = true
			}
		}
	}
	if bad || len(strings.TrimSuffix(name, ".")) > 253 {
		return fmt.Errorf("tlsprofile: serverName %q must be a DNS name or IP literal, not a URL, host:port, wildcard or bracketed form", name)
	}
	return nil
}

// validateURIPrefix rejects prefixes that would authorize more than the
// operator wrote: a bare scheme or "/" matches a whole identity space,
// and userinfo, query or fragment can never appear in a URI SAN, so a
// prefix carrying one is a configuration error, not a narrower match.
func validateURIPrefix(prefix string) error {
	if prefix == "" || prefix != strings.TrimSpace(prefix) {
		return errors.New("tlsprofile: allowedURIPrefixes entries must be non-empty without surrounding whitespace")
	}
	// url.Parse lowercases the scheme, so the identity-form check
	// must read the raw scheme: "SPIFFE://..." would otherwise
	// pass and never match a URI SAN written in lowercase.
	if scheme, _, found := strings.Cut(prefix, "://"); !found || scheme != strings.ToLower(scheme) {
		return fmt.Errorf("tlsprofile: allowedURIPrefixes entry %q is not in identity form; scheme must be lowercase", prefix)
	}
	u, err := url.Parse(prefix)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("tlsprofile: allowedURIPrefixes entry %q must be a URI with scheme and host and no userinfo, query or fragment", prefix)
	}
	if u.Path == "" || u.Path == "/" {
		return fmt.Errorf("tlsprofile: allowedURIPrefixes entry %q names a whole trust domain; a path below it is required", prefix)
	}
	if strings.ContainsFunc(prefix, func(r rune) bool { return r <= ' ' || r >= 0x7f }) ||
		!validIdentityHost(u.Host) ||
		u.Scheme != strings.ToLower(u.Scheme) || u.Port() != "" ||
		strings.ContainsAny(prefix, "?#\\") ||
		u.Host != strings.ToLower(u.Host) || strings.Contains(prefix, "%") ||
		strings.Contains(u.Path, "//") || strings.Contains(u.Path, "/./") ||
		strings.Contains(u.Path, "/../") || strings.HasSuffix(u.Path, "/.") ||
		strings.HasSuffix(u.Path, "/..") {
		return fmt.Errorf("tlsprofile: allowedURIPrefixes entry %q is not in identity form; scheme and host must be lowercase with no port, query, fragment, percent-encoding or dot segments", prefix)
	}
	return nil
}

// validIdentityHost reports whether host can appear in a URI SAN
// identity: lowercase DNS labels only. Underscores, wildcards,
// empty labels and a trailing dot never match the identity form
// issuers write (SPIFFE trust domains are bare DNS names).
func validIdentityHost(host string) bool {
	if host == "" || len(host) > 253 || strings.HasSuffix(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

func isSecureSuite(id uint16) bool {
	for _, suite := range tls.CipherSuites() {
		if suite.ID != id {
			continue
		}
		// CipherSuites() also lists the TLS 1.3 suites, which
		// CipherSuites config cannot select; only suites usable
		// at TLS 1.2 may be configured.
		for _, version := range suite.SupportedVersions {
			if version == tls.VersionTLS12 {
				return true
			}
		}
		return false
	}
	return false
}

// Sentinel errors for the file loads ClientConfig and ServerConfig perform
// eagerly at construction, so callers can keep their own error identity
// (errors.Is) across the move onto this profile.
var (
	ErrLoadLeaf  = errors.New("tlsprofile: load key pair")
	ErrReadCA    = errors.New("tlsprofile: read CA file")
	ErrNoValidCA = errors.New("tlsprofile: no valid CA certificates")
)

// snapshot detaches the Source from caller-owned mutable state
// before closures capture it: mutating the AllowedURIPrefixes
// slice or the Leaf certificate after construction must not widen
// authorization or swap the presented leaf on a live config.
func (s Source) snapshot() Source {
	s.AllowedURIPrefixes = append([]string(nil), s.AllowedURIPrefixes...)
	if s.Leaf != nil {
		leaf := *s.Leaf
		leaf.Certificate = make([][]byte, len(s.Leaf.Certificate))
		for i, der := range s.Leaf.Certificate {
			leaf.Certificate[i] = append([]byte(nil), der...)
		}
		leaf.OCSPStaple = append([]byte(nil), s.Leaf.OCSPStaple...)
		leaf.SignedCertificateTimestamps = make([][]byte, len(s.Leaf.SignedCertificateTimestamps))
		for i, sct := range s.Leaf.SignedCertificateTimestamps {
			leaf.SignedCertificateTimestamps[i] = append([]byte(nil), sct...)
		}
		s.Leaf = &leaf
	}
	return s
}

func (s Source) minVersion() uint16 {
	if s.MinVersion > tls.VersionTLS12 {
		return s.MinVersion
	}
	return tls.VersionTLS12
}

// fileCache reloads a file when its mtime or size changes, and at
// least once per fileCacheMaxAge even when neither changes: a
// same-size rotation with a preserved mtime (cp -p, restored backup)
// would otherwise serve the stale leaf/CA for the process life, and
// revocation-by-removal would silently never land. The minute bound
// keeps per-handshake callbacks cheap while rotation still lands
// without a restart or a watcher goroutine per listener.
const fileCacheMaxAge = time.Minute

type fileStamp struct {
	size    int64
	modNano int64
}

type fileCache[T any] struct {
	mu     sync.Mutex
	paths  []string
	stamps []fileStamp
	value  T
	load   func() (T, error)
	// loadedAt is when value was loaded; now is the clock, injected
	// by tests. A backwards clock jump reloads rather than trusting
	// a negative age.
	loadedAt time.Time
	now      func() time.Time
	// err is the sentinel every load failure carries, including the
	// stat that precedes load: a missing file must surface with the
	// same error identity as an unreadable or invalid one, or
	// callers matching on the sentinel miss the commonest failure.
	err error
}

func (c *fileCache[T]) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *fileCache[T]) get() (T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stamps := make([]fileStamp, len(c.paths))
	for i, p := range c.paths {
		fi, err := os.Stat(p)
		if err != nil {
			var zero T
			if c.err != nil {
				return zero, fmt.Errorf("%w: %w", c.err, err)
			}
			return zero, err
		}
		stamps[i] = fileStamp{size: fi.Size(), modNano: fi.ModTime().UnixNano()}
	}
	if c.stamps != nil {
		changed := false
		for i := range stamps {
			if c.stamps[i] != stamps[i] {
				changed = true
			}
		}
		if !changed {
			if age := c.clock().Sub(c.loadedAt); age >= 0 && age < fileCacheMaxAge {
				return c.value, nil
			}
		}
	}
	v, err := c.load()
	if err != nil {
		// Do not commit the stamps: a failed load (e.g. a half-written
		// rotation) must be retried on the next handshake, not cached
		// as current with the stale value served silently.
		var zero T
		return zero, err
	}
	// Re-stat after load: if a rotation landed while load was
	// reading, v may be a torn mix of two generations (new leaf,
	// old key; partial CA bundle AppendCertsFromPEM still accepts).
	// Serve v for this handshake (load already validated it) but
	// do not cache it as current: the next handshake reloads.
	for i, p := range c.paths {
		fi, err := os.Stat(p)
		if err != nil || (fileStamp{size: fi.Size(), modNano: fi.ModTime().UnixNano()}) != stamps[i] {
			c.stamps = nil
			return v, nil
		}
	}
	c.stamps = stamps
	c.value = v
	c.loadedAt = c.clock()
	return v, nil
}

func (s Source) leafCache() *fileCache[*tls.Certificate] {
	return &fileCache[*tls.Certificate]{
		paths: []string{s.CertFile, s.KeyFile},
		err:   ErrLoadLeaf,
		load: func() (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(s.CertFile, s.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrLoadLeaf, err)
			}
			return &cert, nil
		},
	}
}

func (s Source) poolCache() *fileCache[*x509.CertPool] {
	return &fileCache[*x509.CertPool]{
		paths: []string{s.CAFile},
		err:   ErrReadCA,
		load: func() (*x509.CertPool, error) {
			pem, err := os.ReadFile(s.CAFile) //#nosec -- operator-configured path, validated by the caller
			if err != nil {
				return nil, fmt.Errorf("%w %s: %w", ErrReadCA, s.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("%w in %s", ErrNoValidCA, s.CAFile)
			}
			return pool, nil
		},
	}
}

// ticketKeyRing rotates explicit session ticket keys. Explicit keys
// survive the GetConfigForClient clone (auto-generated keys are
// dropped by Clone), but SetSessionTicketKeys turns off Go's
// automatic daily rotation, so without this ring one key would
// encrypt tickets for the process life. A new key is minted every
// ticketKeyInterval, the previous key is kept one interval so
// tickets issued before rotation still decrypt, and older keys are
// dropped: no key is offered for decryption past two intervals
// (copies already handed to tls.Config are the caller's; dropping
// here does not zero those).
// Rotation is checked per handshake in GetConfigForClient; there is
// no goroutine or lifecycle to own. A rand failure keeps the old
// ring and retries on the next handshake.
const ticketKeyInterval = 24 * time.Hour

type ticketKeyRing struct {
	mu        sync.Mutex
	keys      [][32]byte
	rotatedAt time.Time
	now       func() time.Time
	interval  time.Duration
}

func newTicketKey() ([32]byte, error) {
	var key [32]byte
	_, err := rand.Read(key[:])
	return key, err
}

func newTicketKeyRing() (*ticketKeyRing, error) {
	key, err := newTicketKey()
	if err != nil {
		return nil, fmt.Errorf("tlsprofile: session ticket key: %w", err)
	}
	r := &ticketKeyRing{keys: [][32]byte{key}, now: time.Now, interval: ticketKeyInterval}
	r.rotatedAt = r.now()
	return r, nil
}

// current returns a copy of the ring, rotating first if the current
// key has reached its interval. The first key encrypts new tickets;
// every key decrypts.
func (r *ticketKeyRing) current() [][32]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	age := r.now().Sub(r.rotatedAt)
	if age < 0 || age >= r.interval {
		// A backwards clock jump is treated as due, not as a
		// negative age that postpones rotation. After an idle
		// gap of two intervals or more the old key has already
		// lived past its grace window, so it is dropped rather
		// than kept for a third interval.
		if key, err := newTicketKey(); err == nil {
			if age < 2*r.interval {
				r.keys = [][32]byte{key, r.keys[0]}
			} else {
				r.keys = [][32]byte{key}
			}
			r.rotatedAt = r.now()
		}
	}
	return append([][32]byte(nil), r.keys...)
}

func (s Source) checkIdentity(leaf *x509.Certificate) error {
	if len(s.AllowedURIPrefixes) == 0 {
		return nil
	}
	if len(leaf.URIs) != 1 {
		// One identity per leaf: with several URI SANs, a downstream
		// reader of URIs[0] could authorize a different identity
		// than the one matched here.
		return fmt.Errorf("tlsprofile: peer leaf carries %d URI SANs, want exactly 1 for identity authorization", len(leaf.URIs))
	}
	for _, uri := range leaf.URIs {
		for _, prefix := range s.AllowedURIPrefixes {
			// Boundary-aware: prefix .../sa/epp must not authorize
			// .../sa/epp-evil. Exact match, a prefix already ending in
			// "/", or a "/" boundary in the identity all pass.
			id := uri.String()
			if id == prefix || strings.HasPrefix(id, strings.TrimSuffix(prefix, "/")+"/") {
				return nil
			}
		}
	}
	return fmt.Errorf("tlsprofile: peer identity %v not in allowed URI prefixes %v", leaf.URIs, s.AllowedURIPrefixes)
}

// curvePreferences pins FIPS-approved groups under FIPS so a
// GODEBUG=fips140=only process does not offer the default hybrid
// X25519MLKEM768 group; non-FIPS keeps Go defaults (PQ hybrid first).
// filterOwnerSuites keeps only secure TLS 1.2 suites from a config
// the profile does not own (delegated listener base or per-SNI):
// leaving the owner's list untouched would let RC4/CBC/unknown IDs
// bypass the secure-list validation validateCommon applies to
// profile-configured suites. An empty result means Go defaults.
func filterOwnerSuites(suites []uint16) []uint16 {
	var kept []uint16
	for _, suite := range suites {
		if isSecureSuite(suite) {
			kept = append(kept, suite)
		}
	}
	return kept
}

// filterOwnerCurves is filterOwnerSuites for key-exchange groups:
// unknown or weak group IDs from the owner are dropped, an empty
// result means Go defaults. FIPS mode pins its own list instead.
func filterOwnerCurves(curves []tls.CurveID) []tls.CurveID {
	var kept []tls.CurveID
	for _, curve := range curves {
		switch curve {
		case tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521, tls.X25519MLKEM768:
			kept = append(kept, curve)
		}
	}
	return kept
}

func (s Source) curvePreferences() []tls.CurveID {
	if s.FIPS {
		return []tls.CurveID{tls.CurveP256, tls.CurveP384}
	}
	return nil
}

// verifyPeer re-verifies the peer chain against the current on-disk roots
// and the identity prefixes. It runs from VerifyConnection, which Go calls
// on resumed sessions too, so enabling session resumption cannot skip
// revocation-by-removal or identity authorization.
func (s Source) verifyPeer(state tls.ConnectionState, roots *x509.CertPool, usage x509.ExtKeyUsage, dnsName string) error {
	if len(state.PeerCertificates) == 0 {
		return errors.New("tlsprofile: peer presented no certificate")
	}
	if roots == nil {
		// x509.Verify with nil Roots silently means system roots;
		// a caller that lost its bundle must fail closed, not
		// widen trust to the system pool.
		return errors.New("tlsprofile: verify peer: no roots configured")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		DNSName:       dnsName,
		CurrentTime:   time.Now(),
		KeyUsages:     []x509.ExtKeyUsage{usage},
	}); err != nil {
		// Preserve the error identity crypto/tls itself returns for a
		// failed handshake verification, so callers can errors.As for
		// *tls.CertificateVerificationError (cmd/router does).
		return &tls.CertificateVerificationError{
			UnverifiedCertificates: state.PeerCertificates,
			Err:                    fmt.Errorf("tlsprofile: verify peer: %w", err),
		}
	}
	if err := s.checkIdentity(state.PeerCertificates[0]); err != nil {
		return &tls.CertificateVerificationError{
			UnverifiedCertificates: state.PeerCertificates,
			Err:                    err,
		}
	}
	return nil
}

// ServerConfig requires and verifies a client certificate on every
// handshake, resolving the client CA bundle fresh per handshake so CA
// rotation (including revocation-by-removal) takes effect without a
// restart. Today every listener loads its client CA exactly once.
func (s Source) ServerConfig() (*tls.Config, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s.listenerConfig()
}

// ListenerConfig builds a listener config per ValidateListener. With
// CAFile set it is ServerConfig's verified-client behaviour (rotating
// client CA, identity prefixes enforced); without it, clients are not
// asked for a certificate, preserving listeners whose client
// authentication is operator opt-in. No default is flipped either way.
func (s Source) ListenerConfig() (*tls.Config, error) {
	if err := s.ValidateListener(); err != nil {
		return nil, err
	}
	return s.listenerConfig()
}

func (s Source) listenerConfig() (*tls.Config, error) {
	s = s.snapshot()
	var leaf *fileCache[*tls.Certificate]
	if s.Leaf == nil {
		leaf = s.leafCache()
		if _, err := leaf.get(); err != nil {
			return nil, err
		}
	}
	var pool *fileCache[*x509.CertPool]
	if s.CAFile != "" {
		pool = s.poolCache()
		if _, err := pool.get(); err != nil {
			return nil, err
		}
	}
	base := &tls.Config{
		MinVersion:       s.minVersion(),
		CipherSuites:     append([]uint16(nil), s.CipherSuites...),
		CurvePreferences: s.curvePreferences(),
		NextProtos:       append([]string(nil), s.NextProtos...),
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			if s.Leaf != nil {
				return s.Leaf, nil
			}
			return leaf.get()
		},
	}
	if pool == nil {
		return base, nil
	}
	base.ClientAuth = tls.RequireAndVerifyClientCert
	base.VerifyConnection = func(state tls.ConnectionState) error {
		roots, err := pool.get()
		if err != nil {
			return err
		}
		return s.verifyPeer(state, roots, x509.ExtKeyUsageClientAuth, "")
	}
	// Explicit ticket keys: GetConfigForClient clones the base config per
	// handshake, and Clone drops auto-generated ticket keys, which would
	// silently disable session resumption (full ECDHE + cert verify on
	// every reconnect). Explicit keys survive Clone. Keys are per-process;
	// cross-replica resumption needs a shared ring from a Secret, which is
	// an operator decision documented in the RFC, not a default. The
	// ring rotates daily (see ticketKeyRing) because explicit keys
	// turn off Go's automatic rotation.
	ring, err := newTicketKeyRing()
	if err != nil {
		return nil, err
	}
	base.SetSessionTicketKeys(ring.current())
	base.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		roots, err := pool.get()
		if err != nil {
			return nil, err
		}
		cfg := base.Clone()
		cfg.ClientCAs = roots
		cfg.GetConfigForClient = nil
		cfg.SetSessionTicketKeys(ring.current())
		return cfg, nil
	}
	return base, nil
}

// DelegatedListener validates the Source (ValidateDelegatedListener),
// eager-loads the client CA bundle so a bad bundle fails at construction
// with ErrReadCA/ErrNoValidCA identity (the mutator cannot return an
// error), and returns the func(*tls.Config) the external owner applies.
// The mutator sets only profile-owned fields: MinVersion floor
// (upgrade-only), CipherSuites/CurvePreferences/NextProtos when set, and
// with CAFile set RequireAndVerifyClientCert, the current ClientCAs pool
// (acceptable-CA hints), VerifyConnection against the CA resolved fresh
// per handshake (rotation including revocation-by-removal, identity
// prefixes enforced, resumed sessions checked) and GetConfigForClient
// refreshing the hints per handshake. It never touches Certificates or
// GetCertificate: the leaf stays the external owner's, including any
// watcher it installs after running the mutator (the per-handshake clone
// inherits it). With CAFile empty it leaves client authentication
// untouched, preserving accept-any. The mutator must be the last one to
// write the client-auth fields; a later mutator overwriting them voids
// the profile for that listener.
func (s Source) DelegatedListener() (func(*tls.Config), error) {
	if err := s.ValidateDelegatedListener(); err != nil {
		return nil, err
	}
	s = s.snapshot()
	var pool *fileCache[*x509.CertPool]
	var initial *x509.CertPool
	if s.CAFile != "" {
		pool = s.poolCache()
		roots, err := pool.get()
		if err != nil {
			return nil, err
		}
		initial = roots
	}
	return func(c *tls.Config) {
		if c.MinVersion < s.minVersion() {
			c.MinVersion = s.minVersion()
		}
		if len(s.CipherSuites) > 0 {
			c.CipherSuites = append([]uint16(nil), s.CipherSuites...)
		} else {
			c.CipherSuites = filterOwnerSuites(c.CipherSuites)
		}
		if c.MinVersion == tls.VersionTLS13 {
			c.CipherSuites = nil // TLS 1.2-only list, ignored at this floor
		}
		if s.FIPS {
			c.CurvePreferences = s.curvePreferences()
		} else {
			c.CurvePreferences = filterOwnerCurves(c.CurvePreferences)
		}
		if len(s.NextProtos) > 0 {
			c.NextProtos = append([]string(nil), s.NextProtos...)
		}
		if pool == nil {
			return
		}
		// Chain hooks the external owner installed before this
		// mutator instead of silently dropping them: its
		// VerifyConnection runs after profile verification, and
		// its GetConfigForClient (e.g. SNI selection) still
		// chooses the per-handshake config, which is cloned
		// before profile client-auth fields are set on it.
		prevVerify := c.VerifyConnection
		// crypto/tls ignores VerifyPeerCertificate when
		// VerifyConnection is set, so chain it explicitly or
		// installing the profile silently drops the owner's
		// extra check. It receives raw certs and no verified
		// chains (the profile verifies manually); an owner
		// callback that requires chains fails closed here.
		prevPeer := c.VerifyPeerCertificate
		prevGet := c.GetConfigForClient
		c.ClientAuth = tls.RequireAndVerifyClientCert
		c.ClientCAs = initial
		profileVerify := func(state tls.ConnectionState) error {
			roots, err := pool.get()
			if err != nil {
				return err
			}
			if err := s.verifyPeer(state, roots, x509.ExtKeyUsageClientAuth, ""); err != nil {
				return err
			}
			if prevVerify != nil {
				if err := prevVerify(state); err != nil {
					return err
				}
			}
			if prevPeer != nil {
				raw := make([][]byte, len(state.PeerCertificates))
				for i, cert := range state.PeerCertificates {
					raw[i] = cert.Raw
				}
				return prevPeer(raw, nil)
			}
			return nil
		}
		c.VerifyConnection = profileVerify
		c.VerifyPeerCertificate = nil
		// Explicit ticket keys survive the GetConfigForClient clone
		// below; auto-generated keys would be dropped, silently
		// disabling session resumption (see listenerConfig). A
		// rand failure leaves auto keys: resumption degrades, the
		// mutator has no error channel, verification is unaffected.
		ring, ringErr := newTicketKeyRing()
		if ringErr == nil {
			c.SetSessionTicketKeys(ring.current())
		}
		base := c
		c.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			roots, err := pool.get()
			if err != nil {
				return nil, err
			}
			var cfg *tls.Config
			if prevGet != nil {
				prev, err := prevGet(hello)
				if err != nil {
					return nil, err
				}
				if prev != nil {
					cfg = prev.Clone()
				}
			}
			if cfg == nil {
				cfg = base.Clone()
			}
			// A per-SNI config from prevGet must not bypass
			// the profile floor/suites/curves/ALPN that the
			// mutator set on the base config, and its own
			// VerifyPeerCertificate would be ignored once
			// VerifyConnection is set, so chain it the same
			// way. profileVerify is captured, not read back
			// from base: a later overwrite of the base
			// config's hook must not void verification here.
			sniPeer := cfg.VerifyPeerCertificate
			if cfg.MinVersion < s.minVersion() {
				cfg.MinVersion = s.minVersion()
			}
			if cfg.MaxVersion != 0 && cfg.MaxVersion < cfg.MinVersion {
				cfg.MaxVersion = 0
			}
			if len(s.CipherSuites) > 0 {
				cfg.CipherSuites = append([]uint16(nil), s.CipherSuites...)
			} else {
				cfg.CipherSuites = filterOwnerSuites(cfg.CipherSuites)
			}
			if cfg.MinVersion == tls.VersionTLS13 {
				cfg.CipherSuites = nil
			}
			if s.FIPS {
				cfg.CurvePreferences = s.curvePreferences()
			} else {
				cfg.CurvePreferences = filterOwnerCurves(cfg.CurvePreferences)
			}
			if len(s.NextProtos) > 0 {
				cfg.NextProtos = append([]string(nil), s.NextProtos...)
			}
			cfg.ClientAuth = tls.RequireAndVerifyClientCert
			cfg.ClientCAs = roots
			if sniPeer != nil {
				cfg.VerifyConnection = func(state tls.ConnectionState) error {
					if err := profileVerify(state); err != nil {
						return err
					}
					raw := make([][]byte, len(state.PeerCertificates))
					for i, cert := range state.PeerCertificates {
						raw[i] = cert.Raw
					}
					return sniPeer(raw, nil)
				}
			} else {
				cfg.VerifyConnection = profileVerify
			}
			cfg.VerifyPeerCertificate = nil
			cfg.GetConfigForClient = nil
			if ringErr == nil {
				cfg.SetSessionTicketKeys(ring.current())
			}
			return cfg, nil
		}
	}, nil
}

// ClientConfig builds a dialer config per ValidateClient: the server is
// verified against roots resolved fresh per handshake (VerifyConnection,
// since RootCAs is captured once) unless InsecureSkipVerify was explicitly
// selected, and the rotating leaf is presented when a pair is configured.
func (s Source) ClientConfig() (*tls.Config, error) {
	if err := s.ValidateClient(); err != nil {
		return nil, err
	}
	s = s.snapshot()
	cfg := &tls.Config{
		MinVersion:       s.minVersion(),
		CipherSuites:     append([]uint16(nil), s.CipherSuites...),
		CurvePreferences: s.curvePreferences(),
		ServerName:       s.ServerName,
	}
	if s.CertFile == "" {
		// Without a cache the client never resumes, paying a full
		// handshake on every reconnect even when the server offers
		// tickets. 128 entries covers peer fan-out (maxPeers=64)
		// plus stage endpoints without unbounded growth. With a
		// leaf there is deliberately no cache: a resumed session
		// presents the certificate from the original handshake, so
		// leaf rotation (and expiry/revocation of the old leaf)
		// would not take effect until the ticket expired.
		cfg.ClientSessionCache = tls.NewLRUClientSessionCache(128)
	}
	if s.CertFile != "" {
		leaf := s.leafCache()
		if _, err := leaf.get(); err != nil {
			return nil, err
		}
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return leaf.get()
		}
	}
	if s.InsecureSkipVerify {
		// Explicit unverified dialing: no VerifyConnection pretending
		// to check anything. The caller logs the warning.
		cfg.InsecureSkipVerify = true //#nosec benchmark02 -- explicit operator opt-in, see ValidateClient
		return cfg, nil
	}
	var roots func() (*x509.CertPool, error)
	if s.SystemRoots {
		roots = x509.SystemCertPool
	} else {
		pool := s.poolCache()
		roots = pool.get
	}
	if !s.SystemRoots {
		// Eager-check the CA-file pool only, preserving the legacy
		// construction-time error identity for a bad bundle. System
		// roots resolve per handshake only: the legacy zero-value
		// dialer (RootCAs nil) never failed construction for missing
		// or empty system roots, so in a rootless/scratch image the
		// failure stays per-handshake, not a construction error.
		initial, err := roots()
		if err != nil {
			return nil, err
		}
		// RootCAs carries the construction-time bundle so the
		// config reads as verified (and stays verified if the
		// callback is ever dropped by a clone-and-edit caller);
		// VerifyConnection below re-verifies against the bundle
		// current at handshake time, which is what makes rotation
		// land. SystemRoots leaves RootCAs nil, the stdlib
		// spelling of the system pool.
		cfg.RootCAs = initial
	}
	if s.SystemRoots && len(s.AllowedURIPrefixes) > 0 {
		// Identity mode sets InsecureSkipVerify below (static
		// check cannot do the identity check); without RootCAs
		// a clone-and-drop-callback caller would dial fully
		// unverified, unlike CA mode. Snapshot the system pool
		// into RootCAs so the dropped-callback config still
		// statically verifies. Construction now fails if the
		// system pool cannot load, in this mode only.
		pool, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("tlsprofile: system roots: %w", err)
		}
		cfg.RootCAs = pool
	}
	if !s.SystemRoots || len(s.AllowedURIPrefixes) > 0 {
		// The static check cannot see rotated CA roots and would
		// reject a peer the rotated bundle accepts (or accept one
		// it revoked); with identity prefixes it would also impose
		// a DNS/IP name check the identity check replaces. In
		// those modes InsecureSkipVerify only disables the static
		// check; VerifyConnection below is the verification. It
		// must never be set without that callback. Plain
		// system-roots dialing keeps the static check (and
		// InsecureSkipVerify=false, as legacy configs read), with
		// VerifyConnection re-verifying against fresh system roots.
		cfg.InsecureSkipVerify = true //#nosec benchmark02 -- replaced by VerifyConnection with rotating roots
	}
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		pool, err := roots()
		if err != nil {
			return err
		}
		name := s.ServerName
		if name == "" && len(s.AllowedURIPrefixes) == 0 {
			// Neither name nor identity configured: verify the dial
			// hostname, as the pre-profile dialer did. Fail closed if
			// the transport supplied none.
			name = state.ServerName
			if name == "" {
				return errors.New("tlsprofile: no serverName, allowedURIPrefixes or dial hostname to verify against")
			}
		}
		return s.verifyPeer(state, pool, x509.ExtKeyUsageServerAuth, name)
	}
	return cfg, nil
}

// DialTLSContext returns an http.Transport DialTLSContext function that
// dials with cfg, injecting the dial host as the verification name when
// cfg carries no ServerName. crypto/tls suppresses SNI for IP literals
// and reports an empty ConnectionState.ServerName, so without this a
// verified dial-by-IP (the common scrape/proxy shape) has no name to
// verify the peer's IP SAN against and fails closed, where the legacy
// static check verified the dial address. The injected name goes to
// VerifyConnection through the ConnectionState it receives; SNI is
// still suppressed for IPs by crypto/tls. When cfg.ServerName is set
// it wins untouched, as does an explicit identity-prefix check (the
// callback ignores the dial name then). dial is the plain TCP dialer
// (a transport's DialContext); nil uses a default net.Dialer. Per
// net/http semantics DialTLSContext serves non-proxied HTTPS requests;
// proxied requests keep using the transport's TLSClientConfig, where
// a verified IP target with no ServerName still fails closed.
// handshakeTimeout bounds the handshake the way a transport's
// TLSHandshakeTimeout bounds its own (which no longer applies once
// DialTLSContext is set); zero means no bound beyond ctx. Callers
// pass their transport's TLSHandshakeTimeout to preserve it.
func DialTLSContext(cfg *tls.Config, dial func(ctx context.Context, network, addr string) (net.Conn, error), handshakeTimeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if cfg == nil {
		return func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("tlsprofile: DialTLSContext requires a non-nil tls.Config")
		}
	}
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		clone := cfg.Clone()
		if clone.ServerName == "" {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			clone.ServerName = host
			if verify := clone.VerifyConnection; verify != nil {
				clone.VerifyConnection = func(state tls.ConnectionState) error {
					if state.ServerName == "" {
						state.ServerName = host
					}
					return verify(state)
				}
			}
		}
		raw, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if handshakeTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, handshakeTimeout)
			defer cancel()
		}
		conn := tls.Client(raw, clone)
		if err := conn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return conn, nil
	}
}

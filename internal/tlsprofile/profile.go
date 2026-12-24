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
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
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
	// CipherSuites configures TLS 1.2 only, so under a TLS 1.3 floor
	// the list is inert. It is still accepted: existing coordinator
	// and EPP configurations set both (the floor is what skips the
	// HTTP/2 cipher requirement), and rejecting the combination
	// would break those deployments at startup for a field that
	// cannot weaken the channel. The secure-suite check below still
	// runs, so an insecure suite is rejected at any floor.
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

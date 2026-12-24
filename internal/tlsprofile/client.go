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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"time"
)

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

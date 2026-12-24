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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"
)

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

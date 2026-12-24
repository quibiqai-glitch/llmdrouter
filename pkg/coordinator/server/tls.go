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

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	tlsutil "github.com/llm-d/llm-d-router/internal/tls"
	"github.com/llm-d/llm-d-router/internal/tlsprofile"
)

// tlsProfile holds the parsed form of the TLS version and cipher suite
// configuration.
type tlsProfile struct {
	minVersion   uint16
	cipherSuites []uint16
}

// parseTLSProfile resolves TLS version and cipher suite names to their crypto/tls values.
// An empty version uses TLS 1.2. A version below TLS 1.2 is rejected.
// An empty suite list uses the crypto/tls default.
func parseTLSProfile(minVersion string, cipherSuites []string) (tlsProfile, error) {
	profile := tlsProfile{minVersion: tls.VersionTLS12}
	version, err := tlsutil.ParseTLSVersion(minVersion)
	if err != nil {
		return tlsProfile{}, err
	}
	if version != 0 {
		profile.minVersion = version
	}
	suites, err := tlsutil.ParseCipherSuites(cipherSuites)
	if err != nil {
		return tlsProfile{}, err
	}
	// net/http's HTTP/2 server refuses to start without one of these when
	// TLS 1.2 is allowed, so reject the list here instead of at Serve.
	if len(suites) > 0 && profile.minVersion < tls.VersionTLS13 &&
		!slices.Contains(suites, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256) &&
		!slices.Contains(suites, tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256) {
		return tlsProfile{}, errors.New("invalid tls-cipher-suites: HTTP/2 requires TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 or TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256")
	}
	profile.cipherSuites = suites
	return profile, nil
}

// listenerTLSConfig builds the TLS configuration for the inference listener
// through the shared tlsprofile (RFC-06.2 slice-3, row 4). With a
// certificate directory the key pair is loaded from tls.crt and tls.key
// and rotation is picked up without a restart (stat per handshake; a
// failed reload fails that handshake closed and retries on the next,
// where the old fsnotify reloader kept serving the previous certificate).
// Without it, a self-signed certificate is generated, which is often used
// for testing. No client CA is configured on this listener today, so
// client authentication stays accept-any: no default is flipped.
// parseTLSProfile already rejects a configured version below TLS 1.2;
// the profile floor is TLS 1.2 and only ever upgrades it.
func (s *Server) listenerTLSConfig(_ context.Context) (*tls.Config, error) {
	src := tlsprofile.Source{
		CipherSuites: s.tls.cipherSuites,
	}
	// Only an upgrade is passed through: the profile floor is TLS 1.2,
	// exactly the legacy clamp.
	if s.tls.minVersion > tls.VersionTLS12 {
		src.MinVersion = s.tls.minVersion
	}
	if s.certPath == "" {
		cert, err := tlsutil.CreateSelfSignedTLSCertificate(serverLog)
		if err != nil {
			return nil, fmt.Errorf("create self-signed certificate: %w", err)
		}
		src.Leaf = &cert
		return src.ListenerConfig()
	}

	src.CertFile = filepath.Join(s.certPath, "tls.crt")
	src.KeyFile = filepath.Join(s.certPath, "tls.key")
	cfg, err := src.ListenerConfig()
	if err != nil {
		return nil, fmt.Errorf("load key pair from cert %q and key %q: %w", src.CertFile, src.KeyFile, err)
	}
	return cfg, nil
}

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
	"crypto/tls"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The runner's TLS overrides now build the listener config through the
// shared profile (listenerTLSConfig) instead of mutating a config in
// place; these tests assert the same observable contract the removed
// applyTLSOverrides had: configured minimum/ciphers land, the TLS 1.2
// floor clamps anything lower, and h2 ALPN is offered.
func TestListenerTLSConfigOverrides(t *testing.T) {
	tests := []struct {
		name             string
		minVersion       uint16
		cipherSuites     []uint16
		wantMinVersion   uint16
		wantCipherSuites []uint16
	}{
		{
			name:             "both set",
			minVersion:       tls.VersionTLS13,
			cipherSuites:     []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
			wantMinVersion:   tls.VersionTLS13,
			wantCipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
		},
		{
			name:           "only min version",
			minVersion:     tls.VersionTLS13,
			wantMinVersion: tls.VersionTLS13,
		},
		{
			name:             "only cipher suites",
			cipherSuites:     []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384},
			wantMinVersion:   tls.VersionTLS12,
			wantCipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384},
		},
		{
			name:           "neither set",
			wantMinVersion: tls.VersionTLS12,
		},
		{
			name:           "below minimum clamped to floor",
			minVersion:     tls.VersionTLS10,
			wantMinVersion: tls.VersionTLS12,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &ExtProcServerRunner{
				TLSMinVersion:   tt.minVersion,
				TLSCipherSuites: tt.cipherSuites,
			}
			cfg, err := runner.listenerTLSConfig(tls.Certificate{})
			require.NoError(t, err)
			require.Equal(t, tt.wantMinVersion, cfg.MinVersion)
			require.Equal(t, tt.wantCipherSuites, cfg.CipherSuites)
			require.Equal(t, []string{"h2"}, cfg.NextProtos)
		})
	}
}

// A client CA file on the runner turns on client certificate
// verification. Without one the listener keeps accepting any client,
// which is the default.
func TestListenerTLSConfigClientCA(t *testing.T) {
	cfg, err := (&ExtProcServerRunner{}).listenerTLSConfig(tls.Certificate{})
	require.NoError(t, err)
	require.Nil(t, cfg.ClientCAs)
	require.Equal(t, tls.NoClientCert, cfg.ClientAuth)
	require.Nil(t, cfg.VerifyConnection)

	caPath := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caPath, newTestClientCA(t).caPEM, 0o600))
	cfg, err = (&ExtProcServerRunner{ClientCAFile: caPath}).listenerTLSConfig(tls.Certificate{})
	require.NoError(t, err)
	require.Equal(t, tls.RequireAndVerifyClientCert, cfg.ClientAuth)
	require.NotNil(t, cfg.VerifyConnection,
		"client chain must be re-verified against the current bundle per handshake")
	// Acceptable-CA hints are resolved per handshake so CA rotation
	// lands without a restart.
	require.NotNil(t, cfg.GetConfigForClient)
	perHandshake, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	require.NotNil(t, perHandshake.ClientCAs)
}

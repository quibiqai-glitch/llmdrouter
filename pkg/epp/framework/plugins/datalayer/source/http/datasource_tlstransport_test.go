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

package http

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the shared TLS profile shape on TLSTransport, the
// surface the router backend calls.
func TestTLSTransport_ProfileInside(t *testing.T) {
	// System-roots mode: verification on, callback re-verifies, and
	// no rotating wrapper without a leaf or CA bundle.
	tr := baseTransport.Clone()
	rt, cw, err := TLSTransport(tr, TLSOptions{})
	require.NoError(t, err)
	assert.Nil(t, cw)
	assert.Same(t, tr, rt)
	require.NotNil(t, tr.TLSClientConfig)
	assert.False(t, tr.TLSClientConfig.InsecureSkipVerify)
	assert.NotNil(t, tr.TLSClientConfig.VerifyConnection)
	assert.Equal(t, uint16(tls.VersionTLS12), tr.TLSClientConfig.MinVersion)
	assert.NotNil(t, tr.DialTLSContext)
	// ALPN stays unset unless the caller attempts HTTP/2: offering
	// h2 on a transport that cannot speak it breaks scrapes.
	assert.Empty(t, tr.TLSClientConfig.NextProtos)

	// Explicit skip mode carries no callback and does not pretend
	// to verify.
	tr = baseTransport.Clone()
	_, _, err = TLSTransport(tr, TLSOptions{SkipVerify: true})
	require.NoError(t, err)
	assert.True(t, tr.TLSClientConfig.InsecureSkipVerify)
	assert.Nil(t, tr.TLSClientConfig.VerifyConnection)
}

func TestTLSTransport_ForceAttemptHTTP2SetsALPN(t *testing.T) {
	// cmd/router's backend transport sets ForceAttemptHTTP2 for its
	// gRPC leg; the profile config must offer h2 there.
	tr := baseTransport.Clone()
	tr.ForceAttemptHTTP2 = true
	_, _, err := TLSTransport(tr, TLSOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"h2", "http/1.1"}, tr.TLSClientConfig.NextProtos)
}

func TestTLSTransport_ClientCertPairRequired(t *testing.T) {
	_, _, err := TLSTransport(baseTransport.Clone(), TLSOptions{ClientCertPath: "/tmp/leaf.crt"})
	assert.ErrorIs(t, err, ErrLoadClientCert)
}

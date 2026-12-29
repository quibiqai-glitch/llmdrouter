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
	"testing"
)

var benchSink *tls.Config

// ClientConfig is built once per dialer, not per connection; this
// benchmark pins its construction cost so a future per-handshake
// caller cannot silently turn it into a hot path.
func BenchmarkClientConfigSystemRoots(b *testing.B) {
	src := Source{SystemRoots: true, ServerName: "epp.example.com"}
	b.ReportAllocs()
	for b.Loop() {
		cfg, err := src.ClientConfig()
		if err != nil {
			b.Fatal(err)
		}
		benchSink = cfg
	}
}

func BenchmarkValidateClient(b *testing.B) {
	src := Source{
		SystemRoots:        true,
		ServerName:         "epp.example.com",
		AllowedURIPrefixes: []string{"spiffe://cluster.local/ns/llm-d/sa/epp"},
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := src.ValidateClient(); err != nil {
			b.Fatal(err)
		}
	}
}

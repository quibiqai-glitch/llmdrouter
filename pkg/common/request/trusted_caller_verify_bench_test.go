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

package request

import (
	"bytes"
	"fmt"
	"testing"
	"time"
)

// This file uses only the public constructor and SignAt/VerifyAt so CI can
// copy it unchanged onto the base revision and measure before/after with
// the identical harness.

var benchSink error

func BenchmarkTrustedCallerAuthVerify(b *testing.B) {
	now := time.Unix(1_700_000_000, 0)
	body := bytes.Repeat([]byte("x"), 256)
	for _, c := range []struct {
		nKeys int
		match string
	}{{1, "first"}, {2, "first"}, {8, "first"}, {8, "last"}, {8, "none"}} {
		keys := make([][]byte, c.nKeys)
		for i := range keys {
			keys[i] = bytes.Repeat([]byte{byte('a' + i)}, 48)
		}
		auth, err := NewTrustedCallerAuth(keys, 0)
		if err != nil {
			b.Fatal(err)
		}
		signKey := keys[0]
		if c.match == "last" {
			signKey = keys[c.nKeys-1]
		} else if c.match == "none" {
			signKey = bytes.Repeat([]byte("z"), 48)
		}
		signer, err := NewTrustedCallerAuth([][]byte{signKey}, 0)
		if err != nil {
			b.Fatal(err)
		}
		header := signer.SignAt("decode", now, body)
		verr := auth.VerifyAt(header, "decode", body, now)
		if (c.match == "none") != (verr != nil) {
			b.Fatalf("keys=%d match=%s verify err=%v", c.nKeys, c.match, verr)
		}
		b.Run(fmt.Sprintf("keys=%d/match=%s", c.nKeys, c.match), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchSink = auth.VerifyAt(header, "decode", body, now)
			}
		})
	}
}

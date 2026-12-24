/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package request

// Benchmark harness comparing the current trusted-caller verification
// against a stack-buffer reference implementation kept in this test file.
// The reference is measurement-only: it is not production code and must
// not be promoted without a separate security review. It uses checked
// buffer fits with a streaming fallback for oversized inputs, asserts
// expected errors (not just pin/reference agreement), and benches both
// verify and sign at the same entry point.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	benchAuthErrSink error
	benchAuthStrSink string
)

// computeMACReference: stack fast path when inner fits [256]byte, else
// streaming fallback (allocs allowed there; correctness > allocs).
// Fit: 64 ipad + len(domain)+1 + len(ts)+1 + len(len(profile))+1 +
// len(profile)+1 + 32 digest + len(routing) <= 256.
func computeMACReference(key []byte, ts int64, profile string, bodyDigest [32]byte, routingHeaders string) [32]byte {
	var keyBlock [64]byte
	if len(key) > 64 {
		h := sha256.Sum256(key)
		copy(keyBlock[:], h[:])
	} else {
		copy(keyBlock[:], key)
	}
	var num [20]byte
	tsStr := strconv.AppendInt(num[:0], ts, 10)
	var num2 [20]byte
	lenStr := strconv.AppendInt(num2[:0], int64(len(profile)), 10)
	innerLen := 64 + len(trustedCallerAuthDomain) + 1 + len(tsStr) + 1 +
		len(lenStr) + 1 + len(profile) + 1 + 32 + len(routingHeaders)
	var innerSum [32]byte
	if innerLen <= 256 {
		var inner [256]byte
		n := 0
		for i := 0; i < 64; i++ {
			inner[n] = keyBlock[i] ^ 0x36
			n++
		}
		n += copy(inner[n:], trustedCallerAuthDomain)
		inner[n] = 0
		n++
		n += copy(inner[n:], tsStr)
		inner[n] = 0
		n++
		n += copy(inner[n:], lenStr)
		inner[n] = ':'
		n++
		n += copy(inner[n:], profile)
		inner[n] = 0
		n++
		n += copy(inner[n:], bodyDigest[:])
		n += copy(inner[n:], routingHeaders)
		innerSum = sha256.Sum256(inner[:n])
	} else {
		h := sha256.New()
		var ipad [64]byte
		for i := 0; i < 64; i++ {
			ipad[i] = keyBlock[i] ^ 0x36
		}
		h.Write(ipad[:])
		h.Write([]byte(trustedCallerAuthDomain))
		h.Write([]byte{0})
		h.Write(tsStr)
		h.Write([]byte{0})
		h.Write(lenStr)
		h.Write([]byte{':'})
		h.Write([]byte(profile))
		h.Write([]byte{0})
		h.Write(bodyDigest[:])
		h.Write([]byte(routingHeaders))
		copy(innerSum[:], h.Sum(nil))
	}
	var outer [96]byte
	for i := 0; i < 64; i++ {
		outer[i] = keyBlock[i] ^ 0x5c
	}
	copy(outer[64:], innerSum[:])
	return sha256.Sum256(outer[:])
}

func (a *TrustedCallerAuth) verifyAtReference(headerValue, eppProfile string, body []byte, now time.Time, routingHeaders string) error {
	trimmed := strings.TrimSpace(headerValue)
	if trimmed == "" {
		return ErrTrustedCallerAuthMissing
	}
	rest, ok := strings.CutPrefix(trimmed, trustedCallerAuthVersionPrefix)
	if !ok {
		return ErrTrustedCallerAuthMalformed
	}
	tsStr, macHex, ok := strings.Cut(rest, ".")
	if !ok || tsStr == "" || len(macHex) != 64 {
		return ErrTrustedCallerAuthMalformed
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return ErrTrustedCallerAuthMalformed
	}
	var tsBuf [20]byte
	if string(strconv.AppendInt(tsBuf[:0], ts, 10)) != tsStr {
		return ErrTrustedCallerAuthMalformed
	}
	var gotMAC [32]byte
	invalid := byte(0)
	for i := 0; i < 32; i++ {
		var hv, lv byte
		hi, lo := macHex[2*i], macHex[2*i+1]
		switch {
		case hi >= '0' && hi <= '9':
			hv = hi - '0'
		case hi >= 'a' && hi <= 'f':
			hv = hi - 'a' + 10
		case hi >= 'A' && hi <= 'F':
			hv = hi - 'A' + 10
		default:
			invalid = 1
		}
		switch {
		case lo >= '0' && lo <= '9':
			lv = lo - '0'
		case lo >= 'a' && lo <= 'f':
			lv = lo - 'a' + 10
		case lo >= 'A' && lo <= 'F':
			lv = lo - 'A' + 10
		default:
			invalid = 1
		}
		gotMAC[i] = hv<<4 | lv
	}
	if invalid != 0 {
		return ErrTrustedCallerAuthMalformed
	}
	nowSec := time.Unix(now.Unix(), 0)
	tsTime := time.Unix(ts, 0)
	if tsTime.Before(nowSec.Add(-a.maxSkew)) || tsTime.After(nowSec.Add(a.maxSkew)) {
		return ErrTrustedCallerAuthExpired
	}
	bodyDigest := sha256.Sum256(body)
	profile := strings.TrimSpace(eppProfile)
	// Check every key so the matching slot is not observable from
	// how many MACs are computed.
	matched := false
	for _, key := range a.keys {
		expected := computeMACReference(key, ts, profile, bodyDigest, routingHeaders)
		matched = hmac.Equal(gotMAC[:], expected[:]) || matched
	}
	if matched {
		return nil
	}
	return ErrTrustedCallerAuthInvalid
}

// signAtReference: 1 alloc (returned string) if header format guess is right;
// equivalence test below falsifies the guess against pin SignAt.
func (a *TrustedCallerAuth) signAtReference(profile string, now time.Time, body []byte) string {
	digest := sha256.Sum256(body)
	mac := computeMACReference(a.keys[0], now.Unix(), strings.TrimSpace(profile), digest, "")
	const hexd = "0123456789abcdef"
	var buf [128]byte
	n := copy(buf[:], trustedCallerAuthVersionPrefix)
	n += copy(buf[n:], strconv.AppendInt(buf[n:n], now.Unix(), 10))
	buf[n] = '.'
	n++
	for _, b := range mac {
		buf[n] = hexd[b>>4]
		buf[n+1] = hexd[b&0xf]
		n += 2
	}
	return string(buf[:n])
}

func TestVerifyAtReferenceExpected(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("hello-body")
	header := one.SignAt("decode", now, body)
	if got := one.signAtReference("decode", now, body); got != header {
		t.Errorf("sign ref mismatch: pin=%q ref=%q", header, got)
	}
	longProfile := strings.Repeat("p", 512)
	longHeader := one.SignAt(longProfile, now, body)
	// Boundary fit: inner=136+len(profile) (ts 10 digits, domain 23,
	// lenStr 3) => 120 exact-fit stack, 121 streaming fallback.
	// Routing: inner=140+len(routing) (profile "decode") => 116/117.
	prof120, prof121 := strings.Repeat("p", 120), strings.Repeat("p", 121)
	rout116, rout117 := strings.Repeat("r", 116), strings.Repeat("r", 117)
	rout512 := strings.Repeat("r", 512)
	emptyHdr := one.SignAt("", now, body)
	nulProf := "a:b\x00c"
	nulHdr := one.SignAt(nulProf, now, body)
	vecs := []struct {
		name, hdr, profile string
		body               []byte
		at                 time.Time
		routing            string
		want               error
	}{
		{"valid", header, "decode", body, now, "", nil},
		{"invalid-body", header, "decode", []byte("other"), now, "", ErrTrustedCallerAuthInvalid},
		{"expired", header, "decode", body, now.Add(3600 * time.Second), "", ErrTrustedCallerAuthExpired},
		{"missing", "", "decode", body, now, "", ErrTrustedCallerAuthMissing},
		{"non-hex", header[:len(header)-64] + strings.Repeat("z", 64), "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"long-profile-valid", longHeader, longProfile, body, now, "", nil},
		{"long-profile-wrong", longHeader, longProfile + "x", body, now, "", ErrTrustedCallerAuthInvalid},
		{"long-routing-invalid", header, "decode", body, now, strings.Repeat("r", 512), ErrTrustedCallerAuthInvalid},
		{"long-routing-valid", one.signAt("decode", now, rout512, body), "decode", body, now, rout512, nil},
		{"long-routing-valid-wrong", one.signAt("decode", now, rout512, body), "decode", body, now, rout512 + "x", ErrTrustedCallerAuthInvalid},
		{"fit256-profile", one.SignAt(prof120, now, body), prof120, body, now, "", nil},
		{"fit257-profile", one.SignAt(prof121, now, body), prof121, body, now, "", nil},
		{"fit256-routing", one.signAt("decode", now, rout116, body), "decode", body, now, rout116, nil},
		{"fit257-routing", one.signAt("decode", now, rout117, body), "decode", body, now, rout117, nil},
		{"uppercase-hex", header[:len(header)-64] + strings.ToUpper(header[len(header)-64:]), "decode", body, now, "", nil},
		{"leading-zero-ts", "v1=0" + header[3:], "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"extra-dot", header + ".0", "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"skew-plus60", header, "decode", body, now.Add(60 * time.Second), "", nil},
		{"skew-plus61", header, "decode", body, now.Add(61 * time.Second), "", ErrTrustedCallerAuthExpired},
		{"skew-minus60", header, "decode", body, now.Add(-60 * time.Second), "", nil},
		{"skew-minus61", header, "decode", body, now.Add(-61 * time.Second), "", ErrTrustedCallerAuthExpired},
		{"empty-profile", emptyHdr, "", body, now, "", nil},
		{"profile-trimmed", header, " decode ", body, now, "", nil},
		{"nul-colon-profile", nulHdr, nulProf, body, now, "", nil},
		{"expired-and-invalid", header, "decode", []byte("other"), now.Add(3600 * time.Second), "", ErrTrustedCallerAuthExpired},
	}
	for _, v := range vecs {
		pin := one.verifyAt(v.hdr, v.profile, v.body, v.at, v.routing)
		got := one.verifyAtReference(v.hdr, v.profile, v.body, v.at, v.routing)
		if !errors.Is(pin, v.want) || !errors.Is(got, v.want) {
			t.Errorf("%s: want=%v pin=%v ref=%v", v.name, v.want, pin, got)
		}
	}
	// Key lengths: 32 min, 64 blocksize, 65/128 hashed-first (>64 branch).
	for _, klen := range []int{32, 64, 65, 128} {
		auth, err := NewTrustedCallerAuth([][]byte{bytes.Repeat([]byte("k"), klen)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		hdr := auth.SignAt("decode", now, body)
		if got := auth.signAtReference("decode", now, body); got != hdr {
			t.Errorf("keylen %d sign mismatch pin=%q ref=%q", klen, hdr, got)
		}
		if err := auth.verifyAtReference(hdr, "decode", body, now, ""); err != nil {
			t.Errorf("keylen %d verify ref: %v", klen, err)
		}
	}
	// Multi-key: header signed by second key must verify (rotation).
	two, err := NewTrustedCallerAuth([][]byte{bytes.Repeat([]byte("x"), 32), []byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := two.verifyAtReference(header, "decode", body, now, ""); err != nil {
		t.Errorf("multi-key second hit ref: %v", err)
	}
}

// Alloc gate independent of bench-host noise: Verify ref 0, Sign ref 1
// (returned string). Pin measured 14/16 allocs in CI v1 evidence.
func TestVerifyAtReferenceAllocs(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("x"), 1<<10)
	header := one.SignAt("decode", now, body)
	if n := testing.AllocsPerRun(100, func() {
		benchAuthErrSink = one.verifyAtReference(header, "decode", body, now, "")
	}); n != 0 {
		t.Errorf("verifyAtReference allocs/run=%v want 0", n)
	}
	if n := testing.AllocsPerRun(100, func() {
		benchAuthStrSink = one.signAtReference("decode", now, body)
	}); n != 1 {
		t.Errorf("signAtReference allocs/run=%v want 1", n)
	}
}

// Multi-key slot parity: match in first vs last slot must both
// verify at 0 allocs; the benchmark below measures the time side.
func TestVerifyAtReferenceMultiKeySlots(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	keys := make([][]byte, 8)
	for i := range keys {
		keys[i] = bytes.Repeat([]byte{byte('a' + i)}, 32)
	}
	auth, err := NewTrustedCallerAuth(keys, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("x"), 1<<10)
	for _, slot := range []int{0, 7} {
		signer, err := NewTrustedCallerAuth([][]byte{keys[slot]}, 0)
		if err != nil {
			t.Fatal(err)
		}
		header := signer.SignAt("decode", now, body)
		if err := auth.verifyAtReference(header, "decode", body, now, ""); err != nil {
			t.Errorf("slot %d verify ref: %v", slot, err)
		}
		if n := testing.AllocsPerRun(100, func() {
			benchAuthErrSink = auth.verifyAtReference(header, "decode", body, now, "")
		}); n != 0 {
			t.Errorf("slot %d verifyAtReference allocs/run=%v want 0", slot, n)
		}
	}
}

func BenchmarkTrustedCallerAuthReferenceMultiKey(b *testing.B) {
	now := time.Unix(1_700_000_000, 0)
	keys := make([][]byte, 8)
	for i := range keys {
		keys[i] = bytes.Repeat([]byte{byte('a' + i)}, 32)
	}
	auth, err := NewTrustedCallerAuth(keys, 0)
	if err != nil {
		b.Fatal(err)
	}
	body := bytes.Repeat([]byte("x"), 1<<10)
	for _, slot := range []int{0, 7} {
		signer, err := NewTrustedCallerAuth([][]byte{keys[slot]}, 0)
		if err != nil {
			b.Fatal(err)
		}
		header := signer.SignAt("decode", now, body)
		name := "MatchFirst"
		if slot == 7 {
			name = "MatchLast"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchAuthErrSink = auth.verifyAtReference(header, "decode", body, now, "")
			}
		})
	}
}

func BenchmarkTrustedCallerAuthReference(b *testing.B) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		size int
	}{{"Body1KiB", 1 << 10}, {"Body64KiB", 64 << 10}} {
		body := bytes.Repeat([]byte("x"), tc.size)
		header := one.SignAt("decode", now, body)
		b.Run(tc.name+"/VerifyInnerPin", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchAuthErrSink = one.verifyAt(header, "decode", body, now, "")
			}
		})
		b.Run(tc.name+"/VerifyInnerReference", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchAuthErrSink = one.verifyAtReference(header, "decode", body, now, "")
			}
		})
		b.Run(tc.name+"/SignPin", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchAuthStrSink = one.SignAt("decode", now, body)
			}
		})
		b.Run(tc.name+"/SignReference", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchAuthStrSink = one.signAtReference("decode", now, body)
			}
		})
	}
}

// ---- Additional routing wrappers, segments, extreme ts,
// ordering, concurrency, differential fuzz, multi-key/invalid/long
// alloc+bench leaves. Harness only; counted/proven/ready stay 0/0/0.

func (a *TrustedCallerAuth) signAtRoutingReference(profile string, now time.Time, routing string, body []byte) string {
	digest := sha256.Sum256(body)
	mac := computeMACReference(a.keys[0], now.Unix(), strings.TrimSpace(profile), digest, routing)
	const hexd = "0123456789abcdef"
	var buf [128]byte
	n := copy(buf[:], trustedCallerAuthVersionPrefix)
	n += copy(buf[n:], strconv.AppendInt(buf[n:n], now.Unix(), 10))
	buf[n] = '.'
	n++
	for _, b := range mac {
		buf[n] = hexd[b>>4]
		buf[n+1] = hexd[b&0xf]
		n += 2
	}
	return string(buf[:n])
}

func (a *TrustedCallerAuth) verifyRoutingReference(proof, profile string, body []byte, now time.Time) (url.Values, error) {
	headers, signature, ok := strings.Cut(proof, ";")
	if !ok || headers == "" {
		return nil, ErrTrustedCallerAuthMalformed
	}
	if err := a.verifyAtReference(signature, profile, body, now, headers); err != nil {
		return nil, err
	}
	return url.ParseQuery(headers)
}

func TestVerifyAtReferenceVectors(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("hello-body")
	header := one.SignAt("decode", now, body)
	mac := header[len(header)-64:]
	zeros := strings.Repeat("0", 64)
	spacedHdr := one.SignAt("de code", now, body)
	semiRouting := "a=b;c=d"
	vecs := []struct {
		name, hdr, profile string
		body               []byte
		at                 time.Time
		routing            string
		want               error
	}{
		{"negative-ts", "v1=-1." + zeros, "decode", body, now, "", ErrTrustedCallerAuthExpired},
		{"max-ts", "v1=9223372036854775807." + zeros, "decode", body, now, "", ErrTrustedCallerAuthExpired},
		{"min-ts", "v1=-9223372036854775808." + zeros, "decode", body, now, "", ErrTrustedCallerAuthExpired},
		{"plus-ts", "v1=+1700000000." + mac, "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"space-ts", "v1=1700000000 ." + mac, "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"outer-trim", "  " + header + " \t", "decode", body, now, "", nil},
		{"wrong-version", "v2=" + header[3:], "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"mac-63", header[:len(header)-1], "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"mac-65", header + "0", "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"malformed-and-expired", "v1=1." + strings.Repeat("z", 64), "decode", body, now, "", ErrTrustedCallerAuthMalformed},
		{"profile-case", header, "Decode", body, now, "", ErrTrustedCallerAuthInvalid},
		{"profile-inner-space", spacedHdr, "de code", body, now, "", nil},
		{"profile-inner-space2", spacedHdr, "de  code", body, now, "", ErrTrustedCallerAuthInvalid},
		{"routing-semicolon-inner", one.signAt("decode", now, semiRouting, body), "decode", body, now, semiRouting, nil},
		{"empty-body-nil", one.SignAt("decode", now, []byte{}), "decode", nil, now, "", nil},
		{"now-nanos-trunc", header, "decode", body, now.Add(999 * time.Millisecond), "", nil},
		{"ts-9digit", one.SignAt("decode", time.Unix(999_999_999, 0), body), "decode", body, time.Unix(999_999_999, 0), "", nil},
		{"ts-10digit", one.SignAt("decode", time.Unix(1_000_000_000, 0), body), "decode", body, time.Unix(1_000_000_000, 0), "", nil},
	}
	for _, v := range vecs {
		pin := one.verifyAt(v.hdr, v.profile, v.body, v.at, v.routing)
		got := one.verifyAtReference(v.hdr, v.profile, v.body, v.at, v.routing)
		if !errors.Is(pin, v.want) || !errors.Is(got, v.want) {
			t.Errorf("%s: want=%v pin=%v ref=%v", v.name, v.want, pin, got)
		}
	}
	// Profile-length digit boundaries change lenStr width in the MAC input.
	for _, plen := range []int{9, 10, 99, 100} {
		p := strings.Repeat("p", plen)
		h := one.SignAt(p, now, body)
		if got := one.signAtReference(p, now, body); got != h {
			t.Errorf("plen %d sign mismatch", plen)
		}
		if err := one.verifyAtReference(h, p, body, now, ""); err != nil {
			t.Errorf("plen %d verify ref: %v", plen, err)
		}
	}
	// Minimum skew (1s) boundary, both directions.
	tight, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		off  time.Duration
		want error
	}{{time.Second, nil}, {2 * time.Second, ErrTrustedCallerAuthExpired},
		{-time.Second, nil}, {-2 * time.Second, ErrTrustedCallerAuthExpired}} {
		if got := tight.verifyAtReference(header, "decode", body, now.Add(d.off), ""); !errors.Is(got, d.want) {
			t.Errorf("tight skew %v: want=%v ref=%v", d.off, d.want, got)
		}
	}
}

func TestSignReferenceSegmentsRouting(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Multi-segment digest = digest of concatenation (computeBodyDigest).
	segPin := one.SignAt("decode", now, []byte("hello-"), []byte{}, []byte("body"))
	if got := one.signAtReference("decode", now, []byte("hello-body")); got != segPin {
		t.Errorf("segment sign mismatch pin=%q ref=%q", segPin, got)
	}
	if got, want := one.signAtReference("decode", now, nil), one.SignAt("decode", now); got != want {
		t.Errorf("zero-segment sign mismatch pin=%q ref=%q", want, got)
	}
	if got, want := one.signAtReference(" decode ", now, []byte("b")), one.SignAt(" decode ", now, []byte("b")); got != want {
		t.Errorf("trim sign mismatch pin=%q ref=%q", want, got)
	}
	// Routing wrapper: ref sign inner == pin signAt(routing); wrapper
	// verify mirrors pin VerifyRoutingHeaders parse/order at fixed clock.
	routing := "x-route=a%20b&y=1"
	body := []byte("hello-body")
	if got, want := one.signAtRoutingReference("decode", now, routing, body),
		one.signAt("decode", now, routing, body); got != want {
		t.Errorf("routing sign mismatch pin=%q ref=%q", want, got)
	}
	proof := routing + ";" + one.signAtRoutingReference("decode", now, routing, body)
	vals, err := one.verifyRoutingReference(proof, "decode", body, now)
	if err != nil || vals.Get("x-route") != "a b" || vals.Get("y") != "1" {
		t.Errorf("routing verify ref vals=%v err=%v", vals, err)
	}
	badQuery := "%zz=1"
	badProof := badQuery + ";" + one.signAt("decode", now, badQuery, body)
	for _, tc := range []struct{ name, proof string }{
		{"no-semicolon", one.SignAt("decode", now, body)},
		{"empty-headers", ";" + one.SignAt("decode", now, body)},
		{"tampered-routing", "x-route=evil&y=1;" + one.signAtRoutingReference("decode", now, routing, body)},
		{"extra-semicolon", proof + ";extra"},
	} {
		if _, err := one.verifyRoutingReference(tc.proof, "decode", body, now); err == nil {
			t.Errorf("%s: ref routing verify unexpectedly nil", tc.name)
		}
	}
	// Valid MAC over unparsable query: ParseQuery error surfaces after MAC.
	if _, err := one.verifyRoutingReference(badProof, "decode", body, now); err == nil {
		t.Error("bad-query valid-MAC: ref routing verify unexpectedly nil")
	}
}

func TestVerifyAtReferenceRoutingAllocs(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	two, err := NewTrustedCallerAuth([][]byte{bytes.Repeat([]byte("x"), 32), []byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("x"), 1<<10)
	header := one.SignAt("decode", now, body)
	longProfile := strings.Repeat("p", 512)
	longHeader := one.SignAt(longProfile, now, body)
	cases := []struct {
		name string
		fn   func()
		want float64 // exact; -1 = log-only bound check below
	}{
		{"verify-2key-second", func() { benchAuthErrSink = two.verifyAtReference(header, "decode", body, now, "") }, 0},
		{"verify-invalid", func() { benchAuthErrSink = one.verifyAtReference(header, "decode", []byte("other"), now, "") }, 0},
		{"verify-expired", func() {
			benchAuthErrSink = one.verifyAtReference(header, "decode", body, now.Add(time.Hour), "")
		}, 0},
		{"verify-malformed", func() { benchAuthErrSink = one.verifyAtReference("junk", "decode", body, now, "") }, 0},
		{"verify-long-profile-fallback", func() {
			benchAuthErrSink = one.verifyAtReference(longHeader, longProfile, body, now, "")
		}, -1},
		{"pin-verify-long-profile", func() {
			benchAuthErrSink = one.verifyAt(longHeader, longProfile, body, now, "")
		}, -1},
	}
	for _, c := range cases {
		n := testing.AllocsPerRun(50, c.fn)
		t.Logf("%s allocs/run=%v", c.name, n)
		if c.want >= 0 && n != c.want {
			t.Errorf("%s allocs/run=%v want %v", c.name, n, c.want)
		}
		if c.want < 0 && n > 20 {
			t.Errorf("%s allocs/run=%v exceeds bound 20", c.name, n)
		}
	}
}

func TestVerifyAtReferenceConcurrent(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("hello-body")
	header := one.SignAt("decode", now, body)
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if err := one.verifyAtReference(header, "decode", body, now, ""); err != nil {
					errs <- err
					return
				}
				if one.signAtReference("decode", now, body) != header {
					errs <- errors.New("sign mismatch")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Differential fuzz: pin verifyAt vs ref on arbitrary header/profile/
// body/routing and clock offset; sign inner equality on same inputs.
// Lengths capped so a corpus entry cannot allocate unboundedly.
func FuzzVerifyAtReferenceDifferential(f *testing.F) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		f.Fatal(err)
	}
	valid := one.SignAt("decode", now, []byte("hello-body"))
	f.Add(valid, "decode", []byte("hello-body"), "", int64(0))
	f.Add("v1=-1."+strings.Repeat("0", 64), "decode", []byte("b"), "a=b", int64(3600))
	f.Add("", "", []byte{}, "", int64(-61))
	f.Add(valid, strings.Repeat("p", 512), []byte("hello-body"), strings.Repeat("r", 512), int64(61))
	f.Fuzz(func(t *testing.T, header, profile string, body []byte, routing string, offSec int64) {
		if len(header) > 800 || len(profile) > 800 || len(body) > 4096 || len(routing) > 800 {
			t.Skip()
		}
		if offSec > 1_000_000 || offSec < -1_000_000 {
			offSec %= 1_000_000
		}
		at := now.Add(time.Duration(offSec) * time.Second)
		pin := one.verifyAt(header, profile, body, at, routing)
		ref := one.verifyAtReference(header, profile, body, at, routing)
		if (pin == nil) != (ref == nil) || (pin != nil && !errors.Is(pin, ref)) {
			t.Fatalf("verify diverge pin=%v ref=%v hdr=%q profile=%q routing=%q off=%d",
				pin, ref, header, profile, routing, offSec)
		}
		if got, want := one.signAtRoutingReference(profile, now, routing, body),
			one.signAt(profile, now, routing, body); got != want {
			t.Fatalf("sign diverge pin=%q ref=%q profile=%q routing=%q", want, got, profile, routing)
		}
	})
}

func BenchmarkTrustedCallerAuthReferenceRouting(b *testing.B) {
	now := time.Unix(1_700_000_000, 0)
	one, err := NewTrustedCallerAuth([][]byte{[]byte(testCallerAuthKey1)}, 0)
	if err != nil {
		b.Fatal(err)
	}
	two, err := NewTrustedCallerAuth([][]byte{bytes.Repeat([]byte("x"), 32), []byte(testCallerAuthKey1)}, 0)
	if err != nil {
		b.Fatal(err)
	}
	body := bytes.Repeat([]byte("x"), 1<<10)
	header := one.SignAt("decode", now, body)
	longProfile := strings.Repeat("p", 512)
	longHeader := one.SignAt(longProfile, now, body)
	leaves := []struct {
		name string
		fn   func()
	}{
		{"Verify2KeySecondPin", func() { benchAuthErrSink = two.verifyAt(header, "decode", body, now, "") }},
		{"Verify2KeySecondReference", func() { benchAuthErrSink = two.verifyAtReference(header, "decode", body, now, "") }},
		{"VerifyInvalidPin", func() { benchAuthErrSink = one.verifyAt(header, "decode", []byte("other"), now, "") }},
		{"VerifyInvalidReference", func() { benchAuthErrSink = one.verifyAtReference(header, "decode", []byte("other"), now, "") }},
		{"VerifyLongProfilePin", func() { benchAuthErrSink = one.verifyAt(longHeader, longProfile, body, now, "") }},
		{"VerifyLongProfileReference", func() {
			benchAuthErrSink = one.verifyAtReference(longHeader, longProfile, body, now, "")
		}},
	}
	for _, l := range leaves {
		b.Run(l.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				l.fn()
			}
		})
	}
}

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
	"encoding/json"
	"math"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestParseTokenIDs(t *testing.T) {
	tests := []struct {
		name   string
		values []any
		want   []uint32
		errOK  bool
	}{
		{name: "empty", values: []any{}, want: []uint32{}},
		{name: "float64 decoded", values: []any{float64(1), float64(32000)}, want: []uint32{1, 32000}},
		{name: "json.Number decoded", values: []any{json.Number("1"), json.Number("32000")}, want: []uint32{1, 32000}},
		{name: "json.Number decimal form", values: []any{json.Number("5.0")}, want: []uint32{5}},
		{name: "in-process int", values: []any{7}, want: []uint32{7}},
		{name: "in-process int64", values: []any{int64(11)}, want: []uint32{11}},
		{name: "negative rejected", values: []any{float64(-1)}, errOK: true},
		{name: "non-integral rejected", values: []any{float64(1.5)}, errOK: true},
		{name: "NaN rejected", values: []any{math.NaN()}, errOK: true},
		{name: "+Inf rejected", values: []any{math.Inf(1)}, errOK: true},
		{name: "-Inf rejected", values: []any{math.Inf(-1)}, errOK: true},
		{name: "string rejected", values: []any{"1"}, errOK: true},
		{name: "above uint32 rejected", values: []any{float64(5000000000)}, errOK: true},
		{name: "max uint32 accepted", values: []any{float64(math.MaxUint32)}, want: []uint32{math.MaxUint32}},
		{name: "max uint32 plus one rejected", values: []any{float64(math.MaxUint32) + 1}, errOK: true},
		{name: "one bad element fails the array", values: []any{float64(1), "x"}, errOK: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseTokenIDs(tt.values)
			if tt.errOK {
				if err == nil {
					t.Fatalf("ParseTokenIDs(%v) = %v, want error", tt.values, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTokenIDs(%v) error = %v", tt.values, err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("ParseTokenIDs(%v) = %v, want %v", tt.values, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("ParseTokenIDs(%v) = %v, want %v", tt.values, got, tt.want)
				}
			}
		})
	}
}

func TestParseTokenIDsNamesTheOffendingIndex(t *testing.T) {
	tests := []struct {
		name   string
		values []any
	}{
		{name: "not a number", values: []any{float64(1), float64(2), "x"}},
		{name: "above uint32", values: []any{float64(1), float64(2), float64(5000000000)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseTokenIDs(tt.values)
			if err == nil {
				t.Fatal("ParseTokenIDs expected an error")
			}
			if !strings.Contains(err.Error(), "index 2") {
				t.Fatalf("error should name index 2, got: %v", err)
			}
		})
	}
}

// TestParseTokenIDListParityWithDecoded pins the raw parser to the decoded
// oracle (json.Unmarshal into []any + ParseTokenIDs): same values, same
// error text. The corpus is the Cubic boundary/mutant set for this change:
// float forms a naive integer parser rejects (1e3, 100.0, -0), float64
// rounding at the uint32 and 2^53 boundaries, and heterogeneous tails a
// first-element-only shape check would accept.
func TestParseTokenIDListParityWithDecoded(t *testing.T) {
	corpus := []string{
		`[]`, `[0]`, `[1,2,3]`, `[4294967295]`, `[4294967296]`,
		`[1e2]`, `[100.0]`, `[-0]`, `[1E+3]`, `[1.5]`, `[-1]`,
		`["1"]`, `[[1]]`, `[true]`, `[null]`, `[{}]`,
		`[1,"a"]`, `["a",1]`, `[1,null]`, `[ 1 , 2 ]`,
		`[9007199254740992]`, `[9007199254740993]`,
		`[10000000000e-9]`, `[12345.000]`, `[0.0]`,
		`[2147483648]`, `[3000000000]`,
		// Float-form boundary set: exact-validator accepts (12345.0,
		// 1.2345e4, 1200.0, 0.001e5, 15-digit 999999999999999.0) and
		// fallback rounding parity (2^53, 2^63, subnormal, integral by
		// rounding, 16-digit, k' sign, trailing-zero counts). A
		// validator accepting a non-zero fraction, flipping the k'
		// sign, miscounting trailing zeros or fraction digits, dropping
		// the sign, or overflowing its accumulator fails here.
		`[12345.0]`, `[1.2345e4]`, `[-0.0]`, `[0e999]`, `[0e-999]`,
		`[-0e999]`, `[123450e-1]`, `[12345e-1]`, `[0.001e5]`,
		`[0.0001e3]`, `[1200.0]`, `[1.200e3]`, `[4294967295.0]`,
		`[4294967296.0]`, `[4294967295.5]`, `[9007199254740992.0]`,
		`[9007199254740993.0]`, `[999999999999999.0]`,
		`[9999999999999999.0]`, `[0.9999999999999999]`,
		`[0.99999999999999999]`, `[1.0000000000000001]`,
		`[4503599627370496.5]`, `[9223372036854775807]`,
		`[9223372036854775296]`, `[9223372036854775808]`,
		`[9.223372036854776e18]`, `[1e18]`, `[1e308]`,
		`[1.7976931348623157e308]`, `[5e-324]`, `[1e-323]`,
		`[2.5e-324]`, `[-5e-324]`, `[-12345.0]`,
		`[123456789012345678901234567890.0]`, `[ 12345.0 , 1e2 ]`,
		`[0e99999999999999999999]`,
		// Underflow boundary: the decoded oracle holds 1e-308/1e-320/
		// 5e-324 as non-integral (sub)normals and rounds 1e-324,
		// 2e-324, 1e-999 and -1e-999 to zero, which reads as token 0;
		// 3e-324 rounds up to the minimum subnormal. A raw read that
		// rejects underflow as a range error fails here.
		`[1e-308]`, `[1e-320]`, `[1e-324]`, `[2e-324]`, `[3e-324]`,
		`[1e-999]`, `[-1e-999]`,
		// Numbers the decoded oracle cannot unmarshal at all: overflow.
		`[1e999]`, `[1e309]`, `[1.8e308]`, `[-1e999]`,
		// Exact-integer accelerator rows, in the oracle corpus rather
		// than a hard-coded accept list so values above MaxInt on
		// 32-bit platforms keep oracle parity: scaled accepts and
		// fallthrough rejects, the 10^18 mantissa boundary, the
		// scaled-down overflow integer part, and the shift caps
		// (1e20 must not wrap a power of ten; a 20-digit fraction of
		// zeros is mantissa zero; a 20-digit fraction past the
		// mantissa cap falls through).
		`[1e0]`, `[10e-1]`, `[100e-2]`, `[0.000e10]`, `[1e+2]`, `[1E2]`,
		`[4294967295e0]`, `[4.294967295e9]`, `[42949672950e-1]`,
		`[1000000000000000000e-9]`, `[1e-1]`, `[12345.0001]`,
		`[4294967296e0]`, `[1e10]`, `[1e20]`,
		`[0.00000000000000000000]`, `[1.00000000000000000000]`,
	}
	for i, input := range corpus {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			var decoded []any
			if err := json.Unmarshal([]byte(input), &decoded); err != nil {
				// The oracle cannot hold this number; the raw parse
				// must reject it with the same unmarshal text.
				_, gotErr := ParseTokenIDList([]byte(input))
				if gotErr == nil || !strings.Contains(gotErr.Error(), "cannot unmarshal number") {
					t.Fatalf("ParseTokenIDList(%s) err = %v, want cannot-unmarshal rejection", input, gotErr)
				}
				return
			}
			want, wantErr := ParseTokenIDs(decoded)
			got, gotErr := ParseTokenIDList([]byte(input))
			if (wantErr == nil) != (gotErr == nil) {
				t.Fatalf("ParseTokenIDList(%s) err=%v, oracle err=%v", input, gotErr, wantErr)
			}
			if wantErr != nil {
				if gotErr.Error() != wantErr.Error() {
					t.Fatalf("ParseTokenIDList(%s) error %q, oracle %q", input, gotErr, wantErr)
				}
				return
			}
			if len(got) != len(want) {
				t.Fatalf("ParseTokenIDList(%s) = %v, oracle %v", input, got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("ParseTokenIDList(%s)[%d] = %d, oracle %d", input, i, got[i], want[i])
				}
			}
		})
	}
	// Inputs the decoded oracle cannot even unmarshal must still reject.
	for _, input := range []string{`[01]`, `[01.0]`, `[1.e3]`, `[1.0e3x]`, `[+1]`, `[1,]`, `"x"`, `123`, `null`, ``} {
		if _, err := ParseTokenIDList([]byte(input)); err == nil {
			t.Fatalf("ParseTokenIDList(%q) accepted, want error", input)
		}
	}
	// Exact error text on the float-form paths, including the
	// synthesized cannot-unmarshal text for out-of-range numbers.
	for input, want := range map[string]string{
		`[1e999]`:               "token id at index 0: json: cannot unmarshal number 1e999 into Go value of type interface {}",
		`[5e-324]`:              "token id at index 0: expected non-negative integer, got 5e-324",
		`[1.5]`:                 "token id at index 0: expected non-negative integer, got 1.5",
		`[-1.0]`:                "token id at index 0: expected non-negative integer, got -1",
		`[9223372036854775807]`: "token id at index 0: expected non-negative integer, got 9.223372036854776e+18",
		`[9007199254740993]`:    "token id at index 0 is above the uint32 range: 9007199254740992",
		`[4294967296.0]`:        "token id at index 0 is above the uint32 range: 4294967296",
	} {
		_, err := ParseTokenIDList([]byte(input))
		if err == nil || err.Error() != want {
			t.Fatalf("ParseTokenIDList(%s) err = %v, want %q", input, err, want)
		}
	}
	// Underflow to zero is accepted exactly as decoded: these read as
	// token 0 and classify as token arrays, not as range errors.
	for _, input := range []string{`[1e-324]`, `[0e-999]`, `[1e-999]`, `[-1e-999]`} {
		ids, err := ParseTokenIDList([]byte(input))
		if err != nil || len(ids) != 1 || ids[0] != 0 {
			t.Fatalf("ParseTokenIDList(%s) = %v, %v; want [0], nil", input, ids, err)
		}
		if IsExternalTextRoute(APITypeCompletions, json.RawMessage(input)) {
			t.Fatalf("raw classification of %s = external text, want token array", input)
		}
	}
	// Trailing data after the closing bracket is rejected; trailing
	// whitespace is not.
	for _, input := range []string{`[1]junk`, `[]junk`, `[1] [2]`, `[1],`, `[] []`} {
		if _, err := ParseTokenIDList([]byte(input)); err == nil {
			t.Fatalf("ParseTokenIDList(%q) accepted, want trailing data error", input)
		}
	}
	for _, input := range []string{"[1] \n\t", " [] "} {
		if _, err := ParseTokenIDList([]byte(input)); err != nil {
			t.Fatalf("ParseTokenIDList(%q) err = %v, want nil", input, err)
		}
	}
}

// TestParseTokenIDListCommaStringDoesNotAmplify pins the allocation bound:
// commas inside a rejected string element are not elements, so they must
// not size the result slice.
// TestParseExactFloatTokenID pins the accelerator directly: through
// ParseTokenIDList the caller loop rejects trailing junk either way, so
// only a direct call kills a mutant that drops the delimiter check, the
// leading-zero guard, or the final maxFastTokenID bound on the
// shift-down branch. Rejection is fallthrough, never an error.
func TestParseExactFloatTokenID(t *testing.T) {
	for input, want := range map[string]uint32{
		"12345.0,":                12345,
		"1.2345e4]":               12345,
		"0.00000000000000000000]": 0,
		"1000000000000000000e-9]": 1000000000,
		"10e-1,":                  1,
	} {
		id, end, ok := parseExactFloatTokenID([]byte(input), 0)
		if !ok || id != want || end != len(input)-1 {
			t.Fatalf("parseExactFloatTokenID(%q) = %d, %d, %v; want %d, %d, true", input, id, end, ok, want, len(input)-1)
		}
	}
	for _, input := range []string{
		"12345.0x",                // delimiter dropped
		"12345.0",                 // no delimiter before end of data
		"01.0]",                   // leading zero
		"1.]",                     // empty fraction digits
		"1.e3]",                   // empty fraction digits before exponent
		"1e]",                     // empty exponent digits
		"4294967296.0]",           // shift-down result above maxFastTokenID
		"1e20]",                   // shift cap, no power-of-ten wrap
		"1e99999999999999999999]", // exponent early exit, no wrap
		"12345e-1]",               // non-integral
	} {
		if id, end, ok := parseExactFloatTokenID([]byte(input), 0); ok {
			t.Fatalf("parseExactFloatTokenID(%q) = %d, %d, true; want fallthrough", input, id, end)
		}
	}
}

func TestParseTokenIDListCommaStringDoesNotAmplify(t *testing.T) {
	data := []byte(`[0,"` + strings.Repeat(",", 4<<20) + `"]`)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ParseTokenIDList(data)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "index 1") {
		t.Fatalf("ParseTokenIDList comma string err = %v, want index 1 error", err)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 8<<20 {
		t.Fatalf("ParseTokenIDList comma string allocated %d bytes, want <= %d", delta, 8<<20)
	}
}

// TestParseTokenIDListMalformedElementDoesNotAllocate pins rejection
// before allocation: a multi-megabyte string element is neither decoded
// nor preceded by the speculative reserve, at the first index or later.
func TestParseTokenIDListMalformedElementDoesNotAllocate(t *testing.T) {
	big := strings.Repeat(",", 4<<20)
	for _, tc := range []struct {
		name  string
		data  string
		want  string
		bound uint64
	}{
		// First element: no reserve, no decode. Later element: the reserve
		// (512 KiB at this input size) is already held for the valid
		// prefix, but the string element is still not decoded.
		{name: "first element", data: `["` + big + `"]`, want: "token id at index 0: expected number, got string", bound: 256 << 10},
		{name: "later element", data: `[0,"` + big + `"]`, want: "token id at index 1: expected number, got string", bound: 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.data)
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := ParseTokenIDList(data)
			runtime.ReadMemStats(&after)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseTokenIDList err = %v, want %q", err, tc.want)
			}
			// Decoding the string element allocates its 4 MiB copy and, at
			// the first index, reserving before checking adds 512 KiB;
			// either regressing blows the bound.
			if delta := after.TotalAlloc - before.TotalAlloc; delta > tc.bound {
				t.Fatalf("ParseTokenIDList malformed element allocated %d bytes, want <= %d", delta, tc.bound)
			}
		})
	}
}

// TestRawPromptClassificationParity pins raw prompt classification
// (IsExternalTextRoute over json.RawMessage) to the decoded oracle. Empty
// arrays and null are external-text (sanitization applies); a heterogeneous
// or mixed-shape array is not a token array; values above uint32 still
// classify as token arrays, as they do decoded.
func TestRawPromptClassificationParity(t *testing.T) {
	corpus := []string{
		`"hello"`, `""`, `[]`, `[0]`, `[1,2]`, `["a","b"]`, `[[1,2]]`,
		`[[1],[2,3]]`, `[[1],[]]`, `[1,[2]]`, `[[1],2]`, `[1,"a"]`,
		`["a",1]`, `[1.5]`, `[-1]`, `[-0]`, `[1e3]`, `[100.0]`,
		`[4294967296]`, `[9007199254740993]`, `[9223372036854775807]`,
		`[true]`, `[null]`, `[{}]`, `null`, `123`, `{}`, `true`,
		// Float-form classification parity, batched float forms, and
		// numbers the decoded oracle cannot unmarshal (never a token
		// array, so external-text routing applies).
		`[12345.0]`, `[1.2345e4]`, `[1200.0]`, `[0.001e5]`, `[-12345.0]`,
		`[4294967295.5]`, `[9223372036854775296]`, `[5e-324]`,
		`[[12345.0],[1e2]]`, `[0e99999999999999999999]`,
		// Underflow boundary (see parse corpus): subnormals are not
		// token arrays, underflow-to-zero forms are.
		`[1e-308]`, `[1e-320]`, `[1e-324]`, `[0e-999]`,
		`[1e-999]`, `[-1e-999]`,
		// Overflow: never a token array.
		`[1e999]`, `[1e309]`, `[-1e999]`,
	}
	for i, input := range corpus {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			var decoded any
			if err := json.Unmarshal([]byte(input), &decoded); err != nil {
				if got := IsExternalTextRoute(APITypeCompletions, json.RawMessage(input)); !got {
					t.Fatalf("raw classification of %s = %v, want external text (oracle cannot decode)", input, got)
				}
				return
			}
			want := IsExternalTextRoute(APITypeCompletions, decoded)
			got := IsExternalTextRoute(APITypeCompletions, json.RawMessage(input))
			if got != want {
				t.Fatalf("raw classification of %s = %v, decoded oracle %v", input, got, want)
			}
		})
	}
}

// TestRawTokenFieldsLastWinsAndEscapedKeys covers the duplicate-key
// sanitization boundary: classification and parsing read the last
// occurrence (as the decoded map did), escaped keys are found, a raw null
// is absent-like, and a re-marshalled (sanitized) body carries each field
// once with the last value.
func TestRawTokenFieldsLastWinsAndEscapedKeys(t *testing.T) {
	inspected := map[string]struct{}{FieldModel: {}}
	body := []byte(`{"model":"m","prompt":[1,2],"prompt":"hello","token_ids":"bad","token_ids":[3],"kv_transfer_params":{"x":1}}`)
	parsed, err := DecodeRequestBody(body, inspected)
	if err != nil {
		t.Fatal(err)
	}
	if !IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("last prompt is a string: want external text route")
	}
	ids, err := ParseTokenIDList(parsed["token_ids"].(json.RawMessage))
	if err != nil || len(ids) != 1 || ids[0] != 3 {
		t.Fatalf("last token_ids wins: ids=%v err=%v", ids, err)
	}
	out, err := MarshalRequestBody(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), `"prompt"`) != 1 || !strings.Contains(string(out), `"prompt":"hello"`) {
		t.Fatalf("re-marshalled body not deduplicated last-wins: %s", out)
	}

	parsed, err = DecodeRequestBody([]byte(`{"prompt":"hello","prompt":[1,2]}`), inspected)
	if err != nil {
		t.Fatal(err)
	}
	if IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("last prompt is a token array: want token route")
	}

	parsed, err = DecodeRequestBody([]byte(`{"token\u005fids":[7],"prom\u0070t":[8]}`), inspected)
	if err != nil {
		t.Fatal(err)
	}
	ids, err = ParseTokenIDList(parsed["token_ids"].(json.RawMessage))
	if err != nil || len(ids) != 1 || ids[0] != 7 {
		t.Fatalf("escaped token_ids key: ids=%v err=%v", ids, err)
	}
	if IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("escaped prompt key holding [8]: want token route")
	}

	parsed, err = DecodeRequestBody([]byte(`{"token_ids":null,"prompt":null}`), inspected)
	if err != nil {
		t.Fatal(err)
	}
	if !IsJSONNull(parsed["token_ids"]) || !IsJSONNull(parsed[FieldPrompt]) || !IsJSONNull(nil) {
		t.Fatal("raw null must be absent-like")
	}
	if !IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("null prompt: want external text route")
	}

	// Plain+escaped duplicates of the same key: the escaped spelling is
	// the same field, so last occurrence wins across spellings.
	parsed, err = DecodeRequestBody([]byte(`{"prompt":[1,2],"prom\u0070t":"hello","token_ids":[3],"token\u005fids":[4]}`), inspected)
	if err != nil {
		t.Fatal(err)
	}
	if !IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("escaped prompt last is a string: want external text route")
	}
	ids, err = ParseTokenIDList(parsed["token_ids"].(json.RawMessage))
	if err != nil || len(ids) != 1 || ids[0] != 4 {
		t.Fatalf("escaped token_ids last wins: ids=%v err=%v", ids, err)
	}
	parsed, err = DecodeRequestBody([]byte(`{"prom\u0070t":"hello","prompt":[1,2]}`), inspected)
	if err != nil {
		t.Fatal(err)
	}
	if IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("plain prompt last is a token array: want token route")
	}

	// Null-last is absent-like (required-field error, not a parse error);
	// null-first is overwritten by the real value.
	parsed, err = DecodeRequestBody([]byte(`{"prompt":[1,2],"prompt":null,"token_ids":[3],"token_ids":null}`), inspected)
	if err != nil {
		t.Fatal(err)
	}
	if !IsJSONNull(parsed[FieldPrompt]) || !IsJSONNull(parsed["token_ids"]) {
		t.Fatal("null-last must be absent-like for both fields")
	}
	if !IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("null-last prompt: want external text route")
	}
	parsed, err = DecodeRequestBody([]byte(`{"prompt":null,"prompt":[1,2],"token_ids":null,"token_ids":[3]}`), inspected)
	if err != nil {
		t.Fatal(err)
	}
	if IsJSONNull(parsed[FieldPrompt]) || IsJSONNull(parsed["token_ids"]) {
		t.Fatal("null-first must be overwritten by the real value")
	}
	if IsExternalTextRoute(APITypeCompletions, parsed[FieldPrompt]) {
		t.Fatal("prompt after null is a token array: want token route")
	}
	ids, err = ParseTokenIDList(parsed["token_ids"].(json.RawMessage))
	if err != nil || len(ids) != 1 || ids[0] != 3 {
		t.Fatalf("token_ids after null: ids=%v err=%v", ids, err)
	}

	// IsJSONNull contract: typed-nil/empty RawMessage is absent-like, a
	// plain []byte("null") is present, and the check does not allocate.
	var typedNil json.RawMessage
	if !IsJSONNull(typedNil) || !IsJSONNull(json.RawMessage{}) || !IsJSONNull(json.RawMessage(" null ")) {
		t.Fatal("empty or null RawMessage must be absent-like")
	}
	if IsJSONNull([]byte("null")) || IsJSONNull(json.RawMessage("[1]")) || IsJSONNull("null") {
		t.Fatal("non-RawMessage or non-null value must be present")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if !IsJSONNull(json.RawMessage("null")) {
			t.Fatal("raw null must be absent-like")
		}
	}); allocs != 0 {
		t.Fatalf("IsJSONNull allocs/run = %v, want 0", allocs)
	}
}

// TestParseTokenIDListAllocationsAndAliasing pins the mechanism: parsing a
// 32K array allocates the result only (no per-token boxing), counting for
// the limit pre-check allocates nothing per element, and the result does
// not alias the body buffer.
func TestParseTokenIDListAllocationsAndAliasing(t *testing.T) {
	data := tokenArrayFixture(32768)
	if allocs := testing.AllocsPerRun(10, func() {
		ids, err := ParseTokenIDList(data)
		if err != nil || len(ids) != 32768 {
			t.Fatalf("ids=%d err=%v", len(ids), err)
		}
	}); allocs > 2 {
		t.Fatalf("ParseTokenIDList 32K allocs/run = %v, want <= 2", allocs)
	}
	if allocs := testing.AllocsPerRun(10, func() {
		n, ok := JSONArrayLen(data)
		if !ok || n != 32768 {
			t.Fatalf("n=%d ok=%v", n, ok)
		}
	}); allocs > 1 {
		t.Fatalf("JSONArrayLen 32K allocs/run = %v, want <= 1", allocs)
	}
	ids, err := ParseTokenIDList(data)
	if err != nil {
		t.Fatal(err)
	}
	for i := range data {
		data[i] = '9'
	}
	if ids[0] != 12345 || ids[32767] != 12345 {
		t.Fatal("result aliases the input buffer")
	}
	// B/op ceilings, not just alloc counts: the size hint (len/6, capped)
	// over-reserves float-form input and under-reserves single-digit
	// input, where append doubling makes transient bytes several times
	// the result. Pin each shape so a hint change cannot silently
	// regress bytes while keeping the alloc count. Ceilings carry
	// headroom for size-class rounding across architectures; the result
	// itself is 4 bytes per token.
	for _, shape := range []struct {
		name string
		elem string
		// maxBytesPerToken bounds allocated bytes per parsed token.
		maxBytesPerToken uint64
	}{
		{"dense", "12345", 6},
		{"single-digit", "7", 14},
		{"float-form", "12345.0", 8},
		{"mixed", "", 8},
	} {
		shapeData := tokenShapeFixture(shape.elem, 32768)
		if got := allocBytesPerRun(t, func() {
			ids, err := ParseTokenIDList(shapeData)
			if err != nil || len(ids) != 32768 {
				t.Fatalf("%s: ids=%d err=%v", shape.name, len(ids), err)
			}
			tokenIDListSink = ids
		}); got > shape.maxBytesPerToken*32768 {
			t.Fatalf("ParseTokenIDList %s B/op = %d, want <= %d (%d B/token)",
				shape.name, got, shape.maxBytesPerToken*32768, shape.maxBytesPerToken)
		}
	}
	// Float-form elements allocate per element on neither path: a
	// 32K float-form array classifies and parses at the plain-int
	// allocation bound, and its result does not alias the input.
	for _, elem := range []string{"12345.0", "1.2345e4"} {
		floatData := []byte("[" + strings.Repeat(elem+",", 32767) + elem + "]")
		if allocs := testing.AllocsPerRun(10, func() {
			if !isRawTokenArrayCompletionsPrompt(json.RawMessage(floatData)) {
				t.Fatal("float-form array not classified as token array")
			}
		}); allocs > 1 {
			t.Fatalf("classify float-form 32K (%s) allocs/run = %v, want <= 1", elem, allocs)
		}
		if allocs := testing.AllocsPerRun(10, func() {
			ids, err := ParseTokenIDList(floatData)
			if err != nil || len(ids) != 32768 {
				t.Fatalf("ids=%d err=%v", len(ids), err)
			}
		}); allocs > 2 {
			t.Fatalf("ParseTokenIDList float-form 32K (%s) allocs/run = %v, want <= 2", elem, allocs)
		}
		ids, err := ParseTokenIDList(floatData)
		if err != nil {
			t.Fatal(err)
		}
		for i := range floatData {
			floatData[i] = '9'
		}
		if ids[0] != 12345 || ids[32767] != 12345 {
			t.Fatal("float-form result aliases the input buffer")
		}
	}
}

func tokenArrayFixture(n int) []byte {
	var sb strings.Builder
	sb.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString("12345")
	}
	sb.WriteByte(']')
	return []byte(sb.String())
}

// tokenShapeFixture builds an n-element token array repeating elem, or
// alternating plain and float forms when elem is empty (mixed traffic).
func tokenShapeFixture(elem string, n int) []byte {
	var sb strings.Builder
	sb.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		switch {
		case elem != "":
			sb.WriteString(elem)
		case i%2 == 0:
			sb.WriteString("12345")
		default:
			sb.WriteString("12345.0")
		}
	}
	sb.WriteByte(']')
	return []byte(sb.String())
}

// allocBytesPerRun measures allocated bytes per run of fn via TotalAlloc,
// the B/op counterpart of testing.AllocsPerRun.
func allocBytesPerRun(t *testing.T, fn func()) uint64 {
	t.Helper()
	fn() // warm up lazy initialization outside the measurement
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const runs = 20
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / runs
}

var tokenIDListSink []uint32

// BenchmarkParseTokenIDList compares the raw parse with the boxed decode it
// replaces (json.Unmarshal into []any + ParseTokenIDs) at small, 32K and
// 128K sizes. Fixtures are built outside the timed region and results are
// consumed into a sink.
func BenchmarkParseTokenIDList(b *testing.B) {
	for _, n := range []int{16, 32768, 131072} {
		data := tokenArrayFixture(n)
		b.Run("raw_"+strconv.Itoa(n), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				ids, err := ParseTokenIDList(data)
				if err != nil {
					b.Fatal(err)
				}
				tokenIDListSink = ids
			}
		})
		b.Run("boxed_"+strconv.Itoa(n), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				var decoded []any
				if err := json.Unmarshal(data, &decoded); err != nil {
					b.Fatal(err)
				}
				ids, err := ParseTokenIDs(decoded)
				if err != nil {
					b.Fatal(err)
				}
				tokenIDListSink = ids
			}
		})
	}
	// Shape rows at 32K: mixed plain/float forms (float elements take
	// the exact-integer accelerator), single-digit elements (size hint
	// under-reserves, append doubling), the combined count+parse path
	// callers actually run for the limit pre-check, and classification
	// early exit on a first-element string.
	for _, shape := range []struct {
		name string
		elem string
	}{
		{"mixed", ""},
		{"single_digit", "7"},
		{"float_form", "12345.0"},
	} {
		data := tokenShapeFixture(shape.elem, 32768)
		b.Run("raw_"+shape.name+"_32768", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				ids, err := ParseTokenIDList(data)
				if err != nil {
					b.Fatal(err)
				}
				tokenIDListSink = ids
			}
		})
		b.Run("boxed_"+shape.name+"_32768", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				var decoded []any
				if err := json.Unmarshal(data, &decoded); err != nil {
					b.Fatal(err)
				}
				ids, err := ParseTokenIDs(decoded)
				if err != nil {
					b.Fatal(err)
				}
				tokenIDListSink = ids
			}
		})
	}
	data := tokenArrayFixture(32768)
	b.Run("count_parse_32768", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(data)))
		for b.Loop() {
			if n, ok := JSONArrayLen(data); !ok || n != 32768 {
				b.Fatalf("n=%d ok=%v", n, ok)
			}
			ids, err := ParseTokenIDList(data)
			if err != nil {
				b.Fatal(err)
			}
			tokenIDListSink = ids
		}
	})
	earlyExit := []byte(`["hello",` + string(data[1:]))
	b.Run("classify_early_exit_32768", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if isRawTokenArrayCompletionsPrompt(json.RawMessage(earlyExit)) {
				b.Fatal("string-first array classified as token array")
			}
		}
	})
	b.Run("classify_32768", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !isRawTokenArrayCompletionsPrompt(json.RawMessage(data)) {
				b.Fatal("dense array not classified as token array")
			}
		}
	})
}

// TestParseTokenIDListMutantRegressions pins shapes a first-element-only,
// comma-counting, or lenient-number mutant would wrongly accept: empty
// arrays stay empty (not nil, not an error), mixed types fail at their own
// index, integers past uint64/float64-integer range fail instead of
// wrapping, malformed separators and number forms reject, and nested
// containers are elements to reject -- never flattened token IDs.
func TestParseTokenIDListMutantRegressions(t *testing.T) {
	for _, input := range []string{`[]`, `[ ]`, "[\n\t]"} {
		ids, err := ParseTokenIDList([]byte(input))
		if err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("ParseTokenIDList(%q) = %v, %v; want empty non-nil, nil", input, ids, err)
		}
		if n, ok := JSONArrayLen([]byte(input)); !ok || n != 0 {
			t.Fatalf("JSONArrayLen(%q) = %d, %v; want 0, true", input, n, ok)
		}
	}
	for input, want := range map[string]string{
		`[1,true]`:       "token id at index 1: expected number, got bool",
		`[1,false]`:      "token id at index 1: expected number, got bool",
		`[1,{}]`:         "token id at index 1: expected number, got map[string]interface {}",
		`[1,[2]]`:        "token id at index 1: expected number, got []interface {}",
		`[[1],2]`:        "token id at index 0: expected number, got []interface {}",
		`[1,"2",3]`:      "token id at index 1: expected number, got string",
		`[0,null]`:       "token id at index 1: expected number, got <nil>",
		`[[1,2],[3]]`:    "token id at index 0: expected number, got []interface {}",
		`[{"a":[1]}]`:    "token id at index 0: expected number, got map[string]interface {}",
		`[1,4294967296]`: "token id at index 1 is above the uint32 range: 4294967296",
	} {
		_, err := ParseTokenIDList([]byte(input))
		if err == nil || err.Error() != want {
			t.Fatalf("ParseTokenIDList(%s) err = %v, want %q", input, err, want)
		}
	}
	// Huge integers must reject, never wrap through uint64 or truncate
	// to a small token ID.
	for _, input := range []string{
		`[18446744073709551616]`, `[999999999999999999999999999999]`,
		`[-4294967296]`, `[4294967296,1]`, `[1e100]`,
	} {
		if ids, err := ParseTokenIDList([]byte(input)); err == nil {
			t.Fatalf("ParseTokenIDList(%s) = %v, want error", input, ids)
		}
	}
	for _, input := range []string{
		`[1,,2]`, `[,1]`, `[1 2]`, `[`, `[1`, `[1,`, `]`, `[1]]`,
		`[--1]`, `[1.]`, `[.5]`, `[1e]`, `[1e+]`, `[NaN]`, `[Infinity]`,
		`[-Infinity]`, `[00]`, `[0,01]`, `['1']`, `[{]`, `[["a]`,
		`[truex]`, `[nul]`,
	} {
		if ids, err := ParseTokenIDList([]byte(input)); err == nil {
			t.Fatalf("ParseTokenIDList(%q) = %v, want error", input, ids)
		}
	}
	// Nesting past the encoding/json depth limit rejects at index 0
	// instead of recursing or flattening.
	deep := "[" + strings.Repeat("[", 10000) + "1" + strings.Repeat("]", 10000) + "]"
	if _, err := ParseTokenIDList([]byte(deep)); err == nil || !strings.Contains(err.Error(), "index 0") {
		t.Fatalf("ParseTokenIDList(deep nesting) err = %v, want index 0 error", err)
	}
	// JSONArrayLen counts top-level elements only: commas inside nested
	// containers and strings are not separators, and malformed arrays
	// report not-ok instead of a partial count.
	for input, want := range map[string]int{
		`[1,2,3]`: 3, `[[1,2],[3]]`: 2, `[{"a":1,"b":2},3]`: 2, `["a,b",1]`: 2,
	} {
		if n, ok := JSONArrayLen([]byte(input)); !ok || n != want {
			t.Fatalf("JSONArrayLen(%s) = %d, %v; want %d, true", input, n, ok, want)
		}
	}
	for _, input := range []string{`[1,,2]`, `[1,2`, `123`, ``, `[1]junk`, `null`} {
		if n, ok := JSONArrayLen([]byte(input)); ok {
			t.Fatalf("JSONArrayLen(%q) = %d, true; want not-ok", input, n)
		}
	}
}

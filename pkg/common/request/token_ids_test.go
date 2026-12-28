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
	"math/rand"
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
	for _, input := range []string{`[01]`, `[+1]`, `[1,]`, `"x"`, `123`, `null`, ``} {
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


// Proof-only benchmarks and allocation ceilings for raw token-array parsing. This
// overlay lives on the proof head only, never on the change branch;
// it replaces the existing BenchmarkParseTokenIDList in this file
// (same name, so a separate proof file would not compile).
//
// Simulated e2e compositions (pinned, labelled simulated — not
// render-step e2e; this package cannot import the coordinator steps
// package, which imports this one):
//   - raw = ParseTokenIDList(data).
//   - boxed = json.Unmarshal(data, &[]any) + ParseTokenIDs(values).
//   - classify = isRawTokenArrayCompletionsPrompt(json.RawMessage(data)).
//   - e2e_completions = isRawTokenArrayCompletionsPrompt +
//     JSONArrayLen(data) + first-element scan (VisitJSONArrayElements,
//     capture first elem only, rawNonNegativeInt(first)) +
//     ParseTokenIDList(data).
//   - e2e_generate = JSONArrayLen(data) + ParseTokenIDList(data)
//     (no classify on generate route).
//   - boxed_e2e = json.Unmarshal(data, &[]any) +
//     isTokenArrayCompletionsPrompt(values) + ParseTokenIDs(values).
//
// Per-row comparators: raw vs boxed; e2e_completions vs boxed_e2e;
// e2e_generate vs boxed. Control row string/16/control =
// isRawTokenArrayCompletionsPrompt on a 16-char string prompt, a branch
// the float-form work does not touch.

var (
	proofSinkIDs  []uint32
	proofSinkBool bool
	proofSinkInt  int
	proofSinkErr  error
)

// proofFixture builds a JSON token array of the given size. Fixtures:
// dense (0-99 cycle), mixed (PRNG seed 1, vocab 128k), uniform5,
// wide10 (10-digit values), floatform, expform, and mixedfloat1pct
// (1% float-form elements, dense otherwise).
func proofFixture(fixture string, size int) []byte {
	rng := rand.New(rand.NewSource(1)) // #nosec G404 -- deterministic fixture
	var sb strings.Builder
	sb.Grow(size * 8)
	sb.WriteByte('[')
	for i := 0; i < size; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		switch fixture {
		case "dense":
			sb.WriteString(strconv.Itoa(i % 100))
		case "mixed":
			sb.WriteString(strconv.Itoa(rng.Intn(128000)))
		case "uniform5":
			sb.WriteByte('5')
		case "wide10":
			sb.WriteString(strconv.Itoa(1000000000 + i%100000))
		case "floatform":
			sb.WriteString("12345.0")
		case "expform":
			sb.WriteString("1.2345e4")
		case "mixedfloat1pct":
			if i%100 == 0 {
				sb.WriteString("12345.0")
			} else {
				sb.WriteString(strconv.Itoa(i % 100))
			}
		}
	}
	sb.WriteByte(']')
	return []byte(sb.String())
}

func proofRunRow(row string, data []byte) {
	switch row {
	case "raw":
		proofSinkIDs, proofSinkErr = ParseTokenIDList(data)
	case "boxed":
		var values []any
		proofSinkErr = json.Unmarshal(data, &values)
		if proofSinkErr == nil {
			proofSinkIDs, proofSinkErr = ParseTokenIDs(values)
		}
	case "classify":
		proofSinkBool = isRawTokenArrayCompletionsPrompt(json.RawMessage(data))
	case "e2e_completions":
		proofSinkBool = isRawTokenArrayCompletionsPrompt(json.RawMessage(data))
		proofSinkInt, _ = JSONArrayLen(data)
		var first json.RawMessage
		_, proofSinkErr = VisitJSONArrayElements(data, func(elem json.RawMessage) error {
			if first == nil {
				first = elem
			}
			return nil
		})
		if first != nil {
			proofSinkBool = rawNonNegativeInt(first) && proofSinkBool
		}
		if proofSinkErr == nil {
			proofSinkIDs, proofSinkErr = ParseTokenIDList(data)
		}
	case "e2e_generate":
		proofSinkInt, _ = JSONArrayLen(data)
		proofSinkIDs, proofSinkErr = ParseTokenIDList(data)
	case "boxed_e2e":
		var values []any
		proofSinkErr = json.Unmarshal(data, &values)
		if proofSinkErr == nil {
			proofSinkBool = isTokenArrayCompletionsPrompt(values)
			proofSinkIDs, proofSinkErr = ParseTokenIDs(values)
		}
	}
}

func BenchmarkParseTokenIDList(b *testing.B) {
	fixtures := []string{"dense", "mixed", "uniform5", "wide10", "floatform", "expform", "mixedfloat1pct"}
	sizes := []int{16, 4096, 32768, 131072}
	rows := []string{"raw", "boxed", "classify", "e2e_completions", "e2e_generate", "boxed_e2e"}
	for _, fixture := range fixtures {
		for _, size := range sizes {
			data := proofFixture(fixture, size)
			for _, row := range rows {
				// Validate once outside the timer: every fixture is a
				// token array of the stated size.
				proofRunRow(row, data)
				if proofSinkErr != nil {
					b.Fatalf("%s/%d/%s: %v", fixture, size, row, proofSinkErr)
				}
				if (row == "classify" || row == "e2e_completions" || row == "boxed_e2e") && !proofSinkBool {
					b.Fatalf("%s/%d/%s: classify = false, want true", fixture, size, row)
				}
				if row != "classify" && len(proofSinkIDs) != size {
					b.Fatalf("%s/%d/%s: got %d ids, want %d", fixture, size, row, len(proofSinkIDs), size)
				}
				b.Run(fixture+"/"+strconv.Itoa(size)+"/"+row, func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						proofRunRow(row, data)
					}
				})
			}
		}
	}
	control := json.RawMessage(`"hello world 1234"`)
	if isRawTokenArrayCompletionsPrompt(control) {
		b.Fatal("string/16/control: string prompt classified as token array")
	}
	b.Run("string/16/control", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			proofSinkBool = isRawTokenArrayCompletionsPrompt(control)
		}
	})
}

// TestProof56FloatAllocs pins the post-fix allocation ceilings at 32768
// float-form elements: classify <= 1, parse <= 2 and the simulated
// completions e2e composition (classify + count + first-element scan +
// parse) <= 8 allocs/run, for both float and exponent forms. Exact counts
// are logged so a verifier can read them from the dedicated step.
func TestProof56FloatAllocs(t *testing.T) {
	for _, fixture := range []string{"floatform", "expform"} {
		data := proofFixture(fixture, 32768)

		classifyAllocs := testing.AllocsPerRun(10, func() {
			ok := isRawTokenArrayCompletionsPrompt(json.RawMessage(data))
			proofSinkBool = ok
			if !ok {
				t.Errorf("classify %s32768 = false, want true", fixture)
			}
		})
		t.Logf("classify %s32768 allocs/run: %v", fixture, classifyAllocs)
		if classifyAllocs > 1 {
			t.Errorf("classify %s32768 allocs/run = %v, want <= 1", fixture, classifyAllocs)
		}

		parseAllocs := testing.AllocsPerRun(10, func() {
			ids, err := ParseTokenIDList(data)
			proofSinkIDs, proofSinkErr = ids, err
			if err != nil {
				t.Errorf("parse %s32768: %v", fixture, err)
			}
			if len(ids) != 32768 {
				t.Errorf("parse %s32768: got %d ids, want 32768", fixture, len(ids))
			}
		})
		t.Logf("parse %s32768 allocs/run: %v", fixture, parseAllocs)
		if parseAllocs > 2 {
			t.Errorf("parse %s32768 allocs/run = %v, want <= 2", fixture, parseAllocs)
		}

		e2eAllocs := testing.AllocsPerRun(10, func() {
			proofRunRow("e2e_completions", data)
			if !proofSinkBool {
				t.Errorf("e2e %s32768 classify = false, want true", fixture)
			}
			if proofSinkErr != nil {
				t.Errorf("e2e %s32768: %v", fixture, proofSinkErr)
			}
			if len(proofSinkIDs) != 32768 {
				t.Errorf("e2e %s32768: got %d ids, want 32768", fixture, len(proofSinkIDs))
			}
		})
		t.Logf("e2e %s32768 allocs/run: %v", fixture, e2eAllocs)
		if e2eAllocs > 8 {
			t.Errorf("e2e %s32768 allocs/run = %v, want <= 8", fixture, e2eAllocs)
		}
	}
}

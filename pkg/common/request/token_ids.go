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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"unsafe"
)

// ParseTokenIDs converts a JSON-decoded array of numbers into token IDs.
// Each element is read by NonNegativeInt and must also be at most MaxUint32;
// the error names the offending index.
func ParseTokenIDs(values []any) ([]uint32, error) {
	ids := make([]uint32, len(values))
	for i, v := range values {
		n, err := NonNegativeInt(v)
		if err != nil {
			return nil, fmt.Errorf("token id at index %d: %w", i, err)
		}
		// int64 keeps the comparison compilable where int is 32 bits.
		if int64(n) > math.MaxUint32 {
			return nil, fmt.Errorf("token id at index %d is above the uint32 range: %d", i, n)
		}
		ids[i] = uint32(n) //#nosec G115 -- guarded by [0, MaxUint32] above
	}
	return ids, nil
}

// ParseTokenIDList parses a JSON array of token IDs from its raw bytes,
// without decoding it into a boxed []any first. It keeps exactly the values
// ParseTokenIDs keeps (an integral number in [0, MaxUint32], in any JSON
// number form) and reports the same index-naming errors, so a caller can
// leave token_ids and a token-array prompt uninspected in DecodeRequestBody
// and parse the json.RawMessage on use. data must be valid JSON; the result
// never aliases it.
func ParseTokenIDList(data []byte) ([]uint32, error) {
	i := skipJSONSpace(data, 0)
	if i >= len(data) || data[i] != '[' {
		return nil, fmt.Errorf("expected JSON array of token ids, got %s", RawJSONTypeName(data))
	}
	i = skipJSONSpace(data, i+1)
	if i < len(data) && data[i] == ']' {
		if skipJSONSpace(data, i+1) != len(data) {
			return nil, errors.New("trailing data after JSON array of token ids")
		}
		return []uint32{}, nil
	}
	// Parse the first element before reserving: a malformed array (a string
	// prompt_token_ids element, say) is rejected without the speculative
	// allocation below, however large the input.
	first, end, err := parseRawTokenID(data, i, 0)
	if err != nil {
		return nil, err
	}
	// Reserve from input size in one walk: an element plus its separator
	// averages at least six bytes for typical token IDs, and the cap keeps
	// the speculative allocation at most two thirds of the input size, so
	// commas inside a rejected string element cannot amplify it. Append
	// growth covers denser arrays.
	hint := len(data) / 6
	if hint < 1<<17 {
		hint++
	} else {
		hint = 1 << 17
	}
	ids := make([]uint32, 0, hint)
	ids = append(ids, first)
	for index := 1; ; index++ {
		i = skipJSONSpace(data, end)
		if i >= len(data) {
			return nil, errors.New("unexpected end of JSON array of token ids")
		}
		if data[i] == ']' {
			if skipJSONSpace(data, i+1) != len(data) {
				return nil, errors.New("trailing data after JSON array of token ids")
			}
			return ids, nil
		}
		if data[i] != ',' {
			return nil, errors.New("expected ',' or ']' in JSON array of token ids")
		}
		i = skipJSONSpace(data, i+1)
		id, next, err := parseRawTokenID(data, i, index)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
		end = next
	}
}

// maxFastTokenID bounds the digit-scan fast path in parseRawTokenID to the
// values the decoded read accepts: at most MaxUint32, and at most MaxInt
// where int is 32 bits.
const maxFastTokenID = min(math.MaxInt, math.MaxUint32)

// parseRawTokenID reads the element at data[i] as a token ID, returning the
// offset just past it. Plain decimal integers are scanned digit by digit and
// float forms with a provably exact integral value by
// parseExactFloatTokenID; every other element is read by parseRawNumber and
// nonNegativeIntFloat, which keeps values and error text identical to
// ParseTokenIDs without decoding the element into a boxed value.
func parseRawTokenID(data []byte, i, index int) (uint32, int, error) {
	if i < len(data) && data[i] >= '0' && data[i] <= '9' {
		value := uint64(0)
		j := i
		for j < len(data) && data[j] >= '0' && data[j] <= '9' {
			value = value*10 + uint64(data[j]-'0')
			if value > maxFastTokenID {
				break
			}
			j++
		}
		// A delimiter must end the digits. The fast bound is MaxInt on
		// 32-bit platforms, where the decoded read rejects values above
		// it even though they fit uint32.
		if value <= maxFastTokenID && j < len(data) && isJSONNumberDelimiter(data[j]) && (data[i] != '0' || j-i <= 1) {
			return uint32(value), j, nil //#nosec G115 -- guarded by [0, MaxUint32] above
		}
		// Any other digit-start element gets one exact-integer attempt:
		// float forms (12345.0) and scaled-down overflow integer parts
		// (42949672950e-1) the digit scan stopped inside. The helper
		// rescans from i and exits early on overflow, so a plain
		// overflow integer pays only a bounded rescan before the
		// decoded read below.
		if id, end, ok := parseExactFloatTokenID(data, i); ok {
			return id, end, nil
		}
	}
	end, _, ok := scanJSONValue(data, i, 1, nil)
	if !ok {
		return 0, 0, fmt.Errorf("token id at index %d: invalid JSON value", index)
	}
	// A non-number element is rejected from its first byte, with the error
	// NonNegativeInt gives the decoded value, instead of decoding it first:
	// a multi-megabyte string element must not allocate its decoded copy on
	// the way to rejection. The scan above has already validated the value,
	// so malformed input keeps the invalid-JSON error.
	switch data[i] {
	case '"', '[', '{', 't', 'f', 'n':
		return 0, 0, fmt.Errorf("token id at index %d: expected number, got %s", index, RawJSONTypeName(data[i:end]))
	}
	f, err := parseRawNumber(data[i:end])
	if err != nil {
		// The scan above validated the element and the switch excluded
		// non-numbers, so the only failure left is a number outside
		// float64 range. The decoded read reports that with
		// encoding/json's unmarshal text, reproduced here exactly.
		return 0, 0, fmt.Errorf("token id at index %d: json: cannot unmarshal number %s into Go value of type interface {}", index, data[i:end])
	}
	n, err := nonNegativeIntFloat(f)
	if err != nil {
		return 0, 0, fmt.Errorf("token id at index %d: %w", index, err)
	}
	if int64(n) > math.MaxUint32 {
		return 0, 0, fmt.Errorf("token id at index %d is above the uint32 range: %d", index, n)
	}
	return uint32(n), end, nil //#nosec G115 -- guarded by [0, MaxUint32] above
}

// parseExactFloatTokenID reads a digit-start number element at data[i] only
// when its exact mathematical value is an integer in [0, maxFastTokenID],
// returning the offset just past it. That set is exact in float64
// (maxFastTokenID <= MaxUint32 << 2^53), so an accepted value is the value
// the decoded read holds. Everything else reports ok=false and the caller
// runs the unchanged decoded read, which reproduces the oracle value and
// error text: rejection here is always safe, so every guard below may exit
// early without validating the rest of the element. Negative forms never
// reach here (the caller triggers on a leading digit only).
func parseExactFloatTokenID(data []byte, i int) (uint32, int, bool) {
	if i >= len(data) || data[i] < '0' || data[i] > '9' {
		return 0, 0, false
	}
	// Leading-zero guard inside the helper: 01 and 01.0 are not JSON
	// numbers and must fall through to the invalid-JSON rejection.
	if i+1 < len(data) && data[i] == '0' && data[i+1] >= '0' && data[i+1] <= '9' {
		return 0, 0, false
	}
	// Mantissa digits (integer and fraction parts together), capped at
	// 10^18 by a pre-multiply check so a long digit run cannot wrap
	// uint64 below the cap before it is tested.
	const maxMantissa = 1_000_000_000_000_000_000
	var mantissa uint64
	j := i
	for j < len(data) && data[j] >= '0' && data[j] <= '9' {
		digit := uint64(data[j] - '0')
		if mantissa > (maxMantissa-digit)/10 {
			return 0, 0, false
		}
		mantissa = mantissa*10 + digit
		j++
	}
	fracDigits := 0
	if j < len(data) && data[j] == '.' {
		j++
		start := j
		for j < len(data) && data[j] >= '0' && data[j] <= '9' {
			digit := uint64(data[j] - '0')
			if mantissa > (maxMantissa-digit)/10 {
				return 0, 0, false
			}
			mantissa = mantissa*10 + digit
			j++
		}
		fracDigits = j - start
		if fracDigits == 0 {
			return 0, 0, false
		}
	}
	exp := 0
	if j < len(data) && (data[j] == 'e' || data[j] == 'E') {
		j++
		neg := false
		if j < len(data) && (data[j] == '+' || data[j] == '-') {
			neg = data[j] == '-'
			j++
		}
		start := j
		for j < len(data) && data[j] >= '0' && data[j] <= '9' {
			exp = exp*10 + int(data[j]-'0')
			// Early exit, not saturation: a huge exponent digit run
			// must not wrap the accumulator back into range.
			if exp > 30 {
				return 0, 0, false
			}
			j++
		}
		if j == start {
			return 0, 0, false
		}
		if neg {
			exp = -exp
		}
	}
	if j >= len(data) || !isJSONNumberDelimiter(data[j]) {
		return 0, 0, false
	}
	// Zero accepts before any power of ten is formed, however many
	// fraction digits it carries; a nonzero mantissa with shift >= 10
	// exceeds maxFastTokenID, and with -shift >= 19 the divisor exceeds
	// the mantissa cap, so neither can be an exact in-range integer.
	// The power loop below therefore only ever sees |shift| <= 18.
	if mantissa == 0 {
		return 0, j, true
	}
	shift := exp - fracDigits
	if shift >= 10 || shift <= -19 {
		return 0, 0, false
	}
	pow := uint64(1)
	for range max(shift, -shift) {
		pow *= 10
	}
	var result uint64
	if shift >= 0 {
		if mantissa > maxFastTokenID/pow {
			return 0, 0, false
		}
		result = mantissa * pow
	} else {
		if mantissa%pow != 0 {
			return 0, 0, false
		}
		result = mantissa / pow
	}
	if result > maxFastTokenID {
		return 0, 0, false
	}
	return uint32(result), j, true //#nosec G115 -- guarded by [0, MaxUint32] above
}

// isJSONNumberDelimiter reports whether c can follow a JSON number inside an
// array: an element separator, the closing bracket, or whitespace.
func isJSONNumberDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', ',', ']':
		return true
	}
	return false
}

// JSONArrayLen counts the elements of a raw JSON array without decoding or
// allocating per element, so a caller can enforce a token limit before
// ParseTokenIDList allocates the []uint32.
func JSONArrayLen(data []byte) (int, bool) {
	n := 0
	ok, _ := VisitJSONArrayElements(data, func(json.RawMessage) error {
		n++
		return nil
	})
	return n, ok
}

// RawJSONTypeName names the Go type encoding/json decodes the raw JSON value
// into, so %T error messages keep their text for a json.RawMessage field.
func RawJSONTypeName(data []byte) string {
	i := skipJSONSpace(data, 0)
	if i >= len(data) {
		return "<nil>"
	}
	switch data[i] {
	case '"':
		return "string"
	case '[':
		return "[]interface {}"
	case '{':
		return "map[string]interface {}"
	case 't', 'f':
		return "bool"
	case 'n':
		return "<nil>"
	default:
		return "float64"
	}
}

// IsJSONNull reports whether a body field value is absent-like: nil, an
// empty json.RawMessage (a typed nil held in an any), or the raw bytes
// "null" an uninspected null field holds. Treating raw "null" as present
// flips required-field and route decisions. Only json.RawMessage is
// inspected: a plain []byte("null") is a present value, not absent-like.
func IsJSONNull(v any) bool {
	if v == nil {
		return true
	}
	raw, ok := v.(json.RawMessage)
	if !ok {
		return false
	}
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// rawNonNegativeInt reports whether the raw JSON value is a number
// NonNegativeInt accepts, read without boxing it into an any. Prompt classification has no uint32 cap:
// [4294967296] is a token array for routing.
func rawNonNegativeInt(data []byte) bool {
	i := skipJSONSpace(data, 0)
	if i >= len(data) {
		return false
	}
	if data[i] >= '0' && data[i] <= '9' {
		// Up to 15 digits is exact in float64; longer strings take the float
		// path so rounding at the 2^63 bound matches the decoded read.
		j := i
		for j < len(data) && data[j] >= '0' && data[j] <= '9' {
			j++
		}
		if j == len(data) && j-i <= 15 {
			// Bound by MaxInt, not digit count: on 32-bit platforms the
			// decoded read rejects values above MaxInt, and classifying
			// them as a token array would flip the sanitization route.
			var value uint64
			for _, c := range data[i:j] {
				value = value*10 + uint64(c-'0')
			}
			if value <= uint64(math.MaxInt) {
				return true
			}
		}
	}
	f, err := parseRawNumber(data)
	if err != nil {
		return false
	}
	_, err = nonNegativeIntFloat(f)
	return err == nil
}

// nonNegativeIntFloat is NonNegativeInt's float64 case without the any
// parameter: passing f to NonNegativeInt(any) boxes it, one allocation per
// element on the raw paths. The bound and error text are identical to
// nonNegativeFloatToInt, including -0 reading as 0.
func nonNegativeIntFloat(f float64) (int, error) {
	// float64 cannot represent MaxInt exactly (on 64-bit it rounds up to
	// 2^63), so the bound is the first float64 past MaxInt.
	if f < 0 || f != math.Trunc(f) || f >= float64(1<<(strconv.IntSize-1)) {
		return 0, fmt.Errorf("expected non-negative integer, got %v", f)
	}
	return int(f), nil
}

// parseRawNumber reads a raw JSON number element as the float64 the decoded
// read would hold, without allocating: ParseFloat over a zero-copy view of
// the bytes keeps value, rounding and range errors identical to the decoded
// oracle. Underflow is part of that parity: ParseFloat returns 0 (or a
// subnormal) with no error below the float64 range, exactly as the decoded
// read holds it, so 1e-999 reads as token 0 and 5e-324 as a non-integral
// subnormal; only overflow is a range error. Plain decimal integers and
// float forms with a provably exact integral value never reach here from
// ParseTokenIDList (digit scan and parseExactFloatTokenID); everything else
// keeps this float64 read so rounding and error text stay oracle-identical.
func parseRawNumber(data []byte) (float64, error) {
	b := bytes.TrimSpace(data)
	if len(b) == 0 {
		return 0, strconv.ErrSyntax
	}
	// #nosec G103 -- view only: ParseFloat neither mutates nor retains the
	// string, b outlives the call, and the result never aliases b.
	return strconv.ParseFloat(unsafe.String(&b[0], len(b)), 64)
}

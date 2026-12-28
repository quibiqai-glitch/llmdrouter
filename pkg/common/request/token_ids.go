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
// offset just past it. Plain decimal integers are scanned digit by digit;
// every other element is decoded on its own and read by NonNegativeInt,
// which keeps values and error text identical to ParseTokenIDs.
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
		// A delimiter must end the digits; float forms and overflow fall
		// through to the decoded read and its float64 semantics. The fast
		// bound is MaxInt on 32-bit platforms, where the decoded read
		// rejects values above it even though they fit uint32.
		if value <= maxFastTokenID && j < len(data) && isJSONNumberDelimiter(data[j]) && (data[i] != '0' || j-i <= 1) {
			return uint32(value), j, nil //#nosec G115 -- guarded by [0, MaxUint32] above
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
	var v any
	if err := json.Unmarshal(data[i:end], &v); err != nil {
		return 0, 0, fmt.Errorf("token id at index %d: %w", index, err)
	}
	n, err := NonNegativeInt(v)
	if err != nil {
		return 0, 0, fmt.Errorf("token id at index %d: %w", index, err)
	}
	if int64(n) > math.MaxUint32 {
		return 0, 0, fmt.Errorf("token id at index %d is above the uint32 range: %d", index, n)
	}
	return uint32(n), end, nil //#nosec G115 -- guarded by [0, MaxUint32] above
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

// IsJSONNull reports whether a body field value is absent-like: nil, or the
// raw bytes "null" an uninspected null field holds. Treating raw "null" as
// present flips required-field and route decisions.
func IsJSONNull(v any) bool {
	if v == nil {
		return true
	}
	raw, ok := v.(json.RawMessage)
	return ok && string(bytes.TrimSpace(raw)) == "null"
}

// rawNonNegativeInt reports whether the raw JSON value is a number
// NonNegativeInt accepts. Prompt classification has no uint32 cap:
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
			return true
		}
	}
	f, err := strconv.ParseFloat(string(bytes.TrimSpace(data)), 64)
	if err != nil {
		return false
	}
	_, err = NonNegativeInt(f)
	return err == nil
}

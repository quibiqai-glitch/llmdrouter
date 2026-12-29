/*
Copyright 2025 The Kubernetes Authors.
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

package error

// maxErrorWalk bounds error-tree traversal. A cyclic Unwrap chain would
// otherwise loop forever in AsError, CanonicalCode and Unmapped, and a
// reachable error that hangs the processor fails open by timeout. Past the
// bound the error is treated as unmapped and answered as Internal.
const maxErrorWalk = 10000

// walkErrors visits err and every error it wraps or joins, in document
// order, until visit returns false. It returns false when the walk hit
// maxErrorWalk, which means the tree is cyclic or absurdly deep.
func walkErrors(err error, visit func(error) bool) bool {
	stack := []error{err}
	for n := 0; len(stack) > 0; n++ {
		if n >= maxErrorWalk {
			return false
		}
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == nil {
			continue
		}
		if !visit(cur) {
			return true
		}
		switch u := cur.(type) {
		case interface{ Unwrap() []error }:
			children := u.Unwrap()
			for i := len(children) - 1; i >= 0; i-- {
				stack = append(stack, children[i])
			}
		case interface{ Unwrap() error }:
			if child := u.Unwrap(); child != nil {
				stack = append(stack, child)
			}
		}
	}
	return true
}

func typedError(err error) (Error, bool) {
	switch e := err.(type) {
	case Error:
		return e, true
	case *Error:
		if e != nil {
			return *e, true
		}
	}
	return Error{}, false
}

// AsError returns the first typed Error carried by err in document order,
// unwrapping wrapped and joined errors and accepting both Error and
// *Error. Document order is the errors.As rule for a single target type;
// a joined *Error stated first wins over a joined Error stated second, so
// its headers survive. The second result is false when err carries no
// typed Error.
func AsError(err error) (Error, bool) {
	var found Error
	ok := false
	walkErrors(err, func(cur error) bool {
		if e, isTyped := typedError(cur); isTyped {
			found, ok = e, true
			return false
		}
		return true
	})
	return found, ok
}

// CanonicalCode returns the error's canonical code. The set is closed: an
// unrecognized or empty code, and an error with no typed Error, all read
// as Unknown, so a dynamic code string cannot grow metric label
// cardinality through this function.
func CanonicalCode(err error) string {
	if e, ok := AsError(err); ok {
		if _, known := httpCodes[e.Code]; known {
			return e.Code
		}
	}
	return Unknown
}

// Unmapped reports whether any part of err has no stated client answer of
// its own: a plain error leaf, an unrecognized or empty code, or one of
// the codes that only classify an outcome (Unknown, ModelServerError,
// ModelServerClientError). Every joined half is checked, so a mapped half
// cannot hide an unmapped half from the counter. A wrapper around a mapped
// error is not itself unmapped. FormatError still answers these; Unmapped
// exists so callers can count how often the fallback answer is used.
func Unmapped(err error) bool {
	if err == nil {
		return true
	}
	unmapped := false
	complete := walkErrors(err, func(cur error) bool {
		if e, isTyped := typedError(cur); isTyped {
			switch e.Code {
			case Unknown, ModelServerError, ModelServerClientError:
				unmapped = true
			default:
				if _, known := httpCodes[e.Code]; !known {
					unmapped = true
				}
			}
			return !unmapped
		}
		// A plain leaf has no stated answer. A wrapper is judged by what
		// it wraps, so only leaves count here. A wrapper around nothing
		// (nil or all-nil children) wraps no answer either.
		switch u := cur.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range u.Unwrap() {
				if child != nil {
					return true
				}
			}
		case interface{ Unwrap() error }:
			if u.Unwrap() != nil {
				return true
			}
		}
		unmapped = true
		return false
	})
	return unmapped || !complete
}

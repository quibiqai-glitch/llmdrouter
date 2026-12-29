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

package p2p

import (
	"encoding"
	"encoding/gob"
	"math"
	"reflect"
	"sync"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
)

var (
	gobEncoderType      = reflect.TypeFor[gob.GobEncoder]()
	binaryMarshalerType = reflect.TypeFor[encoding.BinaryMarshaler]()
	encodedValueType    = reflect.TypeFor[fwkdl.EncodedValue]()
)

// opaqueEncoder reports whether gob encodes values of type t as opaque
// bytes from a GobEncoder or BinaryMarshaler implementation, which can
// carry state DeepEqual does not see.
func opaqueEncoder(t reflect.Type) bool {
	return t.Implements(gobEncoderType) || reflect.PointerTo(t).Implements(gobEncoderType) ||
		t.Implements(binaryMarshalerType) || reflect.PointerTo(t).Implements(binaryMarshalerType)
}

// mapKeyDeterministic reports whether DeepEqual predicts the gob encoding
// of map keys of type t. Keys are never walked value by value, so only
// plain bool, string and integer key kinds qualify: float and complex
// keys can carry a sign bit DeepEqual equates, struct, array and pointer
// keys can hide one (or an opaque encoding) in a field or element, and
// uintptr is not a portable gob integer. Named types with a qualifying
// underlying kind are allowed unless they encode opaquely.
func mapKeyDeterministic(t reflect.Type) bool {
	if opaqueValueType(t) {
		return false
	}
	switch t.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

// opaqueValueType reports whether values of type t encode through an
// opaque encoder or keep their own encoding, so DeepEqual cannot predict
// their encoded bytes. The verdict depends only on the type, so it is
// cached: reflect Implements checks on every walked node otherwise cost
// more than the clone retention they guard on the changed path. The
// verdict is computed without holding the cache lock.
var opaqueTypeCache struct {
	sync.RWMutex
	byType map[reflect.Type]bool
}

func opaqueValueType(t reflect.Type) bool {
	opaqueTypeCache.RLock()
	opaque, ok := opaqueTypeCache.byType[t]
	opaqueTypeCache.RUnlock()
	if ok {
		return opaque
	}
	opaque = opaqueEncoder(t) || t.Implements(encodedValueType) ||
		reflect.PointerTo(t).Implements(encodedValueType)
	opaqueTypeCache.Lock()
	if opaqueTypeCache.byType == nil {
		opaqueTypeCache.byType = make(map[reflect.Type]bool)
	}
	opaqueTypeCache.byType[t] = opaque
	opaqueTypeCache.Unlock()
	return opaque
}

// nilPointerValue reports whether value is a typed nil pointer. Such a
// value is a non-nil Cloneable interface, so a plain value == nil check
// misses it, yet Encode and Clone implementations may dereference the
// receiver and panic. Callers must treat it as a nil value and never call
// methods on it. Nil maps and slices are not rejected: they are legitimate
// encodable values whose Clone does not dereference a receiver.
func nilPointerValue(value fwkdl.Cloneable) bool {
	v := reflect.ValueOf(value)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// unchangedSinceSent reports whether value is equal to the clone of the
// value last sent and gob would encode both to the same bytes.
func unchangedSinceSent(value, prev fwkdl.Cloneable) bool {
	// Reject opaque and self-encoded values before DeepEqual: an
	// EncodedValue such as the metrics scrape clones to itself and its
	// Encoded method renews state under its own lock, so comparing the
	// whole value first would pay a full walk of a large value on every
	// republication, read state Encoded writes, and still take the
	// encode path.
	if t := reflect.TypeOf(value); t == nil || opaqueValueType(t) {
		return false
	}
	if !reflect.DeepEqual(value, prev) {
		return false
	}
	unchanged, _ := gobDeterministic(reflect.ValueOf(value), reflect.ValueOf(prev), 0, walkBudget)
	return unchanged
}

// walkBudget bounds the nodes gobDeterministic visits. The depth bound
// alone does not bound a value whose substructure is shared: a node
// reachable by many paths is walked once per path, so a shallow DAG can
// still expand exponentially. A value that exhausts the budget takes the
// encode path, which is always correct; the budget is far above the node
// count of the flat snapshot values this check exists for.
const walkBudget = 16384

// gobDeterministic walks two DeepEqual values and rejects shapes whose gob
// encoding DeepEqual cannot predict, returning the remaining budget. The
// depth bound keeps cyclic values on the encode path.
func gobDeterministic(a, b reflect.Value, depth, budget int) (bool, int) {
	budget--
	if depth > 32 || budget < 0 || !a.IsValid() || !b.IsValid() {
		return false, budget
	}
	if opaqueValueType(a.Type()) {
		return false, budget
	}
	switch a.Kind() {
	case reflect.Interface:
		// An interface field hides its dynamic type from any static
		// shape check: it can hold a sign-of-zero float DeepEqual
		// equates, or an opaque or self-encoded value whose state
		// DeepEqual cannot see. Never skip; the encode path and byte
		// comparison remain correct for every dynamic type.
		return false, budget
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() && b.IsNil(), budget
		}
		return gobDeterministic(a.Elem(), b.Elem(), depth+1, budget)
	case reflect.Struct:
		for i := range a.NumField() {
			// gob ignores unexported fields; embedded fields are walked
			// so promoted exported fields are still checked.
			if field := a.Type().Field(i); field.PkgPath != "" && !field.Anonymous {
				continue
			}
			var ok bool
			if ok, budget = gobDeterministic(a.Field(i), b.Field(i), depth+1, budget); !ok {
				return false, budget
			}
		}
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return false, budget
		}
		// DeepEqual already compared primitive elements; only float
		// sign and encoder shapes below need the walk. Walking a large
		// []byte element by element would dwarf the encode it skips.
		if !opaqueValueType(a.Type().Elem()) {
			switch a.Type().Elem().Kind() {
			case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
				reflect.String:
				return true, budget
			}
		}
		for i := range a.Len() {
			var ok bool
			if ok, budget = gobDeterministic(a.Index(i), b.Index(i), depth+1, budget); !ok {
				return false, budget
			}
		}
	case reflect.Map:
		if a.Len() != b.Len() || !mapKeyDeterministic(a.Type().Key()) {
			return false, budget
		}
		iter := a.MapRange()
		for iter.Next() {
			bv := b.MapIndex(iter.Key())
			if !bv.IsValid() {
				return false, budget
			}
			var ok bool
			if ok, budget = gobDeterministic(iter.Value(), bv, depth+1, budget); !ok {
				return false, budget
			}
		}
	case reflect.Float32, reflect.Float64:
		return math.Signbit(a.Float()) == math.Signbit(b.Float()), budget
	case reflect.Complex64, reflect.Complex128:
		ac, bc := a.Complex(), b.Complex()
		return math.Signbit(real(ac)) == math.Signbit(real(bc)) &&
			math.Signbit(imag(ac)) == math.Signbit(imag(bc)), budget
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return false, budget
	}
	return true, budget
}

// retainedClone returns the clone to retain for a sent value, or nil
// when no clone may be retained. A value whose shape can never take the
// unchanged skip (opaque or self-encoded, an interface field, a
// non-plain map key, or a shape past the walk budget) is not cloned at
// all: retaining it would pay the clone on every republication, and for
// a self-encoded value that clones to itself it would also retain the
// live value. A Clone that returns nil, or a typed nil pointer, likewise
// disables retention; callers fall back to comparing encoded bytes,
// which is always correct.
func retainedClone(value fwkdl.Cloneable) fwkdl.Cloneable {
	v := reflect.ValueOf(value)
	if !v.IsValid() {
		return nil
	}
	if ok, _ := gobDeterministic(v, v, 0, walkBudget); !ok {
		return nil
	}
	clone := value.Clone()
	if clone == nil || nilPointerValue(clone) {
		return nil
	}
	return clone
}

// sentClones drops the clones of values that failed to encode or fit.
// Each clone was taken in SetBatch immediately after its value was
// encoded, so a contributor that returns a live, later-mutated value
// cannot make a changed value look unchanged.
func sentClones(clones map[string]fwkdl.Cloneable, failures map[string]error) map[string]fwkdl.Cloneable {
	dropped := false
	for endpointID := range failures {
		if _, ok := clones[endpointID]; ok {
			dropped = true
			break
		}
	}
	if !dropped {
		return clones
	}
	kept := make(map[string]fwkdl.Cloneable, len(clones))
	for endpointID, clone := range clones {
		if _, failed := failures[endpointID]; !failed {
			kept[endpointID] = clone
		}
	}
	return kept
}

// refreshSentClone replaces the retained clone for a value whose encoded
// bytes did not change, keeping the sent bytes and send time. The entry is
// replaced rather than mutated so concurrent publishers holding the old
// pointer keep reading an immutable value.
func (s *P2PSyncer) refreshSentClone(key fwkdl.StateKey, endpointID string, prev *sentValue, clone fwkdl.Cloneable) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.sent[key][endpointID] == prev {
		s.sent[key][endpointID] = &sentValue{data: prev.data, value: clone, sentAt: prev.sentAt}
	}
}

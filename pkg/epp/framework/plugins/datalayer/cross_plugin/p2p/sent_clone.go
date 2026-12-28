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
	"encoding/gob"
	"math"
	"reflect"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
)

var (
	gobEncoderType   = reflect.TypeFor[gob.GobEncoder]()
	encodedValueType = reflect.TypeFor[fwkdl.EncodedValue]()
)

// unchangedSinceSent reports whether value is equal to the clone of the
// value last sent and gob would encode both to the same bytes.
func unchangedSinceSent(value, prev fwkdl.Cloneable) bool {
	if !reflect.DeepEqual(value, prev) {
		return false
	}
	return gobDeterministic(reflect.ValueOf(value), reflect.ValueOf(prev), 0)
}

// gobDeterministic walks two DeepEqual values and rejects shapes whose gob
// encoding DeepEqual cannot predict. The depth bound keeps cyclic values on
// the encode path.
func gobDeterministic(a, b reflect.Value, depth int) bool {
	if depth > 32 || !a.IsValid() || !b.IsValid() {
		return false
	}
	if a.Type().Implements(gobEncoderType) || reflect.PointerTo(a.Type()).Implements(gobEncoderType) ||
		a.Type().Implements(encodedValueType) || reflect.PointerTo(a.Type()).Implements(encodedValueType) {
		return false
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() && b.IsNil()
		}
		return gobDeterministic(a.Elem(), b.Elem(), depth+1)
	case reflect.Struct:
		for i := range a.NumField() {
			if !gobDeterministic(a.Field(i), b.Field(i), depth+1) {
				return false
			}
		}
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return false
		}
		// DeepEqual already compared primitive elements; only float
		// sign and encoder shapes below need the walk. Walking a large
		// []byte element by element would dwarf the encode it skips.
		switch a.Type().Elem().Kind() {
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.String:
			return true
		}
		for i := range a.Len() {
			if !gobDeterministic(a.Index(i), b.Index(i), depth+1) {
				return false
			}
		}
	case reflect.Map:
		if a.Len() != b.Len() {
			return false
		}
		iter := a.MapRange()
		for iter.Next() {
			bv := b.MapIndex(iter.Key())
			if !bv.IsValid() || !gobDeterministic(iter.Value(), bv, depth+1) {
				return false
			}
		}
	case reflect.Float32, reflect.Float64:
		return math.Signbit(a.Float()) == math.Signbit(b.Float())
	}
	return true
}

// cloneSentValues clones the values that will be recorded as sent, so a
// contributor that returns a live, later-mutated value cannot make a
// changed value look unchanged. Values that failed to encode or fit are
// not cloned.
func cloneSentValues(live map[string]fwkdl.Cloneable, failures map[string]error) map[string]fwkdl.Cloneable {
	clones := make(map[string]fwkdl.Cloneable, len(live))
	for endpointID, value := range live {
		if _, failed := failures[endpointID]; !failed {
			clones[endpointID] = value.Clone()
		}
	}
	return clones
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

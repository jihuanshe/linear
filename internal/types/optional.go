// Package types provides typed four-state GraphQL input helpers (unset,
// explicit null, zero/empty value, empty slice), Linear custom scalar wrappers
// (JSON vs JSONObject), and JSON field presence / semantic equality helpers.
package types

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
)

// Optional represents a non-nullable GraphQL input field that may be omitted
// or explicitly set (including zero values like "", 0, false, or []).
type Optional[T any] struct {
	Set   bool
	Value T
}

func Some[T any](v T) Optional[T] {
	return Optional[T]{Set: true, Value: v}
}

func (o Optional[T]) isSet() bool   { return o.Set }
func (o Optional[T]) isNull() bool  { return false }
func (o Optional[T]) rawValue() any { return o.Value }

// Nullable represents a nullable GraphQL input field with explicit presence
// and explicit null: unset (omitted), null (`null`), or value (`""`, `0`, `[]`, ...).
type Nullable[T any] struct {
	Set   bool
	Null  bool
	Value T
}

func NullOf[T any]() Nullable[T] {
	return Nullable[T]{Set: true, Null: true}
}

func ValueOf[T any](v T) Nullable[T] {
	return Nullable[T]{Set: true, Value: v}
}

func (n Nullable[T]) isSet() bool   { return n.Set }
func (n Nullable[T]) isNull() bool  { return n.Null }
func (n Nullable[T]) rawValue() any { return n.Value }

type triState interface {
	isSet() bool
	isNull() bool
	rawValue() any
}

// MarshalInput serializes a typed struct whose fields are Optional[T] or
// Nullable[T] (tagged with `json:"fieldName"`). Unset fields are omitted,
// explicit Null fields emit `null`, and empty non-nil slices emit `[]`.
func MarshalInput(input any) ([]byte, error) {
	rv := reflect.ValueOf(input)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return []byte("null"), nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil, fmt.Errorf("MarshalInput requires a struct, got %T", input)
	}
	rt := rv.Type()
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	for i := 0; i < rt.NumField(); i++ {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = sf.Name
		}
		fv := rv.Field(i)
		var valBytes []byte
		if ts, ok := fv.Interface().(triState); ok {
			if !ts.isSet() {
				continue
			}
			if ts.isNull() {
				valBytes = []byte("null")
			} else {
				v := ts.rawValue()
				valBytes = marshalNoEscapeSliceSafe(v)
			}
		} else {
			if strings.Contains(tag, ",omitempty") && fv.IsZero() {
				continue
			}
			valBytes = marshalNoEscapeSliceSafe(fv.Interface())
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		keyBytes, err := marshalCompactNoEscape(name)
		if err != nil {
			return nil, err
		}
		buf.Write(keyBytes)
		buf.WriteByte(':')
		buf.Write(valBytes)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func marshalNoEscapeSliceSafe(v any) []byte {
	rv := reflect.ValueOf(v)
	if rv.IsValid() && rv.Kind() == reflect.Slice && rv.IsNil() {
		return []byte("[]")
	}
	b, err := marshalCompactNoEscape(v)
	if err != nil {
		return []byte("null")
	}
	return b
}

func marshalCompactNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// InputToMap converts a typed input struct into a decoded map using MarshalInput
// so GraphQL variables preserve exact field presence and nil semantics.
func InputToMap(input any) (map[string]any, error) {
	raw, err := MarshalInput(input)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// JSONString models Linear's `scalar JSON`, which is encoded on the wire as a
// JSON string containing serialized JSON text (schema.graphql:19039-19041).
type JSONString struct {
	Value any
}

func (j JSONString) MarshalJSON() ([]byte, error) {
	inner, err := marshalCompactNoEscape(j.Value)
	if err != nil {
		return nil, err
	}
	return marshalCompactNoEscape(string(inner))
}

func (j *JSONString) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("JSON scalar must be a JSON-encoded string: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var inner any
	if err := dec.Decode(&inner); err != nil {
		return fmt.Errorf("invalid JSON text inside JSON scalar: %w", err)
	}
	j.Value = inner
	return nil
}

// JSONObject models Linear's `scalar JSONObject`, which is encoded on the wire
// as an embedded JSON object (schema.graphql:19044-19047).
type JSONObject map[string]any

func (j JSONObject) MarshalJSON() ([]byte, error) {
	if j == nil {
		return []byte("{}"), nil
	}
	return marshalCompactNoEscape(map[string]any(j))
}

func (j *JSONObject) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return fmt.Errorf("JSONObject scalar must be a JSON object: %w", err)
	}
	if m == nil {
		return fmt.Errorf("JSONObject scalar must not be null")
	}
	*j = JSONObject(m)
	return nil
}

// PresenceMap separates JSON field presence from null/empty values using
// two-value lookup over json.RawMessage.
type PresenceMap map[string]json.RawMessage

func ParsePresenceMap(raw []byte) (PresenceMap, error) {
	var pm PresenceMap
	if err := json.Unmarshal(raw, &pm); err != nil {
		return nil, err
	}
	if pm == nil {
		return nil, fmt.Errorf("expected JSON object, got null")
	}
	return pm, nil
}

func (p PresenceMap) Has(key string) bool {
	_, ok := p[key]
	return ok
}

func (p PresenceMap) Decode(key string) (value any, present bool, err error) {
	raw, ok := p[key]
	if !ok {
		return nil, false, nil
	}
	v, err := DecodePreservingNumbers(raw)
	return v, true, err
}

func DecodePreservingNumbers(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// SemanticEqual compares two decoded JSON values semantically:
// - strings compare by decoded Unicode value (`"<"` == `"\u003c"`)
// - numbers compare by exact rational value (json.Number / int / float64)
// - objects ignore key ordering
// - arrays preserve order (use SetEqual for unordered ID sets)
func SemanticEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if na, ok := toBigRat(a); ok {
		nb, ok2 := toBigRat(b)
		return ok2 && na.Cmp(nb) == 0
	}
	switch va := a.(type) {
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !SemanticEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, av := range va {
			bv, exists := vb[k]
			if !exists || !SemanticEqual(av, bv) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func toBigRat(v any) (*big.Rat, bool) {
	switch n := v.(type) {
	case json.Number:
		r, ok := new(big.Rat).SetString(string(n))
		return r, ok
	case int:
		return big.NewRat(int64(n), 1), true
	case int64:
		return big.NewRat(n, 1), true
	case float64:
		r := new(big.Rat).SetFloat64(n)
		return r, r != nil
	default:
		return nil, false
	}
}

// SetEqual compares two string ID collections ignoring order and duplicates.
func SetEqual(a, b []string) bool {
	sa := UniqueSorted(a)
	sb := UniqueSorted(b)
	return slices.Equal(sa, sb)
}

func UniqueSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := append([]string(nil), in...)
	slices.Sort(cp)
	return slices.Compact(cp)
}

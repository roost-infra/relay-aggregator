package acp

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf16"
)

// Wire-body JSON model.
//
// kernel/src/wire/*.ts operates on JSON.parse/JSON.stringify values: objects
// keep insertion order, numbers are IEEE doubles re-serialized with
// JavaScript's shortest round-trip formatting, and unknown fields survive a
// round trip verbatim. The port reuses this package's ordered JSON model
// (jsObject/jsArray, js_json.go) for wire bodies so codec output is
// byte-identical to JSON.stringify.
//
// The public codec API accepts an `any` produced by ParseWireJSON. The
// accessors below also understand encoding/json's map[string]any / []any, so
// callers that decode wire bodies with the standard library still work
// (object key order is then Go's sorted order, the one documented divergence).

// ParseWireJSON parses a wire body the way JSON.parse does, preserving object
// key insertion order. ok is false for invalid JSON.
func ParseWireJSON(text string) (any, bool) {
	return parseJSJSON(text)
}

// StringifyWireJSON renders a wire value the way JSON.stringify does.
func StringifyWireJSON(value any) string {
	return stringifyJSJSON(value)
}

// wireObjectOf builds an ordered object from alternating key/value pairs, in
// the order given. Optional fields are added with wireSet after construction.
func wireObjectOf(pairs ...any) *jsObject {
	object := newJSObject()
	for index := 0; index+1 < len(pairs); index += 2 {
		key, ok := pairs[index].(string)
		if !ok {
			panic("acp: wireObjectOf key is not a string")
		}
		object.set(key, pairs[index+1])
	}
	return object
}

// wireGet reads one property; absent and JSON null both yield nil.
func wireGet(value any, key string) any {
	switch typed := value.(type) {
	case *jsObject:
		property, _ := typed.get(key)
		return property
	case map[string]any:
		return typed[key]
	}
	return nil
}

// wireHas reports own-property presence (the JS `in` / hasOwn operator).
func wireHas(value any, key string) bool {
	switch typed := value.(type) {
	case *jsObject:
		_, ok := typed.get(key)
		return ok
	case map[string]any:
		_, ok := typed[key]
		return ok
	}
	return false
}

// wireGetString reads a property that must be a JSON string.
func wireGetString(value any, key string) (string, bool) {
	text, ok := wireGet(value, key).(string)
	return text, ok
}

// wireGetBool reports whether a property is the boolean true.
func wireGetBool(value any, key string) bool {
	flag, ok := wireGet(value, key).(bool)
	return ok && flag
}

// wireKeys returns the own keys of an object in order (sorted for plain maps,
// the only deterministic order Go offers).
func wireKeys(value any) []string {
	switch typed := value.(type) {
	case *jsObject:
		return append([]string{}, typed.keys...)
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		jsSortStrings(keys)
		return keys
	}
	return nil
}

// wireIsArray reports Array.isArray.
func wireIsArray(value any) bool {
	switch value.(type) {
	case *jsArray, []any:
		return true
	}
	return false
}

// wireArrayItems returns an array's items.
func wireArrayItems(value any) ([]any, bool) {
	switch typed := value.(type) {
	case *jsArray:
		return typed.items, true
	case []any:
		return typed, true
	}
	return nil, false
}

// wireIsObject reports `typeof value === "object" && value !== null` — JS
// objects including arrays, excluding null.
func wireIsObject(value any) bool {
	if value == nil {
		return false
	}
	switch value.(type) {
	case *jsObject, *jsArray, map[string]any, []any:
		return true
	}
	return false
}

// wireIsJSONObject reports a non-array object (the shape codecs index with
// dot access).
func wireIsJSONObject(value any) bool {
	switch value.(type) {
	case *jsObject, map[string]any:
		return true
	}
	return false
}

// wireOrderedObject returns a shallow ordered clone of an object, preserving
// key order for the ordered model and sorting plain-map keys. nil when the
// value is not an object. Used for spread rebuilds ({...raw, content: ...}).
func wireOrderedObject(value any) *jsObject {
	switch typed := value.(type) {
	case *jsObject:
		clone := newJSObject()
		for _, key := range typed.keys {
			clone.set(key, typed.values[key])
		}
		return clone
	case map[string]any:
		clone := newJSObject()
		keys := wireKeys(typed)
		for _, key := range keys {
			clone.set(key, typed[key])
		}
		return clone
	}
	return nil
}

// wirePlain deep-converts the ordered model into encoding/json's plain shapes
// (map[string]any / []any) for interop with the rest of the package.
func wirePlain(value any) any {
	switch typed := value.(type) {
	case *jsObject:
		out := make(map[string]any, len(typed.keys))
		for _, key := range typed.keys {
			out[key] = wirePlain(typed.values[key])
		}
		return out
	case *jsArray:
		out := make([]any, len(typed.items))
		for index, item := range typed.items {
			out[index] = wirePlain(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = wirePlain(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = wirePlain(item)
		}
		return out
	}
	return value
}

// jsTruthy mirrors JavaScript truthiness for JSON values.
func jsTruthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case float64:
		return typed != 0
	case int:
		return typed != 0
	case int64:
		return typed != 0
	case json.Number:
		parsed, err := typed.Float64()
		return err == nil && parsed != 0
	case string:
		return typed != ""
	}
	return true
}

// jsStringValue mirrors String(value) for the JSON values wire code feeds it.
func jsStringValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return "null"
	case string:
		return typed
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case float64:
		return jsNumberString(typed)
	case int:
		return jsNumberString(float64(typed))
	case int64:
		return jsNumberString(float64(typed))
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return typed.String()
		}
		return jsNumberString(parsed)
	case *jsArray:
		parts := make([]string, len(typed.items))
		for index, item := range typed.items {
			parts[index] = jsStringValue(item)
		}
		return strings.Join(parts, ",")
	case []any:
		parts := make([]string, len(typed))
		for index, item := range typed {
			parts[index] = jsStringValue(item)
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// jsCompareUTF16 orders two strings by UTF-16 code unit, the comparator
// Array.prototype.sort uses by default.
func jsCompareUTF16(left string, right string) int {
	leftUnits := utf16.Encode([]rune(left))
	rightUnits := utf16.Encode([]rune(right))
	limit := len(leftUnits)
	if len(rightUnits) < limit {
		limit = len(rightUnits)
	}
	for index := 0; index < limit; index++ {
		if leftUnits[index] < rightUnits[index] {
			return -1
		}
		if leftUnits[index] > rightUnits[index] {
			return 1
		}
	}
	switch {
	case len(leftUnits) < len(rightUnits):
		return -1
	case len(leftUnits) > len(rightUnits):
		return 1
	}
	return 0
}

// jsSortStrings sorts in place with JavaScript's default UTF-16 comparator.
func jsSortStrings(values []string) {
	sort.SliceStable(values, func(left, right int) bool {
		return jsCompareUTF16(values[left], values[right]) < 0
	})
}

// jsCodeUnitSlice mirrors text.slice(0, end) — JavaScript slices by UTF-16
// code unit, so astral characters count as two.
func jsCodeUnitSlice(text string, end int) string {
	if end <= 0 {
		return ""
	}
	units := utf16.Encode([]rune(text))
	if len(units) <= end {
		return text
	}
	return string(utf16.Decode(units[:end]))
}

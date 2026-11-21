package acp

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

// Ordered JSON model + JavaScript-compatible stringifier.
//
// hide-consumed.ts parses tool-call arguments with JSON.parse, edits them
// structurally and re-emits them with JSON.stringify. That round trip is
// byte-observable: JSON.stringify preserves object key insertion order, emits
// shortest round-trip numbers and only escapes the characters the JSON grammar
// forces. encoding/json cannot reproduce it (it sorts map keys and escapes
// <, >, & and U+2028/2029), so the port carries a minimal ordered representation
// and a faithful writer.

// jsObject is a JSON object preserving insertion order. Duplicate keys keep the
// first position and take the last value, exactly like JavaScript object
// assignment during JSON.parse.
type jsObject struct {
	keys   []string
	values map[string]any
}

func newJSObject() *jsObject {
	return &jsObject{keys: make([]string, 0), values: make(map[string]any)}
}

func (object *jsObject) get(key string) (any, bool) {
	value, ok := object.values[key]
	return value, ok
}

func (object *jsObject) set(key string, value any) {
	if _, ok := object.values[key]; !ok {
		object.keys = append(object.keys, key)
	}
	object.values[key] = value
}

func (object *jsObject) clone() *jsObject {
	clone := &jsObject{
		keys:   append([]string{}, object.keys...),
		values: make(map[string]any, len(object.values)),
	}
	for key, value := range object.values {
		clone.values[key] = value
	}
	return clone
}

// jsArray is a JSON array.
type jsArray struct {
	items []any
}

// parseJSJSON parses text the way JSON.parse does, into the ordered model.
// Returns ok=false on invalid JSON.
func parseJSJSON(text string) (any, bool) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	value, err := decodeJSValue(decoder)
	if err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	return value, true
}

func decodeJSValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if delimiter, ok := token.(json.Delim); ok {
		switch delimiter {
		case '{':
			object := newJSObject()
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, errors.New("acp: json object key is not a string")
				}
				value, err := decodeJSValue(decoder)
				if err != nil {
					return nil, err
				}
				object.set(key, value)
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return object, nil
		case '[':
			array := &jsArray{items: make([]any, 0)}
			for decoder.More() {
				value, err := decodeJSValue(decoder)
				if err != nil {
					return nil, err
				}
				array.items = append(array.items, value)
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return array, nil
		default:
			return nil, errors.New("acp: unexpected json delimiter")
		}
	}
	if number, ok := token.(json.Number); ok {
		value, err := strconv.ParseFloat(string(number), 64)
		if err != nil {
			var numError *strconv.NumError
			if errors.As(err, &numError) && errors.Is(numError.Err, strconv.ErrRange) {
				// JSON.parse("1e999") yields Infinity rather than throwing.
				return value, nil
			}
			return nil, err
		}
		return value, nil
	}
	return token, nil
}

// stringifyJSJSON renders the ordered model exactly as JSON.stringify would.
func stringifyJSJSON(value any) string {
	var builder strings.Builder
	writeJSValue(&builder, value)
	return builder.String()
}

func writeJSValue(builder *strings.Builder, value any) {
	switch typed := value.(type) {
	case nil:
		builder.WriteString("null")
	case bool:
		if typed {
			builder.WriteString("true")
		} else {
			builder.WriteString("false")
		}
	case float64:
		builder.WriteString(jsNumberString(typed))
	case float32:
		builder.WriteString(jsNumberString(float64(typed)))
	case int:
		builder.WriteString(jsNumberString(float64(typed)))
	case int32:
		builder.WriteString(jsNumberString(float64(typed)))
	case int64:
		builder.WriteString(jsNumberString(float64(typed)))
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			builder.WriteString("null")
			return
		}
		builder.WriteString(jsNumberString(parsed))
	case string:
		writeJSString(builder, typed)
	case map[string]any:
		// JSON.parse keeps insertion order; a Go map has none, so wire code
		// that mixes standard-library decoded values into an ordered
		// stringify falls back to the deterministic sorted order.
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		jsSortStrings(keys)
		builder.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				builder.WriteByte(',')
			}
			writeJSString(builder, key)
			builder.WriteByte(':')
			writeJSValue(builder, typed[key])
		}
		builder.WriteByte('}')
	case []any:
		builder.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				builder.WriteByte(',')
			}
			writeJSValue(builder, item)
		}
		builder.WriteByte(']')
	case *jsObject:
		builder.WriteByte('{')
		for index, key := range typed.keys {
			if index > 0 {
				builder.WriteByte(',')
			}
			writeJSString(builder, key)
			builder.WriteByte(':')
			writeJSValue(builder, typed.values[key])
		}
		builder.WriteByte('}')
	case *jsArray:
		builder.WriteByte('[')
		for index, item := range typed.items {
			if index > 0 {
				builder.WriteByte(',')
			}
			writeJSValue(builder, item)
		}
		builder.WriteByte(']')
	default:
		builder.WriteString("null")
	}
}

// writeJSString escapes exactly what JSON.stringify escapes: quote, backslash,
// the C0 controls, and lone surrogates (unreachable from a Go string).
func writeJSString(builder *strings.Builder, text string) {
	builder.WriteByte('"')
	for _, r := range text {
		switch r {
		case '"':
			builder.WriteString(`\"`)
		case '\\':
			builder.WriteString(`\\`)
		case '\b':
			builder.WriteString(`\b`)
		case '\f':
			builder.WriteString(`\f`)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		default:
			if r < 0x20 {
				builder.WriteString(`\u00`)
				builder.WriteByte(lowerHexDigit(byte(r) >> 4))
				builder.WriteByte(lowerHexDigit(byte(r) & 0x0F))
			} else {
				builder.WriteRune(r)
			}
		}
	}
	builder.WriteByte('"')
}

func lowerHexDigit(value byte) byte {
	if value < 10 {
		return '0' + value
	}
	return 'a' + (value - 10)
}

// jsNumberString mirrors Number::toString / JSON.stringify number formatting:
// the shortest round-trip decimal, plain for 1e-6 <= |x| < 1e21 and exponential
// with an explicit sign otherwise. NaN/Infinity serialize as null.
func jsNumberString(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "null"
	}
	if value == 0 {
		return "0"
	}
	sign := ""
	if value < 0 {
		sign = "-"
		value = -value
	}
	mantissa := strconv.FormatFloat(value, 'e', -1, 64)
	exponentIndex := strings.IndexByte(mantissa, 'e')
	exponent, _ := strconv.Atoi(mantissa[exponentIndex+1:])
	digits := strings.Replace(mantissa[:exponentIndex], ".", "", 1)
	digitCount := len(digits)
	pointPosition := exponent + 1

	switch {
	case digitCount <= pointPosition && pointPosition <= 21:
		return sign + digits + strings.Repeat("0", pointPosition-digitCount)
	case 0 < pointPosition && pointPosition <= 21:
		return sign + digits[:pointPosition] + "." + digits[pointPosition:]
	case -6 < pointPosition && pointPosition <= 0:
		return sign + "0." + strings.Repeat("0", -pointPosition) + digits
	}
	head := digits[:1]
	tail := ""
	if digitCount > 1 {
		tail = "." + digits[1:]
	}
	exponentSign := "+"
	if pointPosition-1 < 0 {
		exponentSign = "-"
	}
	exponentValue := pointPosition - 1
	if exponentValue < 0 {
		exponentValue = -exponentValue
	}
	return sign + head + tail + "e" + exponentSign + strconv.Itoa(exponentValue)
}

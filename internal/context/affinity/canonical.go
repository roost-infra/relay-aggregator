// Package affinity implements billion-context's anonymous session identity:
// a wire-neutral canonical projection of a conversation (src/affinity-neutral.ts)
// plus the progressive prefix-hash chain and full-prefix resolver
// (src/prefix-affinity.ts, docs/session-identity.md).
//
// The identity of an anonymous conversation rests only on the messages the
// client replays. Environment (system prompt, tools, model, credentials) never
// enters the hash, and matching is byte-exact and head-anchored: a truncated,
// edited or branched history forges a new session instead of adopting another
// conversation's state.
package affinity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// churnKeys are transport/identity decorations that providers re-mint when a
// request is re-serialized (model switch, protocol translation, cache mark
// shift). They are dropped from canonical projections and from the raw-message
// fallback so identity survives re-serialization. The list mirrors
// billion-context NORM_CHURN_KEYS (src/prefix-affinity.ts).
var churnKeys = map[string]bool{
	"cache_control":             true,
	"id":                        true,
	"signature":                 true,
	"tool_use_id":               true,
	"server_tool_use_id":        true,
	"web_search_tool_result_id": true,
}

// CanonicalJSON renders value as deterministic JSON: object keys sorted
// recursively, numbers normalized, no insignificant whitespace. Two decodes of
// the same logical value always produce the same bytes.
//
// It is exported for diagnostics and tests; identity hashing uses the internal
// churn-dropping variant for raw-message fallbacks.
func CanonicalJSON(value any) string { return canonicalJSON(value, false) }

func canonicalJSON(value any, dropChurn bool) string {
	var b strings.Builder
	writeCanonical(&b, value, dropChurn)
	return b.String()
}

func writeCanonical(b *strings.Builder, value any, dropChurn bool) {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		b.WriteString(quoteJSONString(v))
	case json.Number:
		b.WriteString(canonicalNumber(v))
	case float64:
		b.WriteString(canonicalFloat(v))
	case float32:
		b.WriteString(canonicalFloat(float64(v)))
	case int:
		b.WriteString(strconv.FormatInt(int64(v), 10))
	case int8:
		b.WriteString(strconv.FormatInt(int64(v), 10))
	case int16:
		b.WriteString(strconv.FormatInt(int64(v), 10))
	case int32:
		b.WriteString(strconv.FormatInt(int64(v), 10))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case uint:
		b.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint8:
		b.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint16:
		b.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint32:
		b.WriteString(strconv.FormatUint(uint64(v), 10))
	case uint64:
		b.WriteString(strconv.FormatUint(v, 10))
	case json.RawMessage:
		decoded, err := decodeJSONValue(v)
		if err != nil {
			b.WriteString(quoteJSONString(string(v)))
			return
		}
		writeCanonical(b, decoded, dropChurn)
	case []any:
		b.WriteByte('[')
		for i, entry := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, entry, dropChurn)
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, entry := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(quoteJSONString(entry))
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			if dropChurn && churnKeys[key] {
				continue
			}
			keys = append(keys, key)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(quoteJSONString(key))
			b.WriteByte(':')
			writeCanonical(b, v[key], dropChurn)
		}
		b.WriteByte('}')
	default:
		// Unknown Go shape (typed map/struct/slice): round-trip through
		// encoding/json so the canonicalizer stays total and deterministic.
		raw, err := json.Marshal(value)
		if err != nil {
			b.WriteString(quoteJSONString(fmt.Sprint(value)))
			return
		}
		decoded, err := decodeJSONValue(raw)
		if err != nil {
			b.WriteString(quoteJSONString(string(raw)))
			return
		}
		writeCanonical(b, decoded, dropChurn)
	}
}

func quoteJSONString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return `""`
	}
	out := buf.String()
	return strings.TrimSuffix(out, "\n")
}

// canonicalNumber normalizes a JSON number literal. Integers keep full
// precision (no float64 round-trip, which could collapse two distinct ids into
// one identity). Decimal/exponent literals are reduced exactly and printed as
// the shortest exact decimal.
func canonicalNumber(n json.Number) string {
	literal := string(n)
	if literal == "" {
		return "0"
	}
	if !strings.ContainsAny(literal, ".eE") {
		i, ok := new(big.Int).SetString(literal, 10)
		if !ok {
			return literal
		}
		return i.String()
	}
	r, ok := new(big.Rat).SetString(literal)
	if !ok {
		return literal
	}
	return canonicalRat(r)
}

func canonicalFloat(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null" // JSON has no NaN/Inf.
	}
	if f == 0 {
		return "0" // collapse -0
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// canonicalRat prints an exact terminating decimal. A rational whose
// denominator has a prime factor other than 2 or 5 (not reachable from JSON
// decimal literals, but reachable programmatically) falls back to the exact
// "num/den" form rather than a lossy approximation.
func canonicalRat(r *big.Rat) string {
	if r.IsInt() {
		return r.Num().String()
	}
	den := new(big.Int).Set(r.Denom())
	twos := 0
	fives := 0
	two := big.NewInt(2)
	five := big.NewInt(5)
	rem := new(big.Int)
	for {
		q := new(big.Int)
		q.QuoRem(den, two, rem)
		if rem.Sign() != 0 {
			break
		}
		den = q
		twos++
	}
	for {
		q := new(big.Int)
		q.QuoRem(den, five, rem)
		if rem.Sign() != 0 {
			break
		}
		den = q
		fives++
	}
	if den.Cmp(big.NewInt(1)) != 0 {
		return r.RatString()
	}
	precision := twos
	if fives > precision {
		precision = fives
	}
	if precision > 64 {
		// Explicit exponent literals (1e-1000) would otherwise allocate huge
		// decimal strings. The exact rational form is deterministic and keeps
		// distinct values distinct.
		return r.RatString()
	}
	return r.FloatString(precision)
}

// decodeJSONValue decodes bytes into JSON with numbers preserved as
// json.Number, so canonicalization never loses integer precision.
func decodeJSONValue(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	// Reject trailing garbage so a malformed "arguments" string cannot alias a
	// valid prefix plus decoration.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("affinity: trailing JSON content")
	}
	return value, nil
}

// DecodeJSONValue is the exported form of the canonical decoder, used by the
// projection's callers and tests.
func DecodeJSONValue(data []byte) (any, error) { return decodeJSONValue(data) }

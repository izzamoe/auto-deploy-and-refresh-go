package ops

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Canonical JSON and the action hash (003 F, FR-032, R-F3).
//
// A proposal is approved for one exact action. The hash that binds the approval is
// sha256 over a canonical encoding, so the same logical action always hashes the same way
// whatever the order of keys in the caller's JSON or the Go type that held it:
//
//   - object keys sorted by their UTF-8 bytes (the same order as Unicode code points),
//   - no insignificant whitespace, arrays keep their order,
//   - strings escaped minimally: \" \\ \b \t \n \f \r, other control characters as \u00xx
//     (lower-case hex); '<', '>', '&', '/', U+2028/2029 and non-ASCII are written as they are,
//   - numbers: an integer literal is kept digit for digit (no float rounding of ids), any
//     other number is the shortest float64 form in the ES6/RFC 8785 style,
//   - NaN, infinities and strings that are not valid UTF-8 are errors.
//
// Strings are not NFC-normalised: the hash is computed by the server from the values it
// stored, never compared with a client-computed hash. [NEEDS CLARIFICATION: normalise if a
// client is ever to compute the hash itself.]

// CanonicalJSON returns the canonical encoding of v (any value encoding/json accepts, or
// the result of decoding JSON with UseNumber).
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("canonical json: %w", err)
	}
	// json.Marshal silently turns invalid UTF-8 into U+FFFD; two different byte strings
	// would then hash alike, so it is refused first.
	if err := requireUTF8(reflect.ValueOf(v)); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, fmt.Errorf("canonical json: %w", err)
	}
	var out bytes.Buffer
	if err := writeCanonical(&out, tree); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

var errInvalidUTF8 = errors.New("canonical json: string is not valid UTF-8")

func requireUTF8(v reflect.Value) error {
	if !v.IsValid() {
		return nil
	}
	switch v.Kind() {
	case reflect.String:
		if !utf8.ValidString(v.String()) {
			return errInvalidUTF8
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			return requireUTF8(v.Elem())
		}
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return nil // []byte is base64 in JSON
		}
		for i := 0; i < v.Len(); i++ {
			if err := requireUTF8(v.Index(i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			if iter.Key().Kind() == reflect.String && !utf8.ValidString(iter.Key().String()) {
				return errInvalidUTF8
			}
			if err := requireUTF8(iter.Value()); err != nil {
				return err
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				if err := requireUTF8(v.Field(i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func writeCanonical(out *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(t))
	case string:
		writeCanonicalString(out, t)
	case json.Number:
		s, err := canonicalNumber(t.String())
		if err != nil {
			return err
		}
		out.WriteString(s)
	case []any:
		out.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonical(out, e); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys) // byte order of the UTF-8 encoding
		out.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			writeCanonicalString(out, k)
			out.WriteByte(':')
			if err := writeCanonical(out, t[k]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return fmt.Errorf("canonical json: unexpected %T", v)
	}
	return nil
}

func writeCanonicalString(out *bytes.Buffer, s string) {
	const hexDigits = "0123456789abcdef"
	out.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			out.WriteString(`\"`)
		case c == '\\':
			out.WriteString(`\\`)
		case c == '\b':
			out.WriteString(`\b`)
		case c == '\t':
			out.WriteString(`\t`)
		case c == '\n':
			out.WriteString(`\n`)
		case c == '\f':
			out.WriteString(`\f`)
		case c == '\r':
			out.WriteString(`\r`)
		case c < 0x20:
			out.WriteString(`\u00`)
			out.WriteByte(hexDigits[c>>4])
			out.WriteByte(hexDigits[c&0xf])
		default:
			out.WriteByte(c) // multi-byte UTF-8 sequences pass through byte for byte
		}
	}
	out.WriteByte('"')
}

// canonicalNumber normalises a JSON number literal.
func canonicalNumber(lit string) (string, error) {
	if !strings.ContainsAny(lit, ".eE") {
		if lit == "-0" {
			return "0", nil
		}
		return lit, nil // an integer literal keeps every digit
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return "", fmt.Errorf("canonical json: number %q is not representable", lit)
	}
	if f == 0 {
		return "0", nil
	}
	abs := math.Abs(f)
	format := byte('f')
	if abs < 1e-6 || abs >= 1e21 {
		format = 'e'
	}
	s := strconv.FormatFloat(f, format, -1, 64)
	if format == 'e' {
		// e-09 -> e-9, as ES6 Number::toString does.
		if n := len(s); n >= 4 && s[n-4] == 'e' && s[n-3] == '-' && s[n-2] == '0' {
			s = s[:n-2] + s[n-1:]
		}
	}
	return s, nil
}

// ActionEnvelope is the canonical document the action hash covers:
// {"action","appId"(null when the action has no app),"params","target","v":1}.
// target is the state fingerprint the approval is valid against.
func ActionEnvelope(action string, appID *string, params any, target string) ([]byte, error) {
	var app any
	if appID != nil {
		app = *appID
	}
	return CanonicalJSON(map[string]any{"v": 1, "action": action, "appId": app, "params": params, "target": target})
}

// ActionHash is the hex sha256 of ActionEnvelope.
func ActionHash(action string, appID *string, params any, target string) (string, error) {
	env, err := ActionEnvelope(action, appID, params, target)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(env)
	return hex.EncodeToString(sum[:]), nil
}

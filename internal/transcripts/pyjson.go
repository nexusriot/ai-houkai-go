package transcripts

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A small JSON reader that accepts and keeps what Python's json does.
// encoding/json loses three things the rendered text depends on: the order of
// object keys, the difference between 1 and 1.0, and integers beyond float64.
// It also refuses NaN and Infinity, which Python reads and writes.
//
// Values are nil, bool, string, integer, float64, []any and *object.

// integer is a whole number in canonical decimal form.
type integer string

// object is a JSON object in insertion order; a repeated key keeps its first
// position and its last value, like a dict.
type object struct {
	keys   []string
	values map[string]any
}

// get returns the value of key, or nil. A nil object is an empty one.
func (o *object) get(key string) any {
	if o == nil {
		return nil
	}
	return o.values[key]
}

func (o *object) has(key string) bool {
	if o == nil {
		return false
	}
	_, ok := o.values[key]
	return ok
}

var errJSON = errors.New("invalid JSON")

// maxDepth bounds recursion on hostile input; Python raises RecursionError.
const maxDepth = 10000

// maxIntDigits is Python's limit on converting a decimal string to an int.
const maxIntDigits = 4300

type jsonReader struct {
	s     string
	i     int
	depth int
}

// parseJSON is json.loads for a str.
func parseJSON(s string) (any, error) {
	r := &jsonReader{s: s}
	r.space()
	v, err := r.value()
	if err != nil {
		return nil, err
	}
	r.space()
	if r.i != len(s) {
		return nil, errJSON
	}
	return v, nil
}

func (r *jsonReader) space() {
	for r.i < len(r.s) {
		switch r.s[r.i] {
		case ' ', '\t', '\n', '\r':
			r.i++
		default:
			return
		}
	}
}

// peek returns the current byte, or 0 at the end.
func (r *jsonReader) peek() byte {
	if r.i < len(r.s) {
		return r.s[r.i]
	}
	return 0
}

func (r *jsonReader) value() (any, error) {
	switch r.peek() {
	case '"':
		return r.str()
	case '{':
		return r.object()
	case '[':
		return r.array()
	}
	for _, w := range []struct {
		text  string
		value any
	}{
		{"null", nil}, {"true", true}, {"false", false}, {"NaN", math.NaN()},
		{"Infinity", math.Inf(1)}, {"-Infinity", math.Inf(-1)},
	} {
		if strings.HasPrefix(r.s[r.i:], w.text) {
			r.i += len(w.text)
			return w.value, nil
		}
	}
	return r.number()
}

func (r *jsonReader) object() (any, error) {
	if r.depth++; r.depth > maxDepth {
		return nil, errJSON
	}
	defer func() { r.depth-- }()
	r.i++
	o := &object{values: map[string]any{}}
	r.space()
	if r.peek() == '}' {
		r.i++
		return o, nil
	}
	for {
		if r.peek() != '"' {
			return nil, errJSON
		}
		key, err := r.str()
		if err != nil {
			return nil, err
		}
		r.space()
		if r.peek() != ':' {
			return nil, errJSON
		}
		r.i++
		r.space()
		v, err := r.value()
		if err != nil {
			return nil, err
		}
		if !o.has(key) {
			o.keys = append(o.keys, key)
		}
		o.values[key] = v
		r.space()
		switch r.peek() {
		case ',':
			r.i++
			r.space()
		case '}':
			r.i++
			return o, nil
		default:
			return nil, errJSON
		}
	}
}

func (r *jsonReader) array() (any, error) {
	if r.depth++; r.depth > maxDepth {
		return nil, errJSON
	}
	defer func() { r.depth-- }()
	r.i++
	list := []any{}
	r.space()
	if r.peek() == ']' {
		r.i++
		return list, nil
	}
	for {
		v, err := r.value()
		if err != nil {
			return nil, err
		}
		list = append(list, v)
		r.space()
		switch r.peek() {
		case ',':
			r.i++
			r.space()
		case ']':
			r.i++
			return list, nil
		default:
			return nil, errJSON
		}
	}
}

func (r *jsonReader) str() (string, error) {
	r.i++
	start := r.i
	var b strings.Builder
	for r.i < len(r.s) {
		c := r.s[r.i]
		switch {
		case c == '"':
			tail := r.s[start:r.i]
			r.i++
			if b.Len() == 0 {
				return tail, nil
			}
			b.WriteString(tail)
			return b.String(), nil
		case c < 0x20:
			return "", errJSON
		case c != '\\':
			r.i++
			continue
		}
		b.WriteString(r.s[start:r.i])
		r.i++
		esc := r.peek()
		r.i++
		switch esc {
		case '"', '\\', '/':
			b.WriteByte(esc)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			c, ok := r.hex4()
			if !ok {
				return "", errJSON
			}
			if c >= 0xd800 && c < 0xdc00 && strings.HasPrefix(r.s[r.i:], `\u`) {
				back := r.i
				r.i += 2
				low, ok := r.hex4()
				if ok && low >= 0xdc00 && low < 0xe000 {
					c = 0x10000 + (c-0xd800)<<10 + (low - 0xdc00)
				} else {
					r.i = back
				}
			}
			// A lone surrogate has no UTF-8 form; WriteRune makes it U+FFFD.
			b.WriteRune(c)
		default:
			return "", errJSON
		}
		start = r.i
	}
	return "", errJSON
}

func (r *jsonReader) hex4() (rune, bool) {
	if r.i+4 > len(r.s) {
		return 0, false
	}
	var v rune
	for _, c := range []byte(r.s[r.i : r.i+4]) {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c -= 'a' - 10
		case c >= 'A' && c <= 'F':
			c -= 'A' - 10
		default:
			return 0, false
		}
		v = v<<4 | rune(c)
	}
	r.i += 4
	return v, true
}

func (r *jsonReader) digits() int {
	from := r.i
	for c := r.peek(); c >= '0' && c <= '9'; c = r.peek() {
		r.i++
	}
	return r.i - from
}

func (r *jsonReader) number() (any, error) {
	start := r.i
	if r.peek() == '-' {
		r.i++
	}
	digits := 1
	if r.peek() == '0' {
		r.i++
	} else if digits = r.digits(); digits == 0 {
		return nil, errJSON
	}
	end := r.i
	// A fraction or exponent without digits is not part of the number.
	if r.peek() == '.' {
		r.i++
		if r.digits() > 0 {
			end = r.i
		}
		r.i = end
	}
	if c := r.peek(); c == 'e' || c == 'E' {
		r.i++
		if c := r.peek(); c == '+' || c == '-' {
			r.i++
		}
		if r.digits() > 0 {
			end = r.i
		}
		r.i = end
	}
	text := r.s[start:end]
	if strings.ContainsAny(text, ".eE") {
		// Out of range is ±Inf, as in Python.
		f, err := strconv.ParseFloat(text, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, errJSON
		}
		return f, nil
	}
	if digits > maxIntDigits {
		return nil, errJSON
	}
	if text == "-0" {
		text = "0"
	}
	return integer(text), nil
}

// truthy is Python's bool(v).
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case integer:
		return v != "0"
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case *object:
		return len(v.keys) > 0
	}
	return true
}

// or is Python's a or b or ...: the first truthy value, else the last one.
func or(values ...any) any {
	for _, v := range values {
		if truthy(v) {
			return v
		}
	}
	return values[len(values)-1]
}

// asInt is isinstance(v, int) with its value; a bool is an int in Python.
func asInt(v any) (*big.Int, bool) {
	switch v := v.(type) {
	case bool:
		if v {
			return big.NewInt(1), true
		}
		return new(big.Int), true
	case integer:
		return new(big.Int).SetString(string(v), 10)
	}
	return nil, false
}

func formatFloat(f float64) string {
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	exp, _ := strconv.Atoi(s[strings.IndexByte(s, 'e')+1:])
	if exp < -4 || exp >= 16 {
		return s
	}
	s = strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// str is Python's str(v).
func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b strings.Builder
	writeRepr(&b, v)
	return b.String()
}

// repr is Python's repr(v).
func repr(v any) string {
	var b strings.Builder
	writeRepr(&b, v)
	return b.String()
}

func writeRepr(b *strings.Builder, v any) {
	switch v := v.(type) {
	case nil:
		b.WriteString("None")
	case bool:
		if v {
			b.WriteString("True")
		} else {
			b.WriteString("False")
		}
	case integer:
		b.WriteString(string(v))
	case float64:
		switch {
		case math.IsNaN(v):
			b.WriteString("nan")
		case math.IsInf(v, 1):
			b.WriteString("inf")
		case math.IsInf(v, -1):
			b.WriteString("-inf")
		default:
			b.WriteString(formatFloat(v))
		}
	case string:
		quoteRepr(b, v)
	case []any:
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteString(", ")
			}
			writeRepr(b, e)
		}
		b.WriteByte(']')
	case *object:
		b.WriteByte('{')
		for i, k := range v.keys {
			if i > 0 {
				b.WriteString(", ")
			}
			quoteRepr(b, k)
			b.WriteString(": ")
			writeRepr(b, v.values[k])
		}
		b.WriteByte('}')
	}
}

func quoteRepr(b *strings.Builder, s string) {
	quote := '\''
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	b.WriteRune(quote)
	for _, r := range s {
		switch {
		case r == quote || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(b, `\u%04x`, r)
		default:
			fmt.Fprintf(b, `\U%08x`, r)
		}
	}
	b.WriteRune(quote)
}

// dumps is json.dumps(v, ensure_ascii=False, sort_keys=True).
func dumps(v any) string {
	var b strings.Builder
	writeJSON(&b, v)
	return b.String()
}

func writeJSON(b *strings.Builder, v any) {
	switch v := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case integer:
		b.WriteString(string(v))
	case float64:
		switch {
		case math.IsNaN(v):
			b.WriteString("NaN")
		case math.IsInf(v, 1):
			b.WriteString("Infinity")
		case math.IsInf(v, -1):
			b.WriteString("-Infinity")
		default:
			b.WriteString(formatFloat(v))
		}
	case string:
		quoteJSON(b, v)
	case []any:
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteString(", ")
			}
			writeJSON(b, e)
		}
		b.WriteByte(']')
	case *object:
		// Byte order of UTF-8 is code point order, which is how Python sorts.
		keys := append([]string(nil), v.keys...)
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			quoteJSON(b, k)
			b.WriteString(": ")
			writeJSON(b, v.values[k])
		}
		b.WriteByte('}')
	}
}

func quoteJSON(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\b':
			b.WriteString(`\b`)
		case c == '\f':
			b.WriteString(`\f`)
		case c < 0x20:
			fmt.Fprintf(b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
}

// parseJSONBytes is json.loads for bytes, which wants strict UTF-8 but lets a
// byte order mark and encoded surrogates through.
func parseJSONBytes(data []byte) (any, error) {
	s := strings.TrimPrefix(string(data), "\ufeff")
	if utf8.ValidString(s) {
		return parseJSON(s)
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if i+2 >= len(s) || s[i] != 0xed || s[i+1]&0xe0 != 0xa0 || s[i+2]&0xc0 != 0x80 {
				return nil, errJSON
			}
			size = 3
		}
		b.WriteRune(r)
		i += size
	}
	return parseJSON(b.String())
}

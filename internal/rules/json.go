package rules

import (
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// The rule payload is read with a small strict JSON reader instead of
// encoding/json, because encoding/json silently keeps the last of duplicate
// keys, replaces invalid UTF-8 with U+FFFD and converts numbers to float64.
// This reader rejects all three, keeps numbers as their exact literal text,
// records byte offsets for error locations and bounds nesting.

const (
	// MaxPayloadBytes is the publish payload limit, checked before decoding.
	MaxPayloadBytes = 1 << 20
	// maxJSONNesting bounds structural nesting while reading, so a hostile
	// document cannot exhaust the stack. Expression depth (6) is enforced
	// separately, with field paths, during decoding.
	maxJSONNesting = 64
)

type kind uint8

const (
	kNull kind = iota
	kBool
	kNumber
	kString
	kArray
	kObject
)

func (k kind) String() string {
	return [...]string{"null", "boolean", "number", "string", "array", "object"}[k]
}

type member struct {
	key string
	val *node
}

// node is one JSON value. Numbers keep their literal text.
type node struct {
	kind kind
	off  int // byte offset of the value's first byte
	end  int // byte offset just past the value
	b    bool
	str  string // string value, or number literal
	arr  []*node
	obj  []member // document order
}

// ParseError is a malformed-JSON error with its location.
type ParseError struct {
	Offset int // byte offset
	Line   int // 1-based
	Column int // 1-based, in bytes
	Msg    string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("invalid JSON at line %d, column %d (byte %d): %s", e.Line, e.Column, e.Offset, e.Msg)
}

type reader struct {
	data  []byte
	pos   int
	depth int
}

func parseJSON(data []byte) (*node, error) {
	r := &reader{data: data}
	r.ws()
	v, err := r.value()
	if err != nil {
		return nil, err
	}
	r.ws()
	if r.pos != len(r.data) {
		return nil, r.fail(r.pos, "unexpected data after the top-level value")
	}
	return v, nil
}

func (r *reader) fail(off int, format string, args ...any) *ParseError {
	line, col := 1, 1
	for i := 0; i < off && i < len(r.data); i++ {
		if r.data[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return &ParseError{Offset: off, Line: line, Column: col, Msg: fmt.Sprintf(format, args...)}
}

func (r *reader) ws() {
	for r.pos < len(r.data) {
		switch r.data[r.pos] {
		case ' ', '\t', '\n', '\r':
			r.pos++
		default:
			return
		}
	}
}

func (r *reader) value() (*node, error) {
	n, err := r.value1()
	if err != nil {
		return nil, err
	}
	n.end = r.pos
	return n, nil
}

func (r *reader) value1() (*node, error) {
	if r.pos >= len(r.data) {
		return nil, r.fail(r.pos, "unexpected end of input")
	}
	start := r.pos
	switch c := r.data[r.pos]; {
	case c == '{':
		return r.object()
	case c == '[':
		return r.array()
	case c == '"':
		s, err := r.string()
		if err != nil {
			return nil, err
		}
		return &node{kind: kString, off: start, str: s}, nil
	case c == 't':
		return r.literal("true", &node{kind: kBool, off: start, b: true})
	case c == 'f':
		return r.literal("false", &node{kind: kBool, off: start})
	case c == 'n':
		return r.literal("null", &node{kind: kNull, off: start})
	case c == '-' || (c >= '0' && c <= '9'):
		return r.number()
	default:
		return nil, r.fail(start, "unexpected character %q", c)
	}
}

func (r *reader) literal(word string, n *node) (*node, error) {
	if !strings.HasPrefix(string(r.data[r.pos:min(len(r.data), r.pos+len(word))]), word) {
		return nil, r.fail(r.pos, "invalid literal")
	}
	r.pos += len(word)
	return n, nil
}

func (r *reader) enter(off int) error {
	r.depth++
	if r.depth > maxJSONNesting {
		return r.fail(off, "nesting deeper than %d levels", maxJSONNesting)
	}
	return nil
}

func (r *reader) object() (*node, error) {
	n := &node{kind: kObject, off: r.pos}
	if err := r.enter(r.pos); err != nil {
		return nil, err
	}
	r.pos++ // {
	r.ws()
	if r.pos < len(r.data) && r.data[r.pos] == '}' {
		r.pos++
		r.depth--
		return n, nil
	}
	seen := map[string]bool{}
	for {
		r.ws()
		if r.pos >= len(r.data) || r.data[r.pos] != '"' {
			return nil, r.fail(r.pos, "expected a string object key")
		}
		keyOff := r.pos
		key, err := r.string()
		if err != nil {
			return nil, err
		}
		if seen[key] {
			return nil, r.fail(keyOff, "duplicate key %q", key)
		}
		seen[key] = true
		r.ws()
		if r.pos >= len(r.data) || r.data[r.pos] != ':' {
			return nil, r.fail(r.pos, "expected ':' after object key")
		}
		r.pos++
		r.ws()
		v, err := r.value()
		if err != nil {
			return nil, err
		}
		n.obj = append(n.obj, member{key: key, val: v})
		r.ws()
		if r.pos >= len(r.data) {
			return nil, r.fail(r.pos, "unexpected end of input in object")
		}
		switch r.data[r.pos] {
		case ',':
			r.pos++
		case '}':
			r.pos++
			r.depth--
			return n, nil
		default:
			return nil, r.fail(r.pos, "expected ',' or '}' in object")
		}
	}
}

func (r *reader) array() (*node, error) {
	n := &node{kind: kArray, off: r.pos}
	if err := r.enter(r.pos); err != nil {
		return nil, err
	}
	r.pos++ // [
	r.ws()
	if r.pos < len(r.data) && r.data[r.pos] == ']' {
		r.pos++
		r.depth--
		return n, nil
	}
	for {
		r.ws()
		v, err := r.value()
		if err != nil {
			return nil, err
		}
		n.arr = append(n.arr, v)
		r.ws()
		if r.pos >= len(r.data) {
			return nil, r.fail(r.pos, "unexpected end of input in array")
		}
		switch r.data[r.pos] {
		case ',':
			r.pos++
		case ']':
			r.pos++
			r.depth--
			return n, nil
		default:
			return nil, r.fail(r.pos, "expected ',' or ']' in array")
		}
	}
}

// number accepts the JSON number grammar and keeps the literal text.
// Whether a literal is an acceptable integer is decided by the decoder,
// which reports it with a field path.
func (r *reader) number() (*node, error) {
	start := r.pos
	d := r.data
	if d[r.pos] == '-' {
		r.pos++
	}
	switch {
	case r.pos < len(d) && d[r.pos] == '0':
		r.pos++
	case r.pos < len(d) && d[r.pos] >= '1' && d[r.pos] <= '9':
		for r.pos < len(d) && d[r.pos] >= '0' && d[r.pos] <= '9' {
			r.pos++
		}
	default:
		return nil, r.fail(start, "invalid number")
	}
	if r.pos < len(d) && d[r.pos] == '.' {
		r.pos++
		if r.pos >= len(d) || d[r.pos] < '0' || d[r.pos] > '9' {
			return nil, r.fail(start, "invalid number")
		}
		for r.pos < len(d) && d[r.pos] >= '0' && d[r.pos] <= '9' {
			r.pos++
		}
	}
	if r.pos < len(d) && (d[r.pos] == 'e' || d[r.pos] == 'E') {
		r.pos++
		if r.pos < len(d) && (d[r.pos] == '+' || d[r.pos] == '-') {
			r.pos++
		}
		if r.pos >= len(d) || d[r.pos] < '0' || d[r.pos] > '9' {
			return nil, r.fail(start, "invalid number")
		}
		for r.pos < len(d) && d[r.pos] >= '0' && d[r.pos] <= '9' {
			r.pos++
		}
	}
	return &node{kind: kNumber, off: start, str: string(d[start:r.pos])}, nil
}

// string reads a JSON string, rejecting control characters, invalid UTF-8,
// invalid escapes and unpaired surrogates.
func (r *reader) string() (string, error) {
	start := r.pos
	r.pos++ // opening quote
	var b strings.Builder
	for {
		if r.pos >= len(r.data) {
			return "", r.fail(start, "unterminated string")
		}
		c := r.data[r.pos]
		switch {
		case c == '"':
			r.pos++
			return b.String(), nil
		case c < 0x20:
			return "", r.fail(r.pos, "control character in string")
		case c == '\\':
			if err := r.escape(&b); err != nil {
				return "", err
			}
		case c < utf8.RuneSelf:
			b.WriteByte(c)
			r.pos++
		default:
			ru, size := utf8.DecodeRune(r.data[r.pos:])
			if ru == utf8.RuneError && size <= 1 {
				return "", r.fail(r.pos, "invalid UTF-8 in string")
			}
			b.Write(r.data[r.pos : r.pos+size])
			r.pos += size
		}
	}
}

func (r *reader) escape(b *strings.Builder) error {
	at := r.pos
	r.pos++ // backslash
	if r.pos >= len(r.data) {
		return r.fail(at, "unterminated escape")
	}
	c := r.data[r.pos]
	r.pos++
	switch c {
	case '"', '\\', '/':
		b.WriteByte(c)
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
		r1, err := r.hex4(at)
		if err != nil {
			return err
		}
		switch {
		case utf16.IsSurrogate(r1) && r1 < 0xDC00:
			if r.pos+1 >= len(r.data) || r.data[r.pos] != '\\' || r.data[r.pos+1] != 'u' {
				return r.fail(at, "unpaired surrogate in string")
			}
			r.pos += 2
			r2, err := r.hex4(at)
			if err != nil {
				return err
			}
			ru := utf16.DecodeRune(r1, r2)
			if ru == utf8.RuneError {
				return r.fail(at, "invalid surrogate pair in string")
			}
			b.WriteRune(ru)
		case utf16.IsSurrogate(r1):
			return r.fail(at, "unpaired surrogate in string")
		default:
			b.WriteRune(r1)
		}
	default:
		return r.fail(at, "invalid escape \\%c", c)
	}
	return nil
}

func (r *reader) hex4(at int) (rune, error) {
	if r.pos+4 > len(r.data) {
		return 0, r.fail(at, "invalid \\u escape")
	}
	var v rune
	for _, c := range r.data[r.pos : r.pos+4] {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= rune(c-'A') + 10
		default:
			return 0, r.fail(at, "invalid \\u escape")
		}
	}
	r.pos += 4
	return v, nil
}

package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strconv"
	"strings"
)

// MaxBody is the request body limit (docs/security.md §7).
const MaxBody = 256 << 10

const maxDepth = 32

// MaxDraftBody is the limit for draft documents: a rule set may be 1 MiB
// (docs/ALGORITHM.md §4) plus its JSON envelope.
const MaxDraftBody = 1<<20 + 4<<10

// readBody reads at most limit bytes; more is 413.
func readBody(r *http.Request, limit int) ([]byte, *APIError) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil {
		return nil, errInvalid("", "unreadable body")
	}
	if len(b) > limit {
		return nil, &APIError{Status: http.StatusRequestEntityTooLarge, Code: "payload_too_large", Message: "request body over " + strconv.Itoa(limit>>10) + " KiB"}
	}
	return b, nil
}

// priceKeys on a cart line are refused before any other check: clients send
// SKU and quantity only (docs/security.md §2).
var priceKeys = map[string]bool{"price": true, "unit_price": true, "amount": true}

// decodeStrict decodes body into v: JSON content type, no duplicate keys,
// no trailing data, depth ≤ 32, a price field on a cart line → 400
// price_not_accepted, then an unknown field → 400 invalid_request with its
// JSON path. linesPath names the cart lines array ("" when none).
func decodeStrict(r *http.Request, body []byte, v any, linesPath string) *APIError {
	if ct := r.Header.Get("Content-Type"); ct != "" || len(body) > 0 {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt != "application/json" {
			return errInvalid("", "Content-Type must be application/json")
		}
	}
	var doc any
	if e := walk(body, &doc); e != nil {
		return e
	}
	if linesPath != "" {
		if e := checkPrices(doc, linesPath); e != nil {
			return e
		}
	}
	if path := unknownPath(doc, reflect.TypeOf(v).Elem(), ""); path != "" {
		return errInvalid(path, "unknown field")
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			return errInvalid("/"+strings.ReplaceAll(te.Field, ".", "/"), "wrong type: want "+te.Type.String())
		}
		return errInvalid("", "malformed JSON")
	}
	return nil
}

// walk parses body into a generic tree, rejecting duplicate keys, excess
// depth, and trailing data.
func walk(body []byte, out *any) *APIError {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	v, err := walkValue(d, "", 0)
	if err != nil {
		return err
	}
	if _, e := d.Token(); e != io.EOF {
		return errInvalid("", "trailing data after the JSON value")
	}
	*out = v
	return nil
}

func walkValue(d *json.Decoder, path string, depth int) (any, *APIError) {
	if depth > maxDepth {
		return nil, errInvalid(path, "nested too deeply")
	}
	t, err := d.Token()
	if err != nil {
		return nil, errInvalid(path, "malformed JSON")
	}
	switch t := t.(type) {
	case json.Delim:
		switch t {
		case '{':
			m := map[string]any{}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, errInvalid(path, "malformed JSON")
				}
				k := kt.(string)
				p := path + "/" + escapePointer(k)
				if _, dup := m[k]; dup {
					return nil, errInvalid(p, "duplicate key")
				}
				v, e := walkValue(d, p, depth+1)
				if e != nil {
					return nil, e
				}
				m[k] = v
			}
			if _, err := d.Token(); err != nil {
				return nil, errInvalid(path, "malformed JSON")
			}
			return m, nil
		case '[':
			var a []any
			for i := 0; d.More(); i++ {
				v, e := walkValue(d, path+"/"+strconv.Itoa(i), depth+1)
				if e != nil {
					return nil, e
				}
				a = append(a, v)
			}
			if _, err := d.Token(); err != nil {
				return nil, errInvalid(path, "malformed JSON")
			}
			return a, nil
		}
		return nil, errInvalid(path, "malformed JSON")
	default:
		return t, nil
	}
}

func escapePointer(k string) string {
	return strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
}

func checkPrices(doc any, linesPath string) *APIError {
	m, ok := doc.(map[string]any)
	if !ok {
		return nil
	}
	lines, ok := m[strings.TrimPrefix(linesPath, "/")].([]any)
	if !ok {
		return nil
	}
	for i, l := range lines {
		lm, ok := l.(map[string]any)
		if !ok {
			continue
		}
		for k := range lm {
			if priceKeys[k] {
				return &APIError{Status: http.StatusBadRequest, Code: "price_not_accepted",
					Message: "clients send SKU and quantity only; prices come from the catalog",
					Details: map[string]string{"path": fmt.Sprintf("%s/%d/%s", linesPath, i, k)}}
			}
		}
	}
	return nil
}

// unknownPath returns the JSON path of the first key in doc (in sorted key
// order) that t has no field for; "" if none.
func unknownPath(doc any, t reflect.Type, path string) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := doc.(type) {
	case map[string]any:
		if t.Kind() == reflect.Map || t.Kind() == reflect.Interface {
			return ""
		}
		if t.Kind() != reflect.Struct {
			return ""
		}
		fields := map[string]reflect.Type{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" || !f.IsExported() {
				continue
			}
			if name == "" {
				name = f.Name
			}
			fields[name] = f.Type
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			ft, ok := fields[k]
			p := path + "/" + escapePointer(k)
			if !ok {
				return p
			}
			if q := unknownPath(v[k], ft, p); q != "" {
				return q
			}
		}
	case []any:
		if t.Kind() != reflect.Slice && t.Kind() != reflect.Array {
			return ""
		}
		for i, e := range v {
			if q := unknownPath(e, t.Elem(), path+"/"+strconv.Itoa(i)); q != "" {
				return q
			}
		}
	}
	return ""
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// DecodeExample decodes body into the request type of route ("POST
// /quotes", …) with the strict decoder (the OpenAPI test decodes every
// documented example). It reports false for a route without a body type.
func DecodeExample(route string, body []byte) (bool, error) {
	types := map[string]func() (any, string){
		"POST /quotes":                           func() (any, string) { return &QuoteBody{}, "/lines" },
		"POST /quotes/{id}/redeem":               func() (any, string) { return &emptyBody{}, "" },
		"POST /orders/{id}/refunds":              func() (any, string) { return &RefundBody{}, "" },
		"POST /control/drafts":                   func() (any, string) { return &DraftBody{}, "" },
		"PUT /control/drafts/{id}":               func() (any, string) { return &DraftBody{}, "" },
		"POST /control/drafts/{id}/simulate":     func() (any, string) { return &SimulateBody{}, "" },
		"POST /control/revocations/{rule_id}":    func() (any, string) { return &RevokeBody{}, "" },
		"POST /control/credentials":              func() (any, string) { return &CredentialBody{}, "" },
		"POST /control/credentials/{kid}/rotate": func() (any, string) { return &RotateBody{}, "" },
		"POST /internal/prepare":                 func() (any, string) { return &PrepareBody{}, "" },
	}
	mk, ok := types[route]
	if !ok {
		return false, nil
	}
	v, lines := mk()
	r, _ := http.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("Content-Type", "application/json")
	if e := decodeStrict(r, body, v, lines); e != nil {
		return true, e
	}
	if q, ok := v.(*QuoteBody); ok {
		if e := ValidateCart(q); e != nil {
			return true, e
		}
	}
	return true, nil
}

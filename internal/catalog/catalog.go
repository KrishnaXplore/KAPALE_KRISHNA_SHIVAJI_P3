// Package catalog decodes, validates and canonicalises catalog.v1
// documents (docs/schema/catalog.v1.schema.json): the business timezone and,
// per SKU, the item attributes rules match on and the unit price per branch
// (ADR 0006: clients send SKU and quantity only). It builds priced cart lines
// from a pinned catalog version. Pure: no I/O, no clock.
package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"p3/internal/rules"
)

// SchemaVersion is the catalog document schema this package decodes.
const SchemaVersion = 1

// Limits of one catalog document.
const (
	MaxPayloadBytes = 8 << 20
	MaxItems        = 20_000
	MaxBranches     = 500 // prices per SKU
	MaxTags         = 32
	MaxAttrs        = 32
	MaxValueBytes   = 128 // category, brand, tag, attribute name and value
	MaxErrors       = 100
)

// idPattern is the identifier format of ALGORITHM §1, used for SKUs and
// branch IDs.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// FieldError is one validation problem at a JSON path.
type FieldError struct{ Path, Reason string }

// ValidationError lists every problem found (up to MaxErrors).
type ValidationError struct{ Errors []FieldError }

func (e *ValidationError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "catalog invalid: %d error(s)", len(e.Errors))
	for _, f := range e.Errors {
		fmt.Fprintf(&b, "; %s: %s", f.Path, f.Reason)
	}
	return b.String()
}

// Errors of PricedLines.
var (
	ErrUnknownSKU   = errors.New("catalog: unknown SKU")
	ErrNoPrice      = errors.New("catalog: SKU has no price at the branch")
	ErrInvalidLines = errors.New("catalog: invalid cart lines")
)

type item struct {
	rules.Item // UnitPrice unset; prices are per branch
	prices     map[string]int64
}

// Catalog is one immutable, validated catalog version.
type Catalog struct {
	timezone  string
	loc       *time.Location
	items     map[string]*item
	skus      []string // sorted
	canonical []byte
	checksum  string
}

// Timezone is the IANA name of the business timezone.
func (c *Catalog) Timezone() string { return c.timezone }

// Location is the business timezone.
func (c *Catalog) Location() *time.Location { return c.loc }

// Checksum is "sha256:<hex>" of the canonical bytes.
func (c *Catalog) Checksum() string { return c.checksum }

// Canonical is the canonical document (sorted items, tags, attributes and
// prices; no whitespace).
func (c *Catalog) Canonical() []byte { return slices.Clone(c.canonical) }

// Len is the number of SKUs.
func (c *Catalog) Len() int { return len(c.skus) }

// Entry is one SKU as stored: attributes and branch prices.
type Entry struct {
	Item   rules.Item // UnitPrice is 0
	Prices []Price    // by branch, ascending
}

// Price is one branch's unit price.
type Price struct {
	Branch string
	Amount int64
}

// Entries lists every SKU in ascending SKU order (for storage).
func (c *Catalog) Entries() []Entry {
	out := make([]Entry, 0, len(c.skus))
	for _, sku := range c.skus {
		it := c.items[sku]
		e := Entry{Item: it.Item}
		for b, p := range it.prices {
			e.Prices = append(e.Prices, Price{b, p})
		}
		slices.SortFunc(e.Prices, func(a, b Price) int { return strings.Compare(a.Branch, b.Branch) })
		out = append(out, e)
	}
	return out
}

// SKULine is one requested cart line.
type SKULine struct {
	SKU string
	Qty int
}

// PricedLines builds the cart in request order: each SKU's catalog item
// with its unit price at branch. An unknown SKU, a SKU without a price at
// the branch, or a quantity below 1 is an error naming the line.
func (c *Catalog) PricedLines(branch string, lines []SKULine) ([]rules.Line, error) {
	out := make([]rules.Line, len(lines))
	for i, l := range lines {
		if l.Qty < 1 {
			return nil, fmt.Errorf("%w: lines[%d]: qty must be at least 1", ErrInvalidLines, i)
		}
		it, ok := c.items[l.SKU]
		if !ok {
			return nil, fmt.Errorf("%w: lines[%d]: %q", ErrUnknownSKU, i, l.SKU)
		}
		p, ok := it.prices[branch]
		if !ok {
			return nil, fmt.Errorf("%w: lines[%d]: %q at %q", ErrNoPrice, i, l.SKU, branch)
		}
		out[i] = rules.Line{Item: it.Item, Qty: l.Qty}
		out[i].Item.UnitPrice = p
	}
	return out, nil
}

// document is the wire form (docs/schema/catalog.v1.schema.json).
type document struct {
	SchemaVersion json.Number `json:"schema_version"`
	Timezone      string      `json:"timezone"`
	Items         []docItem   `json:"items"`
}

type docItem struct {
	SKU      string     `json:"sku"`
	Category string     `json:"category"`
	Brand    string     `json:"brand"`
	Tags     []string   `json:"tags"`
	Attrs    []docAttr  `json:"attributes"`
	Prices   []docPrice `json:"prices"`
}

type docAttr struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type docPrice struct {
	Branch    string      `json:"branch"`
	UnitPrice json.Number `json:"unit_price"`
}

type checker struct{ errs []FieldError }

func (c *checker) add(path, f string, a ...any) {
	if len(c.errs) < MaxErrors {
		c.errs = append(c.errs, FieldError{path, fmt.Sprintf(f, a...)})
	}
}

// value checks a matched string: non-empty unless allowEmpty, valid UTF-8,
// no control characters, at most MaxValueBytes.
func (c *checker) value(path, v string, allowEmpty bool) {
	switch {
	case v == "" && !allowEmpty:
		c.add(path, "must not be empty")
	case !utf8.ValidString(v):
		c.add(path, "invalid UTF-8")
	case len(v) > MaxValueBytes:
		c.add(path, "%d bytes; limit %d", len(v), MaxValueBytes)
	case strings.IndexFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0:
		c.add(path, "control character")
	}
}

// integer parses a JSON integer literal (no fraction or exponent).
func integer(n json.Number) (int64, bool) {
	s := string(n)
	if s == "" || strings.ContainsAny(s, ".eE+") {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	return v, err == nil
}

// Decode validates a catalog.v1 document and returns the catalog, or a
// *ValidationError listing every problem. Unknown fields, duplicate SKUs,
// tags, attribute names and branches, non-integer numbers, prices outside
// 0..rules.MaxMoney, unknown timezones and trailing data are rejected.
func Decode(data []byte) (*Catalog, error) {
	if len(data) > MaxPayloadBytes {
		return nil, &ValidationError{[]FieldError{{"", fmt.Sprintf("payload is %d bytes; limit %d", len(data), MaxPayloadBytes)}}}
	}
	if !utf8.Valid(data) {
		return nil, &ValidationError{[]FieldError{{"", "invalid UTF-8"}}}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	var doc document
	if err := dec.Decode(&doc); err != nil {
		return nil, &ValidationError{[]FieldError{{"", "malformed: " + err.Error()}}}
	}
	if dec.More() {
		return nil, &ValidationError{[]FieldError{{"", "trailing data after the document"}}}
	}
	var ck checker
	if v, ok := integer(doc.SchemaVersion); !ok || v != SchemaVersion {
		ck.add("/schema_version", "must be %d", SchemaVersion)
	}
	cat := &Catalog{timezone: doc.Timezone, items: map[string]*item{}}
	switch loc, err := time.LoadLocation(doc.Timezone); {
	case doc.Timezone == "" || doc.Timezone == "Local" || err != nil:
		ck.add("/timezone", "must be an IANA timezone name (e.g. Europe/London)")
	default:
		cat.loc = loc
	}
	switch {
	case len(doc.Items) == 0:
		ck.add("/items", "at least one item")
	case len(doc.Items) > MaxItems:
		ck.add("/items", "%d items; limit %d", len(doc.Items), MaxItems)
	}
	for i, d := range doc.Items {
		p := fmt.Sprintf("/items/%d", i)
		if !idPattern.MatchString(d.SKU) {
			ck.add(p+"/sku", "must match %s", idPattern)
		} else if _, dup := cat.items[d.SKU]; dup {
			ck.add(p+"/sku", "duplicate SKU %q", d.SKU)
		}
		ck.value(p+"/category", d.Category, false)
		ck.value(p+"/brand", d.Brand, true)
		it := &item{Item: rules.Item{SKU: d.SKU, Category: d.Category, Brand: d.Brand}, prices: map[string]int64{}}
		if len(d.Tags) > MaxTags {
			ck.add(p+"/tags", "%d tags; limit %d", len(d.Tags), MaxTags)
		}
		for j, tag := range d.Tags {
			ck.value(fmt.Sprintf("%s/tags/%d", p, j), tag, false)
			if slices.Contains(it.Tags, tag) {
				ck.add(fmt.Sprintf("%s/tags/%d", p, j), "duplicate tag %q", tag)
			}
			it.Tags = append(it.Tags, tag)
		}
		if len(d.Attrs) > MaxAttrs {
			ck.add(p+"/attributes", "%d attributes; limit %d", len(d.Attrs), MaxAttrs)
		}
		for j, a := range d.Attrs {
			ap := fmt.Sprintf("%s/attributes/%d", p, j)
			ck.value(ap+"/name", a.Name, false)
			ck.value(ap+"/value", a.Value, false)
			if slices.ContainsFunc(it.Attrs, func(x rules.Attr) bool { return x.Name == a.Name }) {
				ck.add(ap+"/name", "duplicate attribute %q", a.Name)
			}
			it.Attrs = append(it.Attrs, rules.Attr{Name: a.Name, Value: a.Value})
		}
		switch {
		case len(d.Prices) == 0:
			ck.add(p+"/prices", "at least one branch price")
		case len(d.Prices) > MaxBranches:
			ck.add(p+"/prices", "%d prices; limit %d", len(d.Prices), MaxBranches)
		}
		for j, pr := range d.Prices {
			pp := fmt.Sprintf("%s/prices/%d", p, j)
			if !idPattern.MatchString(pr.Branch) {
				ck.add(pp+"/branch", "must match %s", idPattern)
			} else if _, dup := it.prices[pr.Branch]; dup {
				ck.add(pp+"/branch", "duplicate branch %q", pr.Branch)
			}
			v, ok := integer(pr.UnitPrice)
			if !ok || v < 0 || v > rules.MaxMoney {
				ck.add(pp+"/unit_price", "must be an integer 0..%d (minor units)", rules.MaxMoney)
			}
			it.prices[pr.Branch] = v
		}
		slices.Sort(it.Tags)
		slices.SortFunc(it.Attrs, func(a, b rules.Attr) int { return strings.Compare(a.Name, b.Name) })
		if _, dup := cat.items[d.SKU]; !dup {
			cat.items[d.SKU] = it
			cat.skus = append(cat.skus, d.SKU)
		}
	}
	if len(ck.errs) > 0 {
		return nil, &ValidationError{ck.errs}
	}
	slices.Sort(cat.skus)
	cat.canonical = cat.encode()
	sum := sha256.Sum256(cat.canonical)
	cat.checksum = "sha256:" + hex.EncodeToString(sum[:])
	return cat, nil
}

// encode writes the canonical document: fixed key order, items by SKU,
// tags and attributes and prices sorted, no whitespace.
func (c *Catalog) encode() []byte {
	str := func(b []byte, s string) []byte {
		q, _ := json.Marshal(s) // valid UTF-8 checked; deterministic escaping
		return append(b, q...)
	}
	b := []byte(`{"schema_version":1,"timezone":`)
	b = str(b, c.timezone)
	b = append(b, `,"items":[`...)
	for i, e := range c.Entries() {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"sku":`...)
		b = str(b, e.Item.SKU)
		b = append(b, `,"category":`...)
		b = str(b, e.Item.Category)
		b = append(b, `,"brand":`...)
		b = str(b, e.Item.Brand)
		b = append(b, `,"tags":[`...)
		for j, t := range e.Item.Tags {
			if j > 0 {
				b = append(b, ',')
			}
			b = str(b, t)
		}
		b = append(b, `],"attributes":[`...)
		for j, a := range e.Item.Attrs {
			if j > 0 {
				b = append(b, ',')
			}
			b = append(b, `{"name":`...)
			b = str(b, a.Name)
			b = append(b, `,"value":`...)
			b = str(b, a.Value)
			b = append(b, '}')
		}
		b = append(b, `],"prices":[`...)
		for j, p := range e.Prices {
			if j > 0 {
				b = append(b, ',')
			}
			b = append(b, `{"branch":`...)
			b = str(b, p.Branch)
			b = append(b, `,"unit_price":`...)
			b = strconv.AppendInt(b, p.Amount, 10)
			b = append(b, '}')
		}
		b = append(b, "]}"...)
	}
	return append(b, "]}"...)
}

package rules6

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FieldError is one validation problem in a published rule set.
type FieldError struct {
	Index  int    // position in the "rules" array; -1 for the whole document
	RuleID string // empty if the rule has no usable id
	Field  string
	Msg    string
}

func (e FieldError) String() string {
	where := "document"
	if e.Index >= 0 {
		where = fmt.Sprintf("rules[%d]", e.Index)
		if e.RuleID != "" {
			where += fmt.Sprintf(" (id=%q)", e.RuleID)
		}
	}
	if e.Field == "" {
		return where + ": " + e.Msg
	}
	return where + ": " + e.Field + ": " + e.Msg
}

// ValidationError lists every problem found; the whole version is rejected.
type ValidationError struct {
	Errors []FieldError
}

func (e *ValidationError) Error() string {
	lines := make([]string, len(e.Errors))
	for i, fe := range e.Errors {
		lines[i] = fe.String()
	}
	return fmt.Sprintf("%d rule error(s):\n  %s", len(e.Errors), strings.Join(lines, "\n  "))
}

// Wire format. Pointers distinguish "absent" from zero so type-specific
// fields can be rejected when they don't belong to the rule's type.
type wireSet struct {
	Rules []json.RawMessage `json:"rules"`
}

type wireSelector struct {
	SKU      *string `json:"sku"`
	Category *string `json:"category"`
	Qty      *int    `json:"qty"`
}

type wireWindow struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type wireLimit struct {
	PerCustomerDays int `json:"per_customer_days"`
}

type wireRule struct {
	ID               string         `json:"id"`
	Type             string         `json:"type"`
	Priority         int            `json:"priority"`
	ExclusivityGroup string         `json:"exclusivity_group"`
	Stackable        bool           `json:"stackable"`
	Window           *wireWindow    `json:"window"`
	Branches         []string       `json:"branches"`
	Channels         []string       `json:"channels"`
	Limit            *wireLimit     `json:"limit"`
	Target           *wireSelector  `json:"target"`
	Percent          *json.Number   `json:"percent"`
	Amount           *int64         `json:"amount"`
	MinQty           *int           `json:"min_qty"`
	Buy              *wireSelector  `json:"buy"`
	Get              *wireSelector  `json:"get"`
	Components       []wireSelector `json:"components"`
	Price            *int64         `json:"price"`
	MinSubtotal      *int64         `json:"min_subtotal"`
	N                *int           `json:"n"`
}

const maxLimitDays = 365

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// percentPattern accepts 0-3 integer digits and up to 2 decimals: "40", "12.5", "12.55".
// Exponents and more precision are rejected so the value maps exactly to basis points.
var percentPattern = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,2})?$`)

// typeFields lists the type-specific fields each type accepts.
var typeFields = map[Type][]string{
	PercentOff:     {"target", "percent", "min_qty"},
	AmountOff:      {"target", "amount", "min_qty"},
	BuyXGetY:       {"buy", "get"},
	Bundle:         {"components", "price"},
	OrderThreshold: {"min_subtotal", "percent", "amount"},
	NthVisit:       {"n", "percent", "amount"},
}

// Parse decodes and validates a published rule set: {"rules": [ ... ]}.
// It returns every problem at once as a *ValidationError.
func Parse(data []byte) ([]Rule, error) {
	var set wireSet
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&set); err != nil {
		return nil, &ValidationError{Errors: []FieldError{{Index: -1, Msg: "invalid JSON: " + err.Error()}}}
	}
	if dec.More() {
		return nil, &ValidationError{Errors: []FieldError{{Index: -1, Msg: "trailing data after rule set"}}}
	}
	if len(set.Rules) == 0 {
		return nil, &ValidationError{Errors: []FieldError{{Index: -1, Field: "rules", Msg: "must contain at least one rule"}}}
	}

	v := &validator{}
	out := make([]Rule, 0, len(set.Rules))
	seen := map[string]int{}
	for i, raw := range set.Rules {
		var w wireRule
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		d.UseNumber()
		if err := d.Decode(&w); err != nil {
			v.add(i, "", "", "invalid rule: "+err.Error())
			continue
		}
		r, ok := v.rule(i, &w)
		if r.ID != "" {
			if first, dup := seen[r.ID]; dup {
				v.add(i, r.ID, "id", fmt.Sprintf("duplicate of rules[%d]", first))
				ok = false
			} else {
				seen[r.ID] = i
			}
		}
		if ok {
			out = append(out, r)
		}
	}
	if len(v.errs) > 0 {
		return nil, &ValidationError{Errors: v.errs}
	}
	return out, nil
}

type validator struct {
	errs []FieldError
}

func (v *validator) add(i int, id, field, msg string) {
	v.errs = append(v.errs, FieldError{Index: i, RuleID: id, Field: field, Msg: msg})
}

// rule validates one decoded rule and converts it. ok is false if any error was added.
func (v *validator) rule(i int, w *wireRule) (r Rule, ok bool) {
	before := len(v.errs)
	id := w.ID
	if !idPattern.MatchString(id) {
		v.add(i, "", "id", "must match "+idPattern.String())
		id = ""
	}
	fail := func(field, msg string) { v.add(i, id, field, msg) }

	r = Rule{
		ID:               id,
		Type:             Type(w.Type),
		Priority:         w.Priority,
		ExclusivityGroup: w.ExclusivityGroup,
		Stackable:        w.Stackable,
	}

	allowed, known := typeFields[r.Type]
	if !known {
		fail("type", fmt.Sprintf("unsupported type %q", w.Type))
	} else {
		for _, f := range presentTypeFields(w) {
			if !containsStr(allowed, f) {
				fail(f, fmt.Sprintf("not allowed for type %q", r.Type))
			}
		}
	}

	r.Branches = v.list(i, id, "branches", w.Branches)
	r.Channels = v.list(i, id, "channels", w.Channels)

	if w.Window != nil {
		r.Window = v.window(i, id, w.Window)
	}
	if w.Limit != nil {
		if w.Limit.PerCustomerDays < 1 || w.Limit.PerCustomerDays > maxLimitDays {
			fail("limit.per_customer_days", fmt.Sprintf("must be 1..%d", maxLimitDays))
		}
		r.LimitDays = w.Limit.PerCustomerDays
	}

	switch r.Type {
	case PercentOff, AmountOff:
		r.Target = v.selector(i, id, "target", w.Target, false)
		if r.Type == PercentOff {
			r.PercentBP = v.percent(i, id, "percent", w.Percent, true)
		} else {
			r.Amount = v.amount(i, id, "amount", w.Amount)
		}
		r.MinQty = 1
		if w.MinQty != nil {
			if *w.MinQty < 1 {
				fail("min_qty", "must be >= 1")
			}
			r.MinQty = *w.MinQty
		}
	case BuyXGetY:
		r.Buy = v.requirement(i, id, "buy", w.Buy)
		r.Get = v.requirement(i, id, "get", w.Get)
	case Bundle:
		if len(w.Components) == 0 {
			fail("components", "must list at least one component")
		}
		for j := range w.Components {
			r.Components = append(r.Components, v.requirement(i, id, fmt.Sprintf("components[%d]", j), &w.Components[j]))
		}
		switch {
		case w.Price == nil:
			fail("price", "required")
		case *w.Price < 0:
			fail("price", "must be >= 0")
		default:
			r.BundlePrice = *w.Price
		}
	case OrderThreshold:
		switch {
		case w.MinSubtotal == nil:
			fail("min_subtotal", "required")
		case *w.MinSubtotal < 0:
			fail("min_subtotal", "must be >= 0")
		default:
			r.MinSubtotal = *w.MinSubtotal
		}
		r.Benefit = v.benefit(i, id, w)
	case NthVisit:
		switch {
		case w.N == nil:
			fail("n", "required")
		case *w.N < 1:
			fail("n", "must be >= 1")
		default:
			r.N = *w.N
		}
		r.Benefit = v.benefit(i, id, w)
	}
	return r, len(v.errs) == before
}

// presentTypeFields names the type-specific fields that appear in the rule.
func presentTypeFields(w *wireRule) []string {
	var f []string
	add := func(present bool, name string) {
		if present {
			f = append(f, name)
		}
	}
	add(w.Target != nil, "target")
	add(w.Percent != nil, "percent")
	add(w.Amount != nil, "amount")
	add(w.MinQty != nil, "min_qty")
	add(w.Buy != nil, "buy")
	add(w.Get != nil, "get")
	add(w.Components != nil, "components")
	add(w.Price != nil, "price")
	add(w.MinSubtotal != nil, "min_subtotal")
	add(w.N != nil, "n")
	return f
}

func (v *validator) selector(i int, id, field string, s *wireSelector, wantQty bool) Selector {
	if s == nil {
		v.add(i, id, field, "required")
		return Selector{}
	}
	sku, cat := deref(s.SKU), deref(s.Category)
	switch {
	case (sku == "") == (cat == ""):
		v.add(i, id, field, `exactly one of "sku" or "category" must be set and non-empty`)
	case s.SKU != nil && s.Category != nil:
		v.add(i, id, field, `set only one of "sku" or "category"`)
	}
	if !wantQty && s.Qty != nil {
		v.add(i, id, field+".qty", "not allowed here")
	}
	return Selector{SKU: sku, Category: cat}
}

func (v *validator) requirement(i int, id, field string, s *wireSelector) Requirement {
	sel := v.selector(i, id, field, s, true)
	if s == nil {
		return Requirement{Selector: sel}
	}
	if s.Qty == nil {
		v.add(i, id, field+".qty", "required")
		return Requirement{Selector: sel}
	}
	if *s.Qty < 1 {
		v.add(i, id, field+".qty", "must be >= 1")
	}
	return Requirement{Selector: sel, Qty: *s.Qty}
}

func (v *validator) amount(i int, id, field string, a *int64) int64 {
	if a == nil {
		v.add(i, id, field, "required")
		return 0
	}
	if *a <= 0 {
		v.add(i, id, field, "must be > 0 (minor units)")
	}
	return *a
}

// percent converts a JSON number to basis points exactly, without floats.
func (v *validator) percent(i int, id, field string, n *json.Number, required bool) int64 {
	if n == nil {
		if required {
			v.add(i, id, field, "required")
		}
		return 0
	}
	bp, err := percentToBP(string(*n))
	if err != nil {
		v.add(i, id, field, err.Error())
		return 0
	}
	return bp
}

func percentToBP(s string) (int64, error) {
	if !percentPattern.MatchString(s) {
		return 0, fmt.Errorf("must be a number in (0, 100] with at most 2 decimals, got %s", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	for len(frac) < 2 {
		frac += "0"
	}
	w, _ := strconv.ParseInt(whole, 10, 64)
	f, _ := strconv.ParseInt(frac, 10, 64)
	bp := w*100 + f
	if bp <= 0 || bp > 10000 {
		return 0, fmt.Errorf("must be in (0, 100], got %s", s)
	}
	return bp, nil
}

func (v *validator) benefit(i int, id string, w *wireRule) Benefit {
	switch {
	case w.Percent != nil && w.Amount != nil:
		v.add(i, id, "percent", `set only one of "percent" or "amount"`)
		return Benefit{}
	case w.Percent != nil:
		return Benefit{PercentBP: v.percent(i, id, "percent", w.Percent, true)}
	case w.Amount != nil:
		return Benefit{Amount: v.amount(i, id, "amount", w.Amount)}
	}
	v.add(i, id, "percent", `one of "percent" or "amount" is required`)
	return Benefit{}
}

func (v *validator) window(i int, id string, w *wireWindow) Window {
	var out Window
	parse := func(field, s string) time.Time {
		if s == "" {
			return time.Time{}
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			v.add(i, id, field, "must be RFC 3339, e.g. 2026-08-01T00:00:00Z")
			return time.Time{}
		}
		return t
	}
	out.From = parse("window.from", w.From)
	out.To = parse("window.to", w.To)
	if !out.From.IsZero() && !out.To.IsZero() && !out.From.Before(out.To) {
		v.add(i, id, "window", "from must be before to (half-open [from, to))")
	}
	return out
}

// list validates branches/channels: absent means all; present must be non-empty.
func (v *validator) list(i int, id, field string, in []string) []string {
	if in == nil {
		return []string{Wildcard}
	}
	if len(in) == 0 {
		v.add(i, id, field, `must not be empty (omit it, or use ["*"] for all)`)
		return nil
	}
	set := map[string]bool{}
	for j, s := range in {
		if strings.TrimSpace(s) == "" {
			v.add(i, id, fmt.Sprintf("%s[%d]", field, j), "must not be blank")
			continue
		}
		set[s] = true
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

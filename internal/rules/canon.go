package rules

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"unicode/utf8"
)

// Canonical form (docs/ALGORITHM.md §1): the typed, defaulted model is
// serialised with RFC 8785 (JSON Canonicalization Scheme). Serialising from
// the typed model, not the submitted bytes, is what applies the defaults and
// makes equivalent spellings ({"eq": 2} and {"gte": 2, "lte": 2}) identical.
//
//   - Object keys are written in sorted order. Every key is a fixed ASCII
//     schema key, so byte order equals RFC 8785's UTF-16 code-unit order; the
//     tests re-parse the output and check this.
//   - Numbers are integers within ±(2^53-1) (enforced by the decoder), so
//     their RFC 8785 form is plain decimal.
//   - Strings use the RFC 8785 escapes; all other characters are written as
//     UTF-8.
//   - Order-independent collections are sorted: rules by id, every `in` list
//     and tag list (already sorted and de-duplicated by the decoder), and
//     all/any children by their canonical bytes. Pattern slots keep their
//     authored order: slot order names and orders slots in the trace.

// normalizeRule sorts all/any children in place, recursively, so the
// compiled plans evaluate them in canonical order.
func normalizeRule(r *Rule) {
	if r.Eligibility != nil {
		normCond(r.Eligibility)
	}
	for i := range r.Pattern {
		normSel(r.Pattern[i].Selector)
	}
}

func normSel(s *Selector) {
	for _, k := range s.Kids {
		normSel(k)
	}
	if s.Op == SelAll || s.Op == SelAny {
		sortByCanon(len(s.Kids), func(i int) []byte { var w cw; w.sel(s.Kids[i]); return w.b },
			func(i, j int) { s.Kids[i], s.Kids[j] = s.Kids[j], s.Kids[i] })
	}
}

func normCond(c *Cond) {
	for _, k := range c.Kids {
		normCond(k)
	}
	if c.Selector != nil {
		normSel(c.Selector)
	}
	if c.Op == CondAll || c.Op == CondAny {
		sortByCanon(len(c.Kids), func(i int) []byte { var w cw; w.cond(c.Kids[i]); return w.b },
			func(i, j int) { c.Kids[i], c.Kids[j] = c.Kids[j], c.Kids[i] })
	}
}

// sortByCanon sorts n elements by their canonical bytes, stably.
func sortByCanon(n int, enc func(int) []byte, swap func(i, j int)) {
	keys := make([][]byte, n)
	for i := range keys {
		keys[i] = enc(i)
	}
	sort.Stable(canonSorter{keys, swap})
}

type canonSorter struct {
	keys [][]byte
	swap func(i, j int)
}

func (s canonSorter) Len() int           { return len(s.keys) }
func (s canonSorter) Less(i, j int) bool { return bytes.Compare(s.keys[i], s.keys[j]) < 0 }
func (s canonSorter) Swap(i, j int) {
	s.keys[i], s.keys[j] = s.keys[j], s.keys[i]
	s.swap(i, j)
}

// canonicalRuleSet serialises normalised rules (any order) and returns the
// bytes and "sha256:<hex>" checksum.
func canonicalRuleSet(rules []Rule) ([]byte, string) {
	idx := make([]int, len(rules))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return rules[idx[a]].ID < rules[idx[b]].ID })
	var w cw
	o := w.open()
	o.key("rules")
	w.b = append(w.b, '[')
	for n, i := range idx {
		if n > 0 {
			w.b = append(w.b, ',')
		}
		w.rule(&rules[i])
	}
	w.b = append(w.b, ']')
	o.key("schema_version")
	w.int(SchemaVersion)
	o.close()
	sum := sha256.Sum256(w.b)
	return w.b, "sha256:" + hex.EncodeToString(sum[:])
}

// cw is a canonical JSON writer.
type cw struct{ b []byte }

type objw struct {
	w *cw
	n int
}

func (w *cw) open() objw { w.b = append(w.b, '{'); return objw{w: w} }

func (o *objw) key(k string) {
	if o.n > 0 {
		o.w.b = append(o.w.b, ',')
	}
	o.n++
	o.w.str(k)
	o.w.b = append(o.w.b, ':')
}

func (o *objw) close() { o.w.b = append(o.w.b, '}') }

func (w *cw) int(v int64) { w.b = strconv.AppendInt(w.b, v, 10) }

func (w *cw) bool(v bool) { w.b = strconv.AppendBool(w.b, v) }

// str writes s with RFC 8785 escaping (ECMAScript JSON.stringify).
func (w *cw) str(s string) {
	const hexd = "0123456789abcdef"
	w.b = append(w.b, '"')
	for i := 0; i < len(s); {
		c := s[i]
		if c >= utf8.RuneSelf {
			_, size := utf8.DecodeRuneInString(s[i:])
			w.b = append(w.b, s[i:i+size]...)
			i += size
			continue
		}
		switch c {
		case '"':
			w.b = append(w.b, '\\', '"')
		case '\\':
			w.b = append(w.b, '\\', '\\')
		case '\b':
			w.b = append(w.b, '\\', 'b')
		case '\f':
			w.b = append(w.b, '\\', 'f')
		case '\n':
			w.b = append(w.b, '\\', 'n')
		case '\r':
			w.b = append(w.b, '\\', 'r')
		case '\t':
			w.b = append(w.b, '\\', 't')
		default:
			if c < 0x20 {
				w.b = append(w.b, '\\', 'u', '0', '0', hexd[c>>4], hexd[c&0xf])
			} else {
				w.b = append(w.b, c)
			}
		}
		i++
	}
	w.b = append(w.b, '"')
}

func (w *cw) strs(l []string) {
	w.b = append(w.b, '[')
	for i, s := range l {
		if i > 0 {
			w.b = append(w.b, ',')
		}
		w.str(s)
	}
	w.b = append(w.b, ']')
}

// inSet writes {"in": [...]}.
func (w *cw) inSet(l []string) {
	o := w.open()
	o.key("in")
	w.strs(l)
	o.close()
}

// rng writes a range as {"gte": lo[, "lte": hi]}: gte always (so the object
// is never empty), lte only when it narrows the field's domain.
func (w *cw) rng(r Range, domHi int64) {
	o := w.open()
	o.key("gte")
	w.int(r.Lo)
	if r.Hi < domHi {
		o.key("lte")
		w.int(r.Hi)
	}
	o.close()
}

func (w *cw) rule(r *Rule) {
	o := w.open()
	o.key("availability")
	w.avail(&r.Availability)
	o.key("benefit")
	w.benefit(&r.Benefit)
	if r.Eligibility != nil {
		o.key("eligibility")
		w.cond(r.Eligibility)
	}
	o.key("enabled")
	w.bool(r.Enabled)
	o.key("id")
	w.str(r.ID)
	o.key("limit_key")
	w.str(r.LimitKey)
	o.key("name")
	w.str(r.Name)
	o.key("pattern")
	w.b = append(w.b, '[')
	for i := range r.Pattern {
		if i > 0 {
			w.b = append(w.b, ',')
		}
		w.slot(&r.Pattern[i])
	}
	w.b = append(w.b, ']')
	o.key("policy")
	w.policy(&r.Policy)
	if r.Requires != nil {
		o.key("requires")
		ro := w.open()
		ro.key("items_subtotal")
		w.rng(*r.Requires, MaxSafeInteger)
		ro.close()
	}
	if r.Template != "" {
		o.key("template")
		w.str(r.Template)
	}
	o.close()
}

func (w *cw) avail(a *Availability) {
	o := w.open()
	o.key("branches")
	w.strs(a.Branches)
	o.key("channels")
	w.strs(a.Channels)
	if !a.From.IsZero() {
		o.key("from")
		w.str(a.From.Format("2006-01-02T15:04:05Z"))
	}
	if !a.To.IsZero() {
		o.key("to")
		w.str(a.To.Format("2006-01-02T15:04:05Z"))
	}
	o.close()
}

func (w *cw) benefit(b *Benefit) {
	o := w.open()
	switch b.Type {
	case AmountOff, UnitPrice, BundlePrice, OrderAmountOff:
		o.key("amount")
		w.int(b.Amount)
	case PercentOff, OrderPercentOff:
		o.key("basis_points")
		w.int(b.BasisPoint)
	}
	switch b.Type {
	case PercentOff, AmountOff, UnitPrice:
		o.key("slot")
		w.str(b.Slot)
	}
	o.key("type")
	w.str(b.Type.String())
	o.close()
}

func (w *cw) slot(s *Slot) {
	o := w.open()
	o.key("pick")
	w.str(s.Pick.String())
	o.key("qty")
	w.int(int64(s.Qty))
	o.key("role")
	w.str(s.Role.String())
	o.key("select")
	w.sel(s.Selector)
	o.key("slot")
	w.str(s.Name)
	o.close()
}

func (w *cw) policy(p *Policy) {
	o := w.open()
	if p.Limit != nil {
		o.key("customer_limit")
		lo := w.open()
		lo.key("count")
		w.int(int64(p.Limit.Count))
		lo.key("window_hours")
		w.int(int64(p.Limit.WindowHours))
		lo.close()
	}
	if p.ExclusivityGroup != "" {
		o.key("exclusivity_group")
		w.str(p.ExclusivityGroup)
	}
	o.key("priority")
	w.int(int64(p.Priority))
	if p.RepeatMax > 0 {
		o.key("repeat")
		ro := w.open()
		ro.key("max")
		w.int(int64(p.RepeatMax))
		ro.close()
	}
	o.key("stackable")
	w.bool(p.Stackable)
	o.key("standalone")
	w.bool(p.Standalone)
	o.close()
}

var selKeyName = map[SelOp]string{
	SelAll: "all", SelAny: "any", SelNot: "not", SelSKU: "sku", SelCategory: "category",
	SelBrand: "brand", SelTagsAny: "tags", SelTagsAll: "tags", SelUnitPrice: "unit_price", SelAttribute: "attribute",
}

func (w *cw) sel(s *Selector) {
	o := w.open()
	o.key(selKeyName[s.Op])
	switch s.Op {
	case SelAll, SelAny:
		w.b = append(w.b, '[')
		for i, k := range s.Kids {
			if i > 0 {
				w.b = append(w.b, ',')
			}
			w.sel(k)
		}
		w.b = append(w.b, ']')
	case SelNot:
		w.sel(s.Kids[0])
	case SelSKU, SelCategory, SelBrand:
		w.inSet(s.Strs)
	case SelTagsAny, SelTagsAll:
		to := w.open()
		if s.Op == SelTagsAny {
			to.key("any")
		} else {
			to.key("all")
		}
		w.strs(s.Strs)
		to.close()
	case SelUnitPrice:
		w.rng(s.Price, MaxMoney)
	case SelAttribute:
		ao := w.open()
		ao.key("in")
		w.strs(s.Strs)
		ao.key("name")
		w.str(s.Name)
		ao.close()
	}
	o.close()
}

var condKeyName = map[CondOp]string{
	CondAll: "all", CondAny: "any", CondNot: "not", CondBranch: "branch", CondChannel: "channel",
	CondDayOfWeek: "day_of_week", CondTimeOfDay: "time_of_day", CondVisits: "customer.visits_this_month",
	CondSegment: "customer.segment", CondGrossSubtotal: "cart.gross_subtotal", CondCartQty: "cart.qty",
}

func (w *cw) cond(c *Cond) {
	o := w.open()
	o.key(condKeyName[c.Op])
	switch c.Op {
	case CondAll, CondAny:
		w.b = append(w.b, '[')
		for i, k := range c.Kids {
			if i > 0 {
				w.b = append(w.b, ',')
			}
			w.cond(k)
		}
		w.b = append(w.b, ']')
	case CondNot:
		w.cond(c.Kids[0])
	case CondBranch, CondChannel, CondSegment:
		w.inSet(c.Strs)
	case CondDayOfWeek:
		var names []string
		for wd, n := range dayNames {
			if c.Days&(1<<wd) != 0 {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		w.inSet(names)
	case CondTimeOfDay:
		to := w.open()
		to.key("from")
		w.str(hhmm(c.FromMin))
		to.key("to")
		w.str(hhmm(c.ToMin))
		to.close()
	case CondVisits, CondGrossSubtotal:
		w.rng(c.Range, MaxSafeInteger)
	case CondCartQty:
		qo := w.open()
		if c.Range.Lo > 0 {
			qo.key("gte")
			w.int(c.Range.Lo)
		}
		if c.Range.Hi < MaxSafeInteger {
			qo.key("lte")
			w.int(c.Range.Hi)
		}
		qo.key("select")
		w.sel(c.Selector)
		qo.close()
	}
	o.close()
}

func hhmm(m int) string {
	return string([]byte{byte('0' + m/600), byte('0' + m/60%10), ':', byte('0' + m%60/10), byte('0' + m%10)})
}

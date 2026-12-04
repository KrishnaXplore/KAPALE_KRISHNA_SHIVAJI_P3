package rules

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// decoder turns the parsed JSON tree into typed rules with defaults applied.
// It records independent errors and keeps going, so one submission reports
// every problem (up to MaxErrors) in document order.
type decoder struct {
	e errs
}

var (
	idRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	slotRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	todRE  = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

const (
	keysRuleSet = "schema_version, rules"
	keysRule    = "id, limit_key, name, enabled, template, availability, eligibility, pattern, benefit, requires, policy"
	keysAvail   = "from, to, branches, channels"
	keysSlot    = "slot, select, qty, role, pick"
	keysPolicy  = "priority, stackable, exclusivity_group, standalone, repeat, customer_limit"
	keysCmp     = "eq, gte, lte, gt, lt"
	keysSel     = "all, any, not, sku, category, brand, tags, unit_price, attribute"
	keysCond    = "all, any, not, branch, channel, day_of_week, time_of_day, customer.visits_this_month, customer.segment, cart.gross_subtotal, cart.qty"
)

var templates = map[string]bool{
	"percent_off_item": true, "amount_off_item": true, "buy_x_get_y": true,
	"bundle_price": true, "order_threshold": true, "nth_visit": true,
}

var dayNames = [...]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"} // time.Weekday order

// decodeRuleSet validates the document and returns its rules in document
// order. It returns nil rules if any error was recorded.
func (d *decoder) decodeRuleSet(root *node) []Rule {
	members, ok := d.object(root, "")
	if !ok {
		return nil
	}
	var version, rulesNode *node
	for _, m := range members {
		switch m.key {
		case "schema_version":
			version = m.val
		case "rules":
			rulesNode = m.val
		default:
			d.unknown(ptr("", m.key), keysRuleSet)
		}
	}
	if version == nil {
		d.e.add("/schema_version", "required field is missing", "1")
		return nil
	}
	if v, ok := d.integer(version, "/schema_version", 1, 1<<31); !ok {
		return nil
	} else if v != SchemaVersion {
		d.e.add("/schema_version", "unsupported schema version "+strconv.FormatInt(v, 10), "1")
		return nil
	}
	if rulesNode == nil {
		d.e.add("/rules", "required field is missing", "")
		return nil
	}
	if rulesNode.kind != kArray {
		d.typeErr(rulesNode, "/rules", "array")
		return nil
	}
	switch n := len(rulesNode.arr); {
	case n == 0:
		d.e.add("/rules", "must contain at least one rule", "")
		return nil
	case n > MaxRules: // checked before any rule is decoded
		d.e.add("/rules", "rule set has "+strconv.Itoa(n)+" rules; limit "+strconv.Itoa(MaxRules), "")
		return nil
	}
	rules := make([]Rule, 0, len(rulesNode.arr))
	firstID := map[string]int{}
	for i, rn := range rulesNode.arr {
		if d.e.truncated {
			break
		}
		p := ptrIdx("/rules", i)
		r, ok := d.rule(rn, p)
		if r.ID != "" { // a valid ID is registered even if the rule has other errors
			if j, dup := firstID[r.ID]; dup {
				d.e.add(ptr(p, "id"), "duplicate of "+ptr(ptrIdx("/rules", j), "id"), "")
				continue
			}
			firstID[r.ID] = i
		}
		if ok {
			rules = append(rules, r)
		}
	}
	if d.e.n() > 0 {
		return nil
	}
	return rules
}

func (d *decoder) rule(n *node, p string) (Rule, bool) {
	before := d.e.n()
	members, ok := d.object(n, p)
	if !ok {
		return Rule{}, false
	}
	r := Rule{Enabled: true}
	var (
		haveID, haveName, haveBenefit, havePolicy bool
		limitKeyNode, availNode, eligNode         *node
		patternNode, benefitNode, reqNode         *node
		policyNode                                *node
	)
	for _, m := range members {
		mp := ptr(p, m.key)
		switch m.key {
		case "id":
			haveID = true
			if s, ok := d.str(m.val, mp); ok {
				if idRE.MatchString(s) {
					r.ID = s
				} else {
					d.e.add(mp, "invalid id", "^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
				}
			}
		case "limit_key":
			limitKeyNode = m.val
		case "name":
			haveName = true
			if s, ok := d.str(m.val, mp); ok {
				s = norm.NFC.String(s) // the one designated NFC field: display text, never matched
				if c := utf8.RuneCountInString(s); c < 1 || c > 200 {
					d.e.add(mp, "must be 1 to 200 characters", "")
				} else {
					r.Name = s
				}
			}
		case "enabled":
			if b, ok := d.boolean(m.val, mp); ok {
				r.Enabled = b
			}
		case "template":
			if s, ok := d.str(m.val, mp); ok {
				if templates[s] {
					r.Template = s
				} else {
					d.e.add(mp, "unknown template", "percent_off_item, amount_off_item, buy_x_get_y, bundle_price, order_threshold, nth_visit")
				}
			}
		case "availability":
			availNode = m.val
		case "eligibility":
			eligNode = m.val
		case "pattern":
			patternNode = m.val
		case "benefit":
			haveBenefit, benefitNode = true, m.val
		case "requires":
			reqNode = m.val
		case "policy":
			havePolicy, policyNode = true, m.val
		default:
			d.unknown(mp, keysRule)
		}
	}
	for _, req := range []struct {
		have bool
		key  string
	}{{haveID, "id"}, {haveName, "name"}, {haveBenefit, "benefit"}, {havePolicy, "policy"}} {
		if !req.have {
			d.e.add(ptr(p, req.key), "required field is missing", "")
		}
	}
	r.LimitKey = r.ID
	if limitKeyNode != nil {
		mp := ptr(p, "limit_key")
		if s, ok := d.str(limitKeyNode, mp); ok {
			if idRE.MatchString(s) {
				r.LimitKey = s
			} else {
				d.e.add(mp, "invalid limit_key", "^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
			}
		}
	}
	r.Availability = d.availability(availNode, ptr(p, "availability"))
	if eligNode != nil {
		r.Eligibility = d.condRoot(eligNode, ptr(p, "eligibility"))
	}
	if patternNode != nil {
		r.Pattern = d.pattern(patternNode, ptr(p, "pattern"))
	}
	if benefitNode != nil {
		r.Benefit = d.benefit(benefitNode, ptr(p, "benefit"))
	}
	if reqNode != nil {
		r.Requires = d.requires(reqNode, ptr(p, "requires"))
	}
	if policyNode != nil {
		r.Policy = d.policy(policyNode, ptr(p, "policy"))
	}
	if d.e.n() == before {
		d.crossChecks(&r, p)
	}
	return r, d.e.n() == before
}

// crossChecks validates references between parts of one rule.
func (d *decoder) crossChecks(r *Rule, p string) {
	b := &r.Benefit
	b.SlotIndex = -1
	targets := 0
	for _, s := range r.Pattern {
		if s.Role == RoleTarget {
			targets++
		}
	}
	if b.Type.IsOrder() {
		for i, s := range r.Pattern {
			if s.Role == RoleTarget {
				d.e.add(ptr(ptrIdx(ptr(p, "pattern"), i), "role"), "order benefits allow only qualifier slots", "qualifier")
			}
		}
		if r.Policy.RepeatMax > 1 {
			d.e.add(p+"/policy/repeat/max", "order benefits apply once per order; repeat.max must be 1", "1")
		}
		r.Policy.RepeatMax = 1
		return
	}
	// The benefit's slot reference is checked first: it names the precise
	// problem. "Needs a target slot" is reported only when nothing more
	// specific applies (no pattern at all, or a bundle with only qualifiers).
	if b.Type != BundlePrice && len(r.Pattern) > 0 {
		names := make([]string, len(r.Pattern))
		for i, s := range r.Pattern {
			names[i] = s.Name
			if s.Name == b.Slot {
				b.SlotIndex = i
			}
		}
		switch {
		case b.SlotIndex < 0:
			d.e.add(ptr(p, "benefit")+"/slot", "slot "+strconv.Quote(b.Slot)+" is not defined in pattern; defined: ["+strings.Join(names, ", ")+"]", "")
			return
		case r.Pattern[b.SlotIndex].Role != RoleTarget:
			d.e.add(ptr(p, "benefit")+"/slot", `benefit targets a qualifier slot; use role "target"`, "")
			return
		}
	}
	if targets == 0 {
		d.e.add(ptr(p, "pattern"), "item benefit needs at least one target slot", "")
	}
}

func (d *decoder) availability(n *node, p string) Availability {
	a := Availability{Branches: []string{"*"}, Channels: []string{"*"}}
	if n == nil {
		return a
	}
	members, ok := d.object(n, p)
	if !ok {
		return a
	}
	for _, m := range members {
		mp := ptr(p, m.key)
		switch m.key {
		case "from":
			a.From = d.utcTime(m.val, mp)
		case "to":
			a.To = d.utcTime(m.val, mp)
		case "branches":
			if l, ok := d.wildList(m.val, mp); ok {
				a.Branches = l
			}
		case "channels":
			if l, ok := d.wildList(m.val, mp); ok {
				a.Channels = l
			}
		default:
			d.unknown(mp, keysAvail)
		}
	}
	if !a.From.IsZero() && !a.To.IsZero() && !a.From.Before(a.To) {
		d.e.add(p, "from must be before to (half-open [from, to))", "")
	}
	return a
}

// wildList is a branches/channels list: ["*"] alone, or explicit values.
func (d *decoder) wildList(n *node, p string) ([]string, bool) {
	l, ok := d.strList(n, p)
	if !ok {
		return nil, false
	}
	if len(l) > 1 && contains(l, "*") {
		d.e.add(p, `"*" must be the only entry when present`, "")
		return nil, false
	}
	return l, true
}

// utcTime accepts exactly YYYY-MM-DDTHH:MM:SSZ.
func (d *decoder) utcTime(n *node, p string) time.Time {
	s, ok := d.str(n, p)
	if !ok {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	switch {
	case err != nil:
		d.e.add(p, "must be an RFC 3339 time", "YYYY-MM-DDTHH:MM:SSZ")
	case !strings.HasSuffix(s, "Z"):
		d.e.add(p, "times must be UTC with a Z suffix", "YYYY-MM-DDTHH:MM:SSZ")
	case len(s) != len("2006-01-02T15:04:05Z"):
		d.e.add(p, "times have second precision", "YYYY-MM-DDTHH:MM:SSZ")
	default:
		return t.UTC()
	}
	return time.Time{}
}

func (d *decoder) pattern(n *node, p string) []Slot {
	if n.kind != kArray {
		d.typeErr(n, p, "array")
		return nil
	}
	if len(n.arr) > MaxSlots {
		d.e.add(p, "pattern has "+strconv.Itoa(len(n.arr))+" slots; limit "+strconv.Itoa(MaxSlots), "")
		return nil
	}
	slots := make([]Slot, 0, len(n.arr))
	seen := map[string]bool{}
	for i, sn := range n.arr {
		sp := ptrIdx(p, i)
		members, ok := d.object(sn, sp)
		if !ok {
			continue
		}
		s := Slot{Pick: PickAny}
		var have [4]bool // slot, select, qty, role
		for _, m := range members {
			mp := ptr(sp, m.key)
			switch m.key {
			case "slot":
				have[0] = true
				if v, ok := d.str(m.val, mp); ok {
					switch {
					case !slotRE.MatchString(v):
						d.e.add(mp, "invalid slot name", "^[a-z][a-z0-9_]{0,31}$")
					case seen[v]:
						d.e.add(mp, "duplicate slot name "+strconv.Quote(v), "")
					default:
						seen[v] = true
						s.Name = v
					}
				}
			case "select":
				have[1] = true
				s.Selector = d.selRoot(m.val, mp)
			case "qty":
				have[2] = true
				if v, ok := d.integer(m.val, mp, 1, MaxSlotQty); ok {
					s.Qty = int(v)
				}
			case "role":
				have[3] = true
				if v, ok := d.str(m.val, mp); ok {
					switch v {
					case "qualifier":
						s.Role = RoleQualifier
					case "target":
						s.Role = RoleTarget
					default:
						d.e.add(mp, "unknown role", "qualifier, target")
					}
				}
			case "pick":
				if v, ok := d.str(m.val, mp); ok {
					switch v {
					case "any":
						s.Pick = PickAny
					case "cheapest":
						s.Pick = PickCheapest
					case "most_expensive":
						s.Pick = PickMostExpensive
					default:
						d.e.add(mp, "unknown pick", "any, cheapest, most_expensive")
					}
				}
			default:
				d.unknown(mp, keysSlot)
			}
		}
		for k, key := range [...]string{"slot", "select", "qty", "role"} {
			if !have[k] {
				d.e.add(ptr(sp, key), "required field is missing", "")
			}
		}
		slots = append(slots, s)
	}
	return slots
}

var benefitKeys = map[string][2]string{ // type -> required keys besides "type"
	"percent_off":       {"slot", "basis_points"},
	"amount_off":        {"slot", "amount"},
	"unit_price":        {"slot", "amount"},
	"bundle_price":      {"amount"},
	"order_percent_off": {"basis_points"},
	"order_amount_off":  {"amount"},
}

func (d *decoder) benefit(n *node, p string) Benefit {
	var b Benefit
	members, ok := d.object(n, p)
	if !ok {
		return b
	}
	var typ string
	for _, m := range members {
		if m.key == "type" {
			typ, _ = d.str(m.val, ptr(p, "type"))
		}
	}
	keys, known := benefitKeys[typ]
	switch {
	case typ == "" && !hasKey(members, "type"):
		d.e.add(ptr(p, "type"), "required field is missing", "")
		return b
	case typ == "":
		return b // type error already recorded
	case !known:
		d.e.add(ptr(p, "type"), "unknown benefit type", "percent_off, amount_off, unit_price, bundle_price, order_percent_off, order_amount_off")
		return b
	}
	for i, name := range benefitNames {
		if name == typ {
			b.Type = BenefitType(i)
		}
	}
	allowed := "type, " + strings.Trim(strings.Join(keys[:], ", "), ", ")
	for _, m := range members {
		mp := ptr(p, m.key)
		if m.key == "type" {
			continue
		}
		if m.key != keys[0] && m.key != keys[1] {
			d.e.add(mp, "unknown field for benefit type "+typ, allowed)
			continue
		}
		switch m.key {
		case "slot":
			b.Slot, _ = d.str(m.val, mp)
		case "basis_points":
			b.BasisPoint, _ = d.integer(m.val, mp, 1, MaxBasisPoints)
		case "amount":
			lo := int64(0)
			if b.Type == AmountOff || b.Type == OrderAmountOff {
				lo = 1
			}
			b.Amount, _ = d.integer(m.val, mp, lo, MaxMoney)
		}
	}
	for _, k := range keys {
		if k != "" && !hasKey(members, k) {
			d.e.add(ptr(p, k), "required field is missing", "")
		}
	}
	return b
}

func (d *decoder) requires(n *node, p string) *Range {
	members, ok := d.object(n, p)
	if !ok {
		return nil
	}
	var out *Range
	for _, m := range members {
		mp := ptr(p, m.key)
		switch {
		case m.key == "items_subtotal":
			if r, ok := d.cmp(m.val, mp, 0, MaxSafeInteger); ok {
				out = &r
			}
		case isCondKey(m.key):
			d.e.add(mp, m.key+" is a context condition (stage 1); move it to eligibility", "items_subtotal")
		case isSelKey(m.key):
			d.e.add(mp, m.key+" is an item selector (stage 2); move it to pattern", "items_subtotal")
		default:
			d.unknown(mp, "items_subtotal")
		}
	}
	return out
}

func (d *decoder) policy(n *node, p string) Policy {
	var pol Policy
	members, ok := d.object(n, p)
	if !ok {
		return pol
	}
	havePriority := false
	for _, m := range members {
		mp := ptr(p, m.key)
		switch m.key {
		case "priority":
			havePriority = true
			if v, ok := d.integer(m.val, mp, -MaxPriority, MaxPriority); ok {
				pol.Priority = int(v)
			}
		case "stackable":
			pol.Stackable, _ = d.boolean(m.val, mp)
		case "standalone":
			pol.Standalone, _ = d.boolean(m.val, mp)
		case "exclusivity_group":
			if s, ok := d.str(m.val, mp); ok {
				if c := utf8.RuneCountInString(s); c < 1 || c > 64 {
					d.e.add(mp, "must be 1 to 64 characters", "")
				} else {
					pol.ExclusivityGroup = s
				}
			}
		case "repeat":
			mm, ok := d.object(m.val, mp)
			if !ok {
				continue
			}
			if !hasKey(mm, "max") {
				d.e.add(ptr(mp, "max"), "required field is missing", "")
			}
			for _, x := range mm {
				if x.key != "max" {
					d.unknown(ptr(mp, x.key), "max")
					continue
				}
				if v, ok := d.integer(x.val, ptr(mp, "max"), 1, MaxRepeat); ok {
					pol.RepeatMax = int(v)
				}
			}
		case "customer_limit":
			mm, ok := d.object(m.val, mp)
			if !ok {
				continue
			}
			lim := &CustomerLimit{}
			for _, k := range [...]string{"count", "window_hours"} {
				if !hasKey(mm, k) {
					d.e.add(ptr(mp, k), "required field is missing", "")
				}
			}
			for _, x := range mm {
				xp := ptr(mp, x.key)
				switch x.key {
				case "count":
					if v, ok := d.integer(x.val, xp, 1, MaxLimitCount); ok {
						lim.Count = int(v)
					}
				case "window_hours":
					if v, ok := d.integer(x.val, xp, 1, MaxLimitWindowHours); ok {
						lim.WindowHours = int(v)
					}
				default:
					d.unknown(xp, "count, window_hours")
				}
			}
			pol.Limit = lim
		default:
			d.unknown(mp, keysPolicy)
		}
	}
	if !havePriority {
		d.e.add(ptr(p, "priority"), "required field is missing", "")
	}
	return pol
}

// ---- expressions ----------------------------------------------------------

// exprStats tracks the per-expression limits while an expression is read.
type exprStats struct{ nodes, depth, leaves int }

func (d *decoder) checkExpr(p string, st exprStats, leafLimit bool) {
	if st.depth > MaxExprDepth {
		d.e.add(p, "nesting depth "+strconv.Itoa(st.depth)+" exceeds limit "+strconv.Itoa(MaxExprDepth), "")
	}
	if st.nodes > MaxExprNodes {
		d.e.add(p, "expression has "+strconv.Itoa(st.nodes)+" nodes; limit "+strconv.Itoa(MaxExprNodes), "")
	}
	if leafLimit && st.leaves > MaxSelectorLeaves {
		d.e.add(p, "selector has "+strconv.Itoa(st.leaves)+" leaves; limit "+strconv.Itoa(MaxSelectorLeaves), "")
	}
}

func isSelKey(k string) bool {
	switch k {
	case "sku", "category", "brand", "tags", "unit_price", "attribute":
		return true
	}
	return false
}

func isCondKey(k string) bool {
	switch k {
	case "branch", "channel", "day_of_week", "time_of_day", "customer.visits_this_month",
		"customer.segment", "cart.gross_subtotal", "cart.qty":
		return true
	}
	return false
}

// single returns the one member of an expression node.
func (d *decoder) single(n *node, p, allowed string) (member, bool) {
	members, ok := d.object(n, p)
	if !ok {
		return member{}, false
	}
	if len(members) != 1 {
		keys := make([]string, len(members))
		for i, m := range members {
			keys[i] = m.key
		}
		d.e.add(p, "must have exactly one key, found "+strconv.Itoa(len(members))+" ["+strings.Join(keys, ", ")+"]", allowed)
		return member{}, false
	}
	return members[0], true
}

func (d *decoder) selRoot(n *node, p string) *Selector {
	var st exprStats
	s := d.selector(n, p, 1, &st)
	d.checkExpr(p, st, true)
	return s
}

func (d *decoder) selector(n *node, p string, depth int, st *exprStats) *Selector {
	st.nodes++
	st.depth = max(st.depth, depth)
	m, ok := d.single(n, p, keysSel)
	if !ok {
		return nil
	}
	mp := ptr(p, m.key)
	s := &Selector{}
	switch m.key {
	case "all", "any":
		s.Op = SelAll
		if m.key == "any" {
			s.Op = SelAny
		}
		if m.val.kind != kArray {
			d.typeErr(m.val, mp, "array")
			return nil
		}
		if len(m.val.arr) == 0 {
			d.e.add(mp, "must contain at least one selector", "")
			return nil
		}
		for i, c := range m.val.arr {
			s.Kids = append(s.Kids, d.selector(c, ptrIdx(mp, i), depth+1, st))
		}
	case "not":
		s.Op = SelNot
		s.Kids = []*Selector{d.selector(m.val, mp, depth+1, st)}
	case "sku", "category", "brand":
		st.leaves++
		s.Op = map[string]SelOp{"sku": SelSKU, "category": SelCategory, "brand": SelBrand}[m.key]
		s.Strs, _ = d.inSet(m.val, mp)
	case "tags":
		st.leaves++
		tm, ok := d.single(m.val, mp, "any, all")
		if !ok {
			return nil
		}
		switch tm.key {
		case "any":
			s.Op = SelTagsAny
		case "all":
			s.Op = SelTagsAll
		default:
			d.unknown(ptr(mp, tm.key), "any, all")
			return nil
		}
		s.Strs, _ = d.strList(tm.val, ptr(mp, tm.key))
	case "unit_price":
		st.leaves++
		s.Op = SelUnitPrice
		s.Price, _ = d.cmp(m.val, mp, 0, MaxMoney)
	case "attribute":
		st.leaves++
		s.Op = SelAttribute
		mm, ok := d.object(m.val, mp)
		if !ok {
			return nil
		}
		var haveName, haveVal bool
		for _, x := range mm {
			xp := ptr(mp, x.key)
			switch x.key {
			case "name":
				haveName = true
				if v, ok := d.str(x.val, xp); ok && v != "" {
					s.Name = v
				} else if ok {
					d.e.add(xp, "must not be empty", "")
				}
			case "eq", "in":
				if haveVal {
					d.e.add(xp, "use either eq or in, not both", "")
					continue
				}
				haveVal = true
				if x.key == "eq" {
					if v, ok := d.str(x.val, xp); ok {
						if v == "" {
							d.e.add(xp, "must not be empty", "")
						}
						s.Strs = []string{v}
					}
				} else {
					s.Strs, _ = d.strList(x.val, xp)
				}
			default:
				d.unknown(xp, "name, eq, in")
			}
		}
		if !haveName {
			d.e.add(ptr(mp, "name"), "required field is missing", "")
		}
		if !haveVal {
			d.e.add(mp, "attribute needs eq or in", "eq, in")
		}
	case "items_subtotal":
		d.e.add(mp, "items_subtotal is a stage 3 condition (subtotal after item discounts); move it to requires", keysSel)
		return nil
	default:
		if isCondKey(m.key) {
			d.e.add(mp, m.key+" is a context condition (stage 1); move it to eligibility", keysSel)
		} else {
			d.unknown(mp, keysSel)
		}
		return nil
	}
	return s
}

func (d *decoder) condRoot(n *node, p string) *Cond {
	var st exprStats
	c := d.cond(n, p, 1, &st)
	d.checkExpr(p, st, false)
	return c
}

func (d *decoder) cond(n *node, p string, depth int, st *exprStats) *Cond {
	st.nodes++
	st.depth = max(st.depth, depth)
	m, ok := d.single(n, p, keysCond)
	if !ok {
		return nil
	}
	mp := ptr(p, m.key)
	c := &Cond{}
	switch m.key {
	case "all", "any":
		c.Op = CondAll
		if m.key == "any" {
			c.Op = CondAny
		}
		if m.val.kind != kArray {
			d.typeErr(m.val, mp, "array")
			return nil
		}
		if len(m.val.arr) == 0 {
			d.e.add(mp, "must contain at least one condition", "")
			return nil
		}
		for i, k := range m.val.arr {
			c.Kids = append(c.Kids, d.cond(k, ptrIdx(mp, i), depth+1, st))
		}
	case "not":
		c.Op = CondNot
		c.Kids = []*Cond{d.cond(m.val, mp, depth+1, st)}
	case "branch", "channel", "customer.segment":
		c.Op = map[string]CondOp{"branch": CondBranch, "channel": CondChannel, "customer.segment": CondSegment}[m.key]
		c.Strs, _ = d.inSet(m.val, mp)
	case "day_of_week":
		mm, ok := d.object(m.val, mp)
		if !ok {
			return nil
		}
		c.Op = CondDayOfWeek
		if !hasKey(mm, "in") {
			d.e.add(ptr(mp, "in"), "required field is missing", "")
		}
		for _, x := range mm {
			xp := ptr(mp, x.key)
			if x.key != "in" {
				d.unknown(xp, "in")
				continue
			}
			days, ok := d.strList(x.val, xp)
			if !ok {
				continue
			}
			for _, dn := range days {
				found := false
				for wd, name := range dayNames {
					if dn == name {
						c.Days |= 1 << wd
						found = true
					}
				}
				if !found {
					d.e.add(xp, "unknown day "+strconv.Quote(dn), "mon, tue, wed, thu, fri, sat, sun")
				}
			}
		}
	case "time_of_day":
		mm, ok := d.object(m.val, mp)
		if !ok {
			return nil
		}
		c.Op = CondTimeOfDay
		var have [2]bool
		for _, x := range mm {
			xp := ptr(mp, x.key)
			switch x.key {
			case "from", "to":
				s, ok := d.str(x.val, xp)
				if !ok {
					continue
				}
				if !todRE.MatchString(s) {
					d.e.add(xp, "must be a time of day", "HH:MM, 00:00 to 23:59")
					continue
				}
				mins := int(s[0]-'0')*600 + int(s[1]-'0')*60 + int(s[3]-'0')*10 + int(s[4]-'0')
				if x.key == "from" {
					have[0], c.FromMin = true, mins
				} else {
					have[1], c.ToMin = true, mins
				}
			default:
				d.unknown(xp, "from, to")
			}
		}
		for i, k := range [...]string{"from", "to"} {
			if !have[i] {
				d.e.add(ptr(mp, k), "required field is missing", "HH:MM")
			}
		}
		if have[0] && have[1] && c.FromMin == c.ToMin {
			d.e.add(mp, "from and to must differ (from > to wraps past midnight)", "")
		}
	case "customer.visits_this_month":
		c.Op = CondVisits
		c.Range, _ = d.cmp(m.val, mp, 0, MaxSafeInteger)
	case "cart.gross_subtotal":
		c.Op = CondGrossSubtotal
		c.Range, _ = d.cmp(m.val, mp, 0, MaxSafeInteger)
	case "cart.qty":
		c.Op = CondCartQty
		mm, ok := d.object(m.val, mp)
		if !ok {
			return nil
		}
		c.Range = Range{Lo: 0, Hi: MaxSafeInteger}
		var haveSel, haveBound bool
		for _, x := range mm {
			xp := ptr(mp, x.key)
			switch x.key {
			case "select":
				haveSel = true
				c.Selector = d.selRoot(x.val, xp)
			case "gte":
				haveBound = true
				if v, ok := d.integer(x.val, xp, 1, MaxSafeInteger); ok {
					c.Range.Lo = v
				}
			case "lte":
				haveBound = true
				if v, ok := d.integer(x.val, xp, 0, MaxSafeInteger); ok {
					c.Range.Hi = v
				}
			default:
				d.unknown(xp, "select, gte, lte")
			}
		}
		if !haveSel {
			d.e.add(ptr(mp, "select"), "required field is missing", "")
		}
		if !haveBound {
			d.e.add(mp, "cart.qty needs gte or lte", "gte, lte")
		} else if c.Range.Lo > c.Range.Hi {
			d.e.add(mp, "range is empty", "")
		}
	case "items_subtotal":
		d.e.add(mp, "items_subtotal is a stage 3 condition (subtotal after item discounts); move it to requires", keysCond)
		return nil
	default:
		if isSelKey(m.key) {
			d.e.add(mp, m.key+" is an item selector (stage 2); use it in a pattern slot, or count units with cart.qty", keysCond)
		} else {
			d.unknown(mp, keysCond)
		}
		return nil
	}
	return c
}

// ---- leaves ----------------------------------------------------------------

// cmp reads {eq|gte|lte|gt|lt} into an inclusive range within [lo, hi].
func (d *decoder) cmp(n *node, p string, lo, hi int64) (Range, bool) {
	members, ok := d.object(n, p)
	if !ok {
		return Range{}, false
	}
	if len(members) == 0 {
		d.e.add(p, "needs at least one comparison", keysCmp)
		return Range{}, false
	}
	r := Range{Lo: lo, Hi: hi}
	ok = true
	for _, m := range members {
		mp := ptr(p, m.key)
		switch m.key {
		case "eq", "gte", "lte", "gt", "lt":
		default:
			d.unknown(mp, keysCmp)
			ok = false
			continue
		}
		v, vok := d.integer(m.val, mp, lo, hi)
		if !vok {
			ok = false
			continue
		}
		switch m.key {
		case "eq":
			r.Lo, r.Hi = max(r.Lo, v), min(r.Hi, v)
		case "gte":
			r.Lo = max(r.Lo, v)
		case "gt":
			r.Lo = max(r.Lo, v+1)
		case "lte":
			r.Hi = min(r.Hi, v)
		case "lt":
			r.Hi = min(r.Hi, v-1)
		}
	}
	if ok && r.Lo > r.Hi {
		d.e.add(p, "range is empty", "")
		return Range{}, false
	}
	return r, ok
}

// inSet reads {"in": [...]}.
func (d *decoder) inSet(n *node, p string) ([]string, bool) {
	members, ok := d.object(n, p)
	if !ok {
		return nil, false
	}
	var out []string
	found := false
	for _, m := range members {
		mp := ptr(p, m.key)
		if m.key != "in" {
			d.unknown(mp, "in")
			continue
		}
		found = true
		out, ok = d.strList(m.val, mp)
	}
	if !found {
		d.e.add(ptr(p, "in"), "required field is missing", "")
		return nil, false
	}
	return out, ok
}

// strList reads a non-empty list of non-empty strings, sorted and
// de-duplicated (lists are sets; order carries no meaning).
func (d *decoder) strList(n *node, p string) ([]string, bool) {
	if n.kind != kArray {
		d.typeErr(n, p, "array")
		return nil, false
	}
	switch l := len(n.arr); {
	case l == 0:
		d.e.add(p, "must contain at least one value", "")
		return nil, false
	case l > MaxInListItems:
		d.e.add(p, "list has "+strconv.Itoa(l)+" values; limit "+strconv.Itoa(MaxInListItems), "")
		return nil, false
	}
	out := make([]string, 0, len(n.arr))
	ok := true
	for i, v := range n.arr {
		vp := ptrIdx(p, i)
		s, sok := d.str(v, vp)
		switch {
		case !sok:
			ok = false
		case s == "":
			d.e.add(vp, "must not be empty", "")
			ok = false
		default:
			out = append(out, s)
		}
	}
	if !ok {
		return nil, false
	}
	sort.Strings(out)
	return compactStrings(out), true
}

func compactStrings(s []string) []string {
	if len(s) < 2 {
		return s
	}
	w := 1
	for i := 1; i < len(s); i++ {
		if s[i] != s[w-1] {
			s[w] = s[i]
			w++
		}
	}
	return s[:w]
}

// ---- JSON primitives ---------------------------------------------------------

func (d *decoder) object(n *node, p string) ([]member, bool) {
	if n.kind != kObject {
		d.typeErr(n, p, "object")
		return nil, false
	}
	return n.obj, true
}

func (d *decoder) str(n *node, p string) (string, bool) {
	if n.kind != kString {
		d.typeErr(n, p, "string")
		return "", false
	}
	return n.str, true
}

func (d *decoder) boolean(n *node, p string) (bool, bool) {
	if n.kind != kBool {
		d.typeErr(n, p, "boolean")
		return false, false
	}
	return n.b, true
}

// integer reads an exact integer literal in [lo, hi]. Literals with a
// decimal point or exponent are rejected even when their value is whole, and
// anything outside ±(2^53-1) is rejected before any field-specific check.
func (d *decoder) integer(n *node, p string, lo, hi int64) (int64, bool) {
	if n.kind != kNumber {
		d.typeErr(n, p, "integer")
		return 0, false
	}
	lit := n.str
	if strings.ContainsRune(lit, '.') {
		d.e.add(p, "must be an integer literal without a decimal point", "")
		return 0, false
	}
	if strings.ContainsAny(lit, "eE") {
		d.e.add(p, "must be an integer literal without an exponent", "")
		return 0, false
	}
	v, err := strconv.ParseInt(lit, 10, 64)
	if err != nil || v > MaxSafeInteger || v < -MaxSafeInteger {
		d.e.add(p, "integer outside the safe range", "-9007199254740991..9007199254740991")
		return 0, false
	}
	if v < lo || v > hi {
		d.e.add(p, "must be between "+strconv.FormatInt(lo, 10)+" and "+strconv.FormatInt(hi, 10), strconv.FormatInt(lo, 10)+".."+strconv.FormatInt(hi, 10))
		return 0, false
	}
	return v, true
}

func (d *decoder) typeErr(n *node, p, want string) {
	d.e.add(p, "must be "+article(want)+" "+want+", found "+n.kind.String(), want)
}

func (d *decoder) unknown(p, allowed string) {
	d.e.add(p, "unknown field", allowed)
}

func article(w string) string {
	if strings.ContainsRune("aeiou", rune(w[0])) {
		return "an"
	}
	return "a"
}

func hasKey(members []member, k string) bool {
	for _, m := range members {
		if m.key == k {
			return true
		}
	}
	return false
}

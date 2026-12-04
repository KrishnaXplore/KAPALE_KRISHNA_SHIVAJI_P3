package rules6

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
)

// RuleSet is an immutable compiled rule version. It is safe for concurrent
// reads and must never be mutated after Compile returns.
type RuleSet struct {
	Version  int64
	Checksum string

	rules      []*Rule          // tie order: priority desc, id asc
	byID       map[string]int   // id -> position in rules
	bySKU      map[string][]int // ascending positions
	byCategory map[string][]int // ascending positions
	cartWide   []int            // order-level rules, ascending positions
}

// Item identifies a cart unit for candidate lookup.
type Item struct {
	SKU      string
	Category string
}

// Checksum is the hex SHA-256 of the published payload. Replicas compare it
// during prepare so both compile byte-identical input.
func Checksum(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// CompileJSON parses, validates and compiles a published payload.
func CompileJSON(version int64, raw []byte) (*RuleSet, error) {
	rs, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	return Compile(version, Checksum(raw), rs), nil
}

// Compile builds the indexes for already-validated rules (see Parse).
func Compile(version int64, checksum string, in []Rule) *RuleSet {
	rules := make([]*Rule, len(in))
	for i := range in {
		r := in[i] // copy: the set owns its rules
		rules[i] = &r
	}
	sort.Slice(rules, func(a, b int) bool { return TieLess(rules[a], rules[b]) })

	rs := &RuleSet{
		Version:    version,
		Checksum:   checksum,
		rules:      rules,
		byID:       make(map[string]int, len(rules)),
		bySKU:      map[string][]int{},
		byCategory: map[string][]int{},
	}
	for pos, r := range rules {
		rs.byID[r.ID] = pos
		if r.Type.IsOrderLevel() {
			rs.cartWide = append(rs.cartWide, pos)
			continue
		}
		for _, s := range r.Selectors() {
			if s.SKU != "" {
				rs.bySKU[s.SKU] = appendOnce(rs.bySKU[s.SKU], pos)
			} else {
				rs.byCategory[s.Category] = appendOnce(rs.byCategory[s.Category], pos)
			}
		}
	}
	return rs
}

// TieLess is the stable rule order: higher priority first, then lower ID.
func TieLess(a, b *Rule) bool {
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	return a.ID < b.ID
}

// appendOnce appends pos unless it is already last (positions arrive ascending).
func appendOnce(list []int, pos int) []int {
	if n := len(list); n > 0 && list[n-1] == pos {
		return list
	}
	return append(list, pos)
}

// Len is the number of rules in the set.
func (rs *RuleSet) Len() int { return len(rs.rules) }

// Rules returns all rules in tie order. Callers must not modify them.
func (rs *RuleSet) Rules() []*Rule { return rs.rules }

// ByID returns the rule with this ID.
func (rs *RuleSet) ByID(id string) (*Rule, bool) {
	pos, ok := rs.byID[id]
	if !ok {
		return nil, false
	}
	return rs.rules[pos], true
}

// Candidates returns, in tie order and without duplicates, every rule that
// could affect a cart with these items: rules whose SKU or category selectors
// (target, buy, get or bundle component) match any item, plus all cart-wide
// rules. It does not filter by window, branch, channel or customer facts;
// those depend on the pricing context.
func (rs *RuleSet) Candidates(items []Item) []*Rule {
	hit := make([]bool, len(rs.rules))
	for _, it := range items {
		for _, pos := range rs.bySKU[it.SKU] {
			hit[pos] = true
		}
		for _, pos := range rs.byCategory[it.Category] {
			hit[pos] = true
		}
	}
	for _, pos := range rs.cartWide {
		hit[pos] = true
	}
	out := make([]*Rule, 0, 16)
	for pos, ok := range hit {
		if ok {
			out = append(out, rs.rules[pos])
		}
	}
	return out
}

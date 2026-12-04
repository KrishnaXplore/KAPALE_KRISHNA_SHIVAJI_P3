package rules

import (
	"math/bits"
	"sort"
)

// Candidate index (docs/ALGORITHM.md §4, "Search" step 1).
//
// A rule can apply only if every pattern slot is filled, so every slot has a
// unit whose item matches the slot's selector. The index therefore keys each
// rule under ONE slot's selector keys, where keys(s) has this property:
//
//	(K) if selector s matches item it, then it carries at least one key in keys(s).
//
// keys(s) is built so that (K) holds by construction:
//
//	sku/category/brand {in: L}  -> one key per value of L. A match means the
//	                               item's field equals a value of L.
//	tags {any: L}               -> one key per tag in L. A match means the
//	                               item carries one of them.
//	tags {all: L}               -> one key, the first tag of L. A match means
//	                               the item carries every tag, so this one too.
//	attribute {name, in: L}     -> one key (name, v) per v in L.
//	all [c1..cn]                -> keys of ONE keyed child (the fewest keys).
//	                               A match means every child matches, so (K)
//	                               holds for that child.
//	any [c1..cn]                -> union of the children's keys, only if every
//	                               child is keyed. A match means some child
//	                               matches, and its keys are in the union.
//	not, unit_price, any with an unkeyed child
//	                            -> unkeyed. Nothing about the item's keys
//	                               follows from a match.
//
// Example: {"any": [{"sku": {"in": ["shirt"]}}, {"unit_price": {"lt": 1000}}]}
// is unkeyed, because a cheap non-shirt matches without carrying "shirt".
//
// Placement: a rule with an empty pattern goes in the cart-wide list; a rule
// with no keyed slot goes in the fallback list (capped at MaxFallbackRules);
// any other rule is posted under the keys of its keyed slot with the fewest
// keys. Lookup ORs the postings of every key the cart's items carry, plus
// both lists. With (K), a rule that could legally apply is always returned;
// extra candidates are dropped by later stages.

type keyKind uint8

const (
	keySKU keyKind = iota + 1
	keyCategory
	keyBrand
	keyTag
	keyAttr
)

type ikey struct {
	kind  keyKind
	name  string // attribute name
	value string
}

// selKeys returns keys(s), or nil if s is unkeyed.
func selKeys(s *Selector) []ikey {
	switch s.Op {
	case SelSKU, SelCategory, SelBrand:
		k := map[SelOp]keyKind{SelSKU: keySKU, SelCategory: keyCategory, SelBrand: keyBrand}[s.Op]
		out := make([]ikey, len(s.Strs))
		for i, v := range s.Strs {
			out[i] = ikey{kind: k, value: v}
		}
		return out
	case SelTagsAny:
		out := make([]ikey, len(s.Strs))
		for i, v := range s.Strs {
			out[i] = ikey{kind: keyTag, value: v}
		}
		return out
	case SelTagsAll:
		return []ikey{{kind: keyTag, value: s.Strs[0]}}
	case SelAttribute:
		out := make([]ikey, len(s.Strs))
		for i, v := range s.Strs {
			out[i] = ikey{kind: keyAttr, name: s.Name, value: v}
		}
		return out
	case SelAll:
		var best []ikey
		for _, k := range s.Kids {
			if ks := selKeys(k); ks != nil && (best == nil || len(ks) < len(best)) {
				best = ks
			}
		}
		return best
	case SelAny:
		var out []ikey
		for _, k := range s.Kids {
			ks := selKeys(k)
			if ks == nil {
				return nil
			}
			out = append(out, ks...)
		}
		return dedupKeys(out)
	}
	return nil // not, unit_price
}

func dedupKeys(ks []ikey) []ikey {
	sort.Slice(ks, func(i, j int) bool {
		a, b := ks[i], ks[j]
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.value < b.value
	})
	w := 0
	for i := range ks {
		if i == 0 || ks[i] != ks[w-1] {
			ks[w] = ks[i]
			w++
		}
	}
	return ks[:w]
}

// ruleKeys picks the keyed slot with the fewest keys. keyed is false if the
// pattern is non-empty and no slot is keyed (fallback).
func ruleKeys(r *Rule) (keys []ikey, keyed bool) {
	for i := range r.Pattern {
		if ks := selKeys(r.Pattern[i].Selector); ks != nil && (keys == nil || len(ks) < len(keys)) {
			keys = ks
		}
	}
	return keys, keys != nil
}

type index struct {
	words    int
	post     map[ikey]int32 // key -> offset of its bitset in arena
	arena    []uint64
	base     []uint64 // cart-wide | fallback, always returned
	cartWide int
	fallback int
}

// buildIndex indexes rules (in snapshot order). It returns the IDs of the
// fallback rules too, for the cap check.
func buildIndex(rules []Rule) (*index, []string) {
	words := (len(rules) + 63) / 64
	ix := &index{words: words, post: map[ikey]int32{}, base: make([]uint64, words)}
	var fallbackIDs []string
	for i := range rules {
		r := &rules[i]
		if len(r.Pattern) == 0 {
			ix.base[i/64] |= 1 << (i % 64)
			ix.cartWide++
			continue
		}
		keys, keyed := ruleKeys(r)
		if !keyed {
			ix.base[i/64] |= 1 << (i % 64)
			ix.fallback++
			fallbackIDs = append(fallbackIDs, r.ID)
			continue
		}
		for _, k := range keys {
			off, ok := ix.post[k]
			if !ok {
				off = int32(len(ix.arena))
				ix.arena = append(ix.arena, make([]uint64, words)...)
				ix.post[k] = off
			}
			ix.arena[int(off)+i/64] |= 1 << (i % 64)
		}
	}
	return ix, fallbackIDs
}

// Scratch is request-local space for candidate lookup. Reuse one per
// goroutine to make lookups allocation-free; never share one concurrently.
type Scratch struct {
	bits []uint64
	out  []int
}

func (ix *index) or(sc *Scratch, k ikey) {
	if off, ok := ix.post[k]; ok {
		p := ix.arena[off : int(off)+ix.words]
		for w := range sc.bits {
			sc.bits[w] |= p[w]
		}
	}
}

// candidates returns rule indexes in snapshot (tie) order.
func (ix *index) candidates(lines []Line, sc *Scratch) []int {
	if cap(sc.bits) < ix.words {
		sc.bits = make([]uint64, ix.words)
	}
	sc.bits = sc.bits[:ix.words]
	copy(sc.bits, ix.base)
	for li := range lines {
		it := &lines[li].Item
		if it.SKU != "" {
			ix.or(sc, ikey{kind: keySKU, value: it.SKU})
		}
		if it.Category != "" {
			ix.or(sc, ikey{kind: keyCategory, value: it.Category})
		}
		if it.Brand != "" {
			ix.or(sc, ikey{kind: keyBrand, value: it.Brand})
		}
		for _, t := range it.Tags {
			ix.or(sc, ikey{kind: keyTag, value: t})
		}
		for _, a := range it.Attrs {
			ix.or(sc, ikey{kind: keyAttr, name: a.Name, value: a.Value})
		}
	}
	out := sc.out[:0]
	for w, x := range sc.bits {
		for x != 0 {
			out = append(out, w*64+bits.TrailingZeros64(x))
			x &= x - 1
		}
	}
	sc.out = out
	return out
}

package pricing_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"p3/harness/oracle"
	"p3/internal/pricing"
	"p3/internal/rules"
)

// golden is one hand-derived cart (testdata/golden/*.json). Every rule type
// and every bug fix has one (AGENTS.md).
type golden struct {
	Why              string              `json:"why"`
	Rules            []map[string]any    `json:"rules"`
	Cart             [][]any             `json:"cart"` // [sku, category, price, qty, brand?, tags?]
	Total            int64               `json:"total"`
	Applied          string              `json:"applied"`
	Rejected         map[string]string   `json:"rejected"`
	Slots            map[string][][]int  `json:"slots"`
	Discounts        []int64             `json:"discounts"`       // item discount per unit
	OrderDisc        []int64             `json:"order_discounts"` // order discount per unit
	Paid             []int64             `json:"paid"`            // paid per unit
	Refund           *goldenRefund       `json:"refund"`          // units returned and the amount
	Greedy           int64               `json:"greedy"`
	GreedyTrap       bool                `json:"greedy_trap"`
	FactsUnavailable bool                `json:"facts_unavailable,omitempty"`
	Revoked          []string            `json:"revoked,omitempty"`
	Visits           int64               `json:"visits,omitempty"`
	Segments         []string            `json:"segments,omitempty"`
	Claims           map[string][]string `json:"claims"` // limit_key → committed claim times (RFC 3339)
}

type goldenRefund struct {
	Units  [][2]int `json:"units"` // [line, pos]
	Amount int64    `json:"amount"`
}

func loadGolden(t *testing.T, path string) (golden, pricing.Request) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	for _, r := range g.Rules {
		r["name"] = r["id"]
	}
	doc, _ := json.Marshal(map[string]any{"schema_version": 1, "rules": g.Rules})
	snap, err := rules.Compile(doc)
	if err != nil {
		t.Fatal(err)
	}
	var lines []rules.Line
	for _, c := range g.Cart {
		it := rules.Item{SKU: c[0].(string), Category: c[1].(string), UnitPrice: int64(c[2].(float64))}
		if len(c) > 4 {
			it.Brand = c[4].(string)
		}
		if len(c) > 5 {
			for _, tag := range c[5].([]any) {
				it.Tags = append(it.Tags, tag.(string))
			}
		}
		lines = append(lines, rules.Line{Item: it, Qty: int(c[3].(float64))})
	}
	var facts *rules.CustomerFacts
	if !g.FactsUnavailable {
		facts = &rules.CustomerFacts{
			VisitsThisMonth: g.Visits,
			Segments:        g.Segments,
		}
		for k, ts := range g.Claims {
			if facts.Redemptions == nil {
				facts.Redemptions = map[string][]time.Time{}
			}
			for _, s := range ts {
				at, err := time.Parse(time.RFC3339, s)
				if err != nil {
					t.Fatal(err)
				}
				facts.Redemptions[k] = append(facts.Redemptions[k], at)
			}
		}
	}
	var revoked map[string]bool
	if len(g.Revoked) > 0 {
		revoked = make(map[string]bool, len(g.Revoked))
		for _, id := range g.Revoked {
			revoked[id] = true
		}
	}
	return g, pricing.Request{Rules: snap, Input: rules.EvalInput{
		At: time.Date(2027, 4, 14, 12, 0, 0, 0, time.UTC), Location: time.UTC,
		Branch: "B1", Channel: "app", Lines: lines, Facts: facts, Revoked: revoked,
	}}
}

func appliedString(a []pricing.AppliedRule) string {
	var parts []string
	for _, r := range a {
		if r.Count > 1 {
			parts = append(parts, fmt.Sprintf("%s×%d", r.RuleID, r.Count))
		} else {
			parts = append(parts, r.RuleID)
		}
	}
	return strings.Join(parts, " ")
}

func oracleString(a []oracle.Applied) string {
	var parts []string
	for _, r := range a {
		if r.Count > 1 {
			parts = append(parts, fmt.Sprintf("%s×%d", r.RuleID, r.Count))
		} else {
			parts = append(parts, r.RuleID)
		}
	}
	return strings.Join(parts, " ")
}

func TestGoldenCarts(t *testing.T) {
	files, _ := filepath.Glob("testdata/golden/*.json")
	if len(files) < 20 {
		t.Fatalf("%d golden carts, want at least 20", len(files))
	}
	for _, f := range files {
		t.Run(strings.TrimSuffix(filepath.Base(f), ".json"), func(t *testing.T) {
			g, req := loadGolden(t, f)
			o, err := oracle.Solve(req.Rules, req.Input)
			if err != nil {
				t.Fatal(err)
			}
			if o.Total != g.Total || oracleString(o.Applied) != g.Applied {
				t.Fatalf("oracle disagrees with the hand derivation: %d %q, want %d %q", o.Total, oracleString(o.Applied), g.Total, g.Applied)
			}
			for _, v := range []int{pricing.SearchV1PerUnit, pricing.SearchV2UnitClass, pricing.SearchV3Decompose} {
				res, err := pricing.Price(req, pricing.Options{SearchVersion: v})
				if err != nil {
					t.Fatalf("v%d: %v", v, err)
				}
				if res.Total != g.Total || appliedString(res.Applied) != g.Applied {
					t.Fatalf("v%d: %d %q, want %d %q (%s)", v, res.Total, appliedString(res.Applied), g.Total, g.Applied, g.Why)
				}
				for id, want := range g.Rejected {
					got := ""
					for _, r := range res.Rejected {
						if r.RuleID == id {
							got = r.Reason
						}
					}
					if got != want {
						t.Errorf("v%d: %s rejected %q, want %q", v, id, got, want)
					}
				}
				for id, want := range g.Slots {
					for _, a := range res.Applied {
						if a.RuleID == id && !reflect.DeepEqual(a.Slots, want) {
							t.Errorf("v%d: %s slots %v, want %v", v, id, a.Slots, want)
						}
					}
				}
				if g.Discounts != nil {
					for u, want := range g.Discounts {
						if got := res.Units[u].ItemDiscount; got != want {
							t.Errorf("v%d: unit %d discount %d, want %d", v, u, got, want)
						}
					}
				}
				for u, want := range g.OrderDisc {
					if got := res.Units[u].OrderDiscount; got != want {
						t.Errorf("v%d: unit %d order discount %d, want %d", v, u, got, want)
					}
				}
				for u, want := range g.Paid {
					if got := res.Units[u].Paid; got != want {
						t.Errorf("v%d: unit %d paid %d, want %d", v, u, got, want)
					}
				}
				if g.Refund != nil {
					var refs []pricing.UnitRef
					for _, r := range g.Refund.Units {
						refs = append(refs, pricing.UnitRef{Line: r[0], Pos: r[1]})
					}
					if got, err := pricing.Refund(res.Units, refs); err != nil || got != g.Refund.Amount {
						t.Errorf("v%d: refund %d (%v), want %d", v, got, err, g.Refund.Amount)
					}
				}
				if g.Greedy != 0 && res.Stats.GreedyTotal != g.Greedy {
					t.Errorf("v%d: greedy %d, want %d", v, res.Stats.GreedyTotal, g.Greedy)
				}
				checkMoney(t, res)
			}
		})
	}
}

// checkMoney asserts the money invariants M1–M4 (ALGORITHM §5) with
// pricing.CheckMoney, plus a positive saving for every applied rule.
func checkMoney(t *testing.T, res *pricing.Result) {
	t.Helper()
	if err := pricing.CheckMoney(res); err != nil {
		t.Error(err)
	}
	var disc, sumApplied int64
	for _, u := range res.Units {
		if u.ItemDiscount < 0 || u.ItemDiscount > u.Price {
			t.Errorf("unit %d/%d discount %d outside [0, %d]", u.Line, u.Pos, u.ItemDiscount, u.Price)
		}
		disc += u.ItemDiscount
	}
	for _, a := range res.Applied {
		sumApplied += a.Saving
		if a.Saving <= 0 {
			t.Errorf("%s applied with saving %d", a.RuleID, a.Saving)
		}
	}
	if disc != res.ItemSavings || res.Gross-res.ItemSavings != res.ItemSubtotal ||
		res.ItemSubtotal-res.OrderSavings != res.Total || sumApplied != res.ItemSavings+res.OrderSavings {
		t.Errorf("money: gross %d item %d (units %d) S %d order %d total %d applied %d",
			res.Gross, res.ItemSavings, disc, res.ItemSubtotal, res.OrderSavings, res.Total, sumApplied)
	}
}

func TestGoldenGreedyTraps(t *testing.T) {
	files, _ := filepath.Glob("testdata/golden/*.json")
	if len(files) != 40 {
		t.Fatalf("golden cart count: %d, want 40", len(files))
	}
	traps := 0
	for _, f := range files {
		g, req := loadGolden(t, f)
		greedyTotal := greedyBaseline(t, req)
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		if g.GreedyTrap {
			traps++
			if greedyTotal <= g.Total {
				t.Errorf("%s: marked greedy_trap=true, but greedy=%d <= optimum=%d", name, greedyTotal, g.Total)
			}
		} else if greedyTotal > g.Total {
			t.Logf("note: %s has greedy=%d > optimum=%d (not marked greedy_trap)", name, greedyTotal, g.Total)
		}
	}
	if traps != 8 {
		t.Errorf("greedy_trap count = %d, want 8", traps)
	}
}

// greedyBaseline repeatedly applies the single rule application with the highest
// immediate saving until no valid rule yields a positive saving.
func greedyBaseline(t *testing.T, req pricing.Request) int64 {
	t.Helper()
	ctx, err := rules.NewEvalContext(req.Input)
	if err != nil {
		t.Fatal(err)
	}
	type unitState struct {
		line     int
		pos      int
		price    int64
		itemDisc int64
		heldBy   int // -1 if free for non-stackable
	}
	var units []unitState
	var gross int64
	for li, l := range req.Input.Lines {
		for p := 0; p < l.Qty; p++ {
			units = append(units, unitState{
				line: li, pos: p, price: l.Item.UnitPrice, heldBy: -1,
			})
			gross += l.Item.UnitPrice
		}
	}
	type eligibleRule struct {
		si    int
		r     *rules.Rule
		match [][]bool
	}
	var candRules []eligibleRule
	for _, si := range req.Rules.Candidates(req.Input.Lines, nil) {
		if req.Rules.Eligible(si, &ctx) != rules.Eligible {
			continue
		}
		r := req.Rules.Rule(si)
		match := make([][]bool, len(r.Pattern))
		for j := range r.Pattern {
			match[j] = make([]bool, len(units))
			for u, un := range units {
				match[j][u] = req.Rules.SlotMatches(si, j, &req.Input.Lines[un.line].Item)
			}
		}
		candRules = append(candRules, eligibleRule{si: si, r: r, match: match})
	}

	ruleCount := map[int]int{}
	usedByRule := map[int]map[int]bool{}
	usedGroups := map[string]int{}
	standaloneUsed := false
	appliedCount := 0
	var ordApplied []eligibleRule
	ordNSUsed := false
	var itemSavings, orderSavings int64

	for {
		if standaloneUsed {
			break
		}
		bestIdx := -1
		var bestSaving int64
		var bestSlots [][]int

		for ci, cr := range candRules {
			r := cr.r
			if r.Policy.Standalone && appliedCount > 0 {
				continue
			}
			if g := r.Policy.ExclusivityGroup; g != "" {
				if prev, ok := usedGroups[g]; ok && prev != cr.si {
					continue
				}
			}
			if r.Policy.RepeatMax > 0 && ruleCount[cr.si] >= r.Policy.RepeatMax {
				continue
			}

			if r.Benefit.Type.IsOrder() {
				if ruleCount[cr.si] > 0 {
					continue
				}
				if !r.Policy.Stackable && len(ordApplied) > 0 {
					continue
				}
				if ordNSUsed {
					continue
				}
				curS := gross - itemSavings
				if r.Requires != nil && !r.Requires.Contains(curS) {
					continue
				}
				// Check pattern presence.
				if !canFillPresence(r.Pattern, cr.match, len(units)) {
					continue
				}
				remOrd := curS - orderSavings
				var sav int64
				switch r.Benefit.Type {
				case rules.OrderPercentOff:
					sav = (remOrd * r.Benefit.BasisPoint) / 10000
				case rules.OrderAmountOff:
					sav = min(remOrd, r.Benefit.Amount)
				}
				if sav > bestSaving {
					bestSaving = sav
					bestIdx = ci
					bestSlots = nil
				}
				continue
			}

			// Item rule: pick one application.
			used := usedByRule[cr.si]
			slots := make([][]int, len(r.Pattern))
			taken := make([]bool, len(units))
			ok := true
			// Pick target slots first if we want to maximize saving, or in slot order
			// respecting pick strategy.
			for j, slot := range r.Pattern {
				var avail []int
				for u := range units {
					if taken[u] || !cr.match[j][u] || (used != nil && used[u]) {
						continue
					}
					if !r.Policy.Stackable && (units[u].heldBy != -1 || units[u].itemDisc > 0) {
						continue
					}
					avail = append(avail, u)
				}
				if len(avail) < slot.Qty {
					ok = false
					break
				}
				isTarget := slot.Role == rules.RoleTarget
				sort.Slice(avail, func(a, b int) bool {
					ua, ub := units[avail[a]], units[avail[b]]
					switch slot.Pick {
					case rules.PickCheapest:
						if ua.price != ub.price {
							return ua.price < ub.price
						}
					case rules.PickMostExpensive:
						if ua.price != ub.price {
							return ua.price > ub.price
						}
					default: // PickAny
						if isTarget {
							ra, rb := ua.price-ua.itemDisc, ub.price-ub.itemDisc
							if ra != rb {
								return ra > rb
							}
						} else {
							if ua.price != ub.price {
								return ua.price < ub.price
							}
						}
					}
					if ua.line != ub.line {
						return ua.line < ub.line
					}
					return ua.pos < ub.pos
				})
				chosen := avail[:slot.Qty]
				for _, u := range chosen {
					taken[u] = true
				}
				slots[j] = chosen
			}
			if !ok {
				continue
			}

			// Compute immediate item saving.
			var sav int64
			switch r.Benefit.Type {
			case rules.PercentOff:
				for _, u := range slots[r.Benefit.SlotIndex] {
					rem := units[u].price - units[u].itemDisc
					sav += (rem * r.Benefit.BasisPoint) / 10000
				}
			case rules.AmountOff:
				for _, u := range slots[r.Benefit.SlotIndex] {
					rem := units[u].price - units[u].itemDisc
					sav += min(rem, r.Benefit.Amount)
				}
			case rules.UnitPrice:
				for _, u := range slots[r.Benefit.SlotIndex] {
					rem := units[u].price - units[u].itemDisc
					if rem > r.Benefit.Amount {
						sav += rem - r.Benefit.Amount
					}
				}
			case rules.BundlePrice:
				var sumRem int64
				for j := range r.Pattern {
					if r.Pattern[j].Role == rules.RoleTarget {
						for _, u := range slots[j] {
							sumRem += units[u].price - units[u].itemDisc
						}
					}
				}
				if sumRem > r.Benefit.Amount {
					sav = sumRem - r.Benefit.Amount
				}
			}
			if sav <= 0 {
				continue
			}
			// Ensure already-applied order rules' Requires still hold.
			newS := gross - itemSavings - sav
			reqOK := true
			for _, oa := range ordApplied {
				if oa.r.Requires != nil && !oa.r.Requires.Contains(newS) {
					reqOK = false
					break
				}
			}
			if !reqOK {
				continue
			}
			if sav > bestSaving {
				bestSaving = sav
				bestIdx = ci
				bestSlots = slots
			}
		}

		if bestIdx < 0 {
			break
		}
		chosen := candRules[bestIdx]
		r := chosen.r
		ruleCount[chosen.si]++
		appliedCount++
		if r.Policy.Standalone {
			standaloneUsed = true
		}
		if g := r.Policy.ExclusivityGroup; g != "" {
			usedGroups[g] = chosen.si
		}
		if r.Benefit.Type.IsOrder() {
			ordApplied = append(ordApplied, chosen)
			if !r.Policy.Stackable {
				ordNSUsed = true
			}
			orderSavings += bestSaving
			continue
		}
		if usedByRule[chosen.si] == nil {
			usedByRule[chosen.si] = map[int]bool{}
		}
		for j := range bestSlots {
			for _, u := range bestSlots[j] {
				usedByRule[chosen.si][u] = true
				if !r.Policy.Stackable {
					units[u].heldBy = chosen.si
				}
			}
		}
		// Apply per-unit discount.
		switch r.Benefit.Type {
		case rules.PercentOff:
			for _, u := range bestSlots[r.Benefit.SlotIndex] {
				rem := units[u].price - units[u].itemDisc
				units[u].itemDisc += (rem * r.Benefit.BasisPoint) / 10000
			}
		case rules.AmountOff:
			for _, u := range bestSlots[r.Benefit.SlotIndex] {
				rem := units[u].price - units[u].itemDisc
				units[u].itemDisc += min(rem, r.Benefit.Amount)
			}
		case rules.UnitPrice:
			for _, u := range bestSlots[r.Benefit.SlotIndex] {
				rem := units[u].price - units[u].itemDisc
				if rem > r.Benefit.Amount {
					units[u].itemDisc += rem - r.Benefit.Amount
				}
			}
		case rules.BundlePrice:
			var targetUnits []int
			var weights []int64
			for j := range r.Pattern {
				if r.Pattern[j].Role == rules.RoleTarget {
					for _, u := range bestSlots[j] {
						targetUnits = append(targetUnits, u)
						weights = append(weights, units[u].price-units[u].itemDisc)
					}
				}
			}
			var sumW int64
			for _, w := range weights {
				sumW += w
			}
			if sumW > 0 {
				var given int64
				for idx, u := range targetUnits {
					d := (bestSaving * weights[idx]) / sumW
					units[u].itemDisc += d
					given += d
				}
				rem := bestSaving - given
				for idx := len(targetUnits) - 1; idx >= 0 && rem > 0; idx-- {
					units[targetUnits[idx]].itemDisc++
					rem--
				}
			}
		}
		itemSavings += bestSaving
	}

	return gross - itemSavings - orderSavings
}

func canFillPresence(pattern []rules.Slot, match [][]bool, nUnits int) bool {
	if len(pattern) == 0 {
		return true
	}
	used := make([]bool, nUnits)
	var dfs func(slotIdx, count, start int) bool
	dfs = func(slotIdx, count, start int) bool {
		if slotIdx == len(pattern) {
			return true
		}
		if count == pattern[slotIdx].Qty {
			return dfs(slotIdx+1, 0, 0)
		}
		for u := start; u < nUnits; u++ {
			if !used[u] && match[slotIdx][u] {
				used[u] = true
				if dfs(slotIdx, count+1, u+1) {
					return true
				}
				used[u] = false
			}
		}
		return false
	}
	return dfs(0, 0, 0)
}

package rules

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// Snapshot is one compiled, immutable rule version. It owns all of its data:
// nothing the caller passed to Compile is retained. All methods are safe for
// concurrent use; lookups take request-local Scratch space.
//
// Rules are held in tie order (priority descending, then id ascending), so
// rule indexes, Candidates and every per-rule method use that order.
// *Rule values returned by Rule are read-only by contract.
type Snapshot struct {
	checksum  string
	canonical []byte
	rules     []Rule
	byID      map[string]int
	elig      []condPlan  // nil: no eligibility tree
	slots     [][]selPlan // by rule, by slot
	allBranch []bool
	allChan   []bool
	needFacts []bool
	ix        *index
}

// Compile validates and compiles a schema-v1 rule set. On failure it
// returns a *ParseError (malformed JSON, with location) or a
// *ValidationError (every independent problem, capped at MaxErrors), and no
// snapshot. History checks (retired IDs, limit_key changes) belong to
// publish, which compares against earlier versions.
func Compile(data []byte) (*Snapshot, error) {
	if len(data) > MaxPayloadBytes {
		return nil, &ValidationError{Errors: []FieldError{{
			Path:    "",
			Reason:  "payload is " + strconv.Itoa(len(data)) + " bytes; limit " + strconv.Itoa(MaxPayloadBytes),
			Allowed: "at most 1 MiB",
		}}}
	}
	root, err := parseJSON(data)
	if err != nil {
		return nil, err
	}
	var d decoder
	rules := d.decodeRuleSet(root)
	if err := d.e.err(); err != nil {
		return nil, err
	}
	for i := range rules {
		normalizeRule(&rules[i])
	}
	sortTieOrder(rules)
	ix, fallbackIDs := buildIndex(rules)
	if len(fallbackIDs) > MaxFallbackRules {
		return nil, &ValidationError{Errors: []FieldError{{
			Path: "/rules",
			Reason: strconv.Itoa(len(fallbackIDs)) + " rules have no safe index key; limit " +
				strconv.Itoa(MaxFallbackRules) + ": " + listIDs(fallbackIDs, 20),
			Allowed: "key at least one slot by sku, category, brand, tags or attribute",
		}}}
	}
	canonical, sum := canonicalRuleSet(rules)
	s := &Snapshot{
		checksum: sum, canonical: canonical, rules: rules, ix: ix,
		byID:      make(map[string]int, len(rules)),
		elig:      make([]condPlan, len(rules)),
		slots:     make([][]selPlan, len(rules)),
		allBranch: make([]bool, len(rules)),
		allChan:   make([]bool, len(rules)),
		needFacts: make([]bool, len(rules)),
	}
	for i := range rules {
		r := &rules[i]
		s.byID[r.ID] = i
		if r.Eligibility != nil {
			s.elig[i] = compileCond(r.Eligibility)
		}
		s.slots[i] = make([]selPlan, len(r.Pattern))
		for j := range r.Pattern {
			s.slots[i][j] = compileSel(r.Pattern[j].Selector)
		}
		s.allBranch[i] = len(r.Availability.Branches) == 1 && r.Availability.Branches[0] == "*"
		s.allChan[i] = len(r.Availability.Channels) == 1 && r.Availability.Channels[0] == "*"
		s.needFacts[i] = r.NeedsCustomerFacts()
	}
	return s, nil
}

func sortTieOrder(rules []Rule) {
	sort.SliceStable(rules, func(a, b int) bool {
		if rules[a].Policy.Priority != rules[b].Policy.Priority {
			return rules[a].Policy.Priority > rules[b].Policy.Priority
		}
		return rules[a].ID < rules[b].ID
	})
}

func listIDs(ids []string, n int) string {
	if len(ids) <= n {
		return strings.Join(ids, ", ")
	}
	return strings.Join(ids[:n], ", ") + " and " + strconv.Itoa(len(ids)-n) + " more"
}

// SchemaVersion is the schema the snapshot was decoded with.
func (s *Snapshot) SchemaVersion() int { return SchemaVersion }

// Checksum is "sha256:<hex>" of the canonical bytes.
func (s *Snapshot) Checksum() string { return s.checksum }

// Canonical returns a copy of the canonical RFC 8785 bytes.
func (s *Snapshot) Canonical() []byte { return append([]byte(nil), s.canonical...) }

// Len is the number of rules.
func (s *Snapshot) Len() int { return len(s.rules) }

// Rule returns rule i in tie order. Read-only.
func (s *Snapshot) Rule(i int) *Rule { return &s.rules[i] }

// Lookup returns the index of the rule with this ID.
func (s *Snapshot) Lookup(id string) (int, bool) {
	i, ok := s.byID[id]
	return i, ok
}

// CartWideRules and FallbackRules count the rules every lookup returns.
func (s *Snapshot) CartWideRules() int { return s.ix.cartWide }

// FallbackRules counts rules with a pattern but no safe index key.
func (s *Snapshot) FallbackRules() int { return s.ix.fallback }

// NewScratch returns lookup space sized for this snapshot.
func (s *Snapshot) NewScratch() *Scratch {
	return &Scratch{bits: make([]uint64, s.ix.words), out: make([]int, 0, len(s.rules))}
}

// Candidates returns, in tie order, every rule that could apply to a cart
// with these lines (a superset; see index.go). The result aliases sc and is
// valid until sc is next used. A nil sc allocates.
func (s *Snapshot) Candidates(lines []Line, sc *Scratch) []int {
	if sc == nil {
		sc = s.NewScratch()
	}
	return s.ix.candidates(lines, sc)
}

// EligibilityNodes is the size of rule i's compiled eligibility plan: a
// deterministic upper bound on the nodes one Eligible call evaluates, used
// for work accounting (docs/ALGORITHM.md §4, Limits).
func (s *Snapshot) EligibilityNodes(i int) int { return len(s.elig[i]) }

// SlotMatches reports whether the item matches slot j of rule i.
func (s *Snapshot) SlotMatches(i, j int, it *Item) bool { return s.slots[i][j].match(it) }

// Eligible runs stage 1 for rule i and returns Eligible or the
// highest-precedence rejection reason.
func (s *Snapshot) Eligible(i int, c *EvalContext) Reason {
	r := &s.rules[i]
	switch {
	case c.revoked[r.ID]:
		return ReasonRevoked
	case !r.Enabled:
		return ReasonDisabled
	case !r.Availability.From.IsZero() && c.at.Before(r.Availability.From),
		!r.Availability.To.IsZero() && !c.at.Before(r.Availability.To):
		return ReasonOutsideWindow
	case !s.allBranch[i] && !contains(r.Availability.Branches, c.branch),
		!s.allChan[i] && !contains(r.Availability.Channels, c.channel):
		return ReasonBranchOrChannel
	case c.facts == nil && s.needFacts[i]:
		return ReasonFactsUnavailable
	case r.Policy.Limit != nil && limitUsed(r, c):
		return ReasonLimitUsed
	case s.elig[i] != nil && !s.elig[i].eval(0, c):
		return ReasonEligibilityFalse
	}
	return Eligible
}

// limitUsed: at most Count committed redemptions per limit_key in the
// trailing WindowHours; eligible again at exactly WindowHours.
func limitUsed(r *Rule, c *EvalContext) bool {
	window := time.Duration(r.Policy.Limit.WindowHours) * time.Hour
	n := 0
	for _, t := range c.facts.Redemptions[r.LimitKey] {
		if c.at.Sub(t) < window {
			n++
		}
	}
	return n >= r.Policy.Limit.Count
}

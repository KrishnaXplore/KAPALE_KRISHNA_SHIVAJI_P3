# Pricing algorithm, rule semantics and verification

Companion to [DESIGN.md](../DESIGN.md). Given a priced cart (prices from the pinned catalog version), an immutable rule version, an evaluation time and a customer-facts snapshot, return the **lowest valid total**, a canonical trace and the exact discount on every unit. Schema: [`schema/rule.v1.schema.json`](schema/rule.v1.schema.json); examples: [`schema/examples/`](schema/examples/).

## 1. Rule model (schema v1)

A promotion is **configuration**, not code. It is built from five typed parts; the optimizer knows only these parts, never "rule types".

```text
Promotion = Eligibility  (stage 1: who, when, where)
          + Pattern      (stage 2: which unit groups an application needs)
          + Benefit      (what one application, or the order, gets)
          + Requires     (stage 3: conditions on the final item subtotal)
          + Policy       (stacking, exclusivity, standalone, priority, repeat, customer limit)
```

```json
{
  "schema_version": 1, "id": "BURGER3_DESSERT50", "limit_key": "BURGER3_DESSERT50",
  "name": "3 burgers + spend 1,000: 50% off cheapest dessert on 5th visit", "enabled": true,
  "availability": {"from": "2027-04-01T00:00:00Z", "to": "2027-05-01T00:00:00Z",
                   "branches": ["*"], "channels": ["app", "till"]},
  "eligibility": {"all": [{"customer.visits_this_month": {"eq": 4}},
                          {"not": {"branch": {"in": ["B12"]}}}]},
  "pattern": [
    {"slot": "buy",  "select": {"category": {"in": ["burgers"]}}, "qty": 3, "role": "qualifier"},
    {"slot": "gift", "select": {"category": {"in": ["desserts"]}}, "qty": 1, "role": "target", "pick": "cheapest"}
  ],
  "benefit": {"type": "percent_off", "slot": "gift", "basis_points": 5000},
  "requires": {"items_subtotal": {"gte": 100000}},
  "policy": {"priority": 10, "stackable": false, "exclusivity_group": "food",
             "standalone": false, "repeat": {"max": 1}, "customer_limit": {"count": 1, "window_hours": 720}}
}
```

### Building blocks

| Part | Primitives |
|---|---|
| Selector tree (`all` / `any` / `not`) | `sku`, `category`, `brand`, `tags` (`any`/`all`), `unit_price` (`gte`/`lte`), `attribute` (`eq`/`in`) |
| Eligibility tree (`all` / `any` / `not`) | `branch`, `channel`, `day_of_week`, `time_of_day` (business timezone), `customer.visits_this_month`, `customer.segment`, `cart.gross_subtotal`, `cart.qty` (selector, count; no consumption) |
| Pattern slot | `select`, `qty` ≥ 1, `role` = `qualifier` (consumed, not discounted) or `target` (consumed and discounted), `pick` = `any` / `cheapest` / `most_expensive` |
| Item benefit (needs a pattern) | `percent_off` (bp, per target unit), `amount_off` (per target unit), `unit_price` (set each target unit to a price), `bundle_price` (whole application, all slots, costs this amount) |
| Order benefit (empty pattern) | `order_percent_off` (bp), `order_amount_off` |
| Requires | `items_subtotal` (`gte`/`lt`) — subtotal after all item discounts of the candidate |
| Policy | `priority`, `stackable`, `exclusivity_group`, `standalone` (no other rule may apply with it), `repeat.max` (applications per cart; default unlimited for item rules), `customer_limit` (`count` per `window_hours`, keyed by `limit_key`) |

The six Aptos rule types are **templates** that compile to this model (see `schema/examples/`):

| Aptos type | Compiled form |
|---|---|
| % or fixed off item/category | one `target` slot (qty 1) + `percent_off` / `amount_off`, unlimited repeat |
| Buy X get Y, cheapest free | `qualifier` slot (X) + `target` slot (Y, `pick: cheapest`) + `percent_off` 10000 |
| Bundle price | N slots + `bundle_price` |
| Order spend threshold | empty pattern + `requires.items_subtotal` + order benefit |
| Nth visit in month | `eligibility: customer.visits_this_month eq N−1` + order (or item) benefit |
| Once per 30 days | `policy.customer_limit {count: 1, window_hours: 720}` |

**Tiered** offers (3 for 10 %, 5 for 20 %) are several rules in one exclusivity group; the optimizer picks the best tier. **Spend X get Y** is a target slot plus `requires.items_subtotal`. No new primitive is needed for either.

### Condition stages (what keeps composable rules exact)

Every condition is classified at publish. A rule whose conditions cannot all be staged is **rejected**.

| Stage | Known | Conditions | Use in search |
|---|---|---|---|
| 1 Context | before search | availability, eligibility tree, customer limit, `enabled`, revocation | filter the rule out with a reason |
| 2 Pattern | while assigning units | slots, selectors, qty, pick, repeat | generate applications lazily |
| 3 Final | at a complete candidate | `requires.items_subtotal` | checked on the candidate's final item subtotal |

Rejected at publish: conditions on another promotion's outcome, on totals after order discounts, self-reference, depth > 6, > 32 condition nodes, > 16 selector leaves, > 4 slots, slot qty > 20, `repeat.max` > 50. These limits are what make the latency budget arguable (§4).

### Encoding, defaults, canonical form and compatibility

**Number formats.** Every number is a JSON integer literal: money in minor units (0 … 10¹⁰), percentages in basis points (1 … 10000), quantities and counts as small integers. Decimal points and exponents are rejected by the compiler even where JSON Schema would accept `4000.0`. Times are RFC 3339 in UTC with a `Z` suffix, second precision; `time_of_day` is `HH:MM` in the business timezone. IDs match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`. Invalid Unicode is rejected. NFC normalisation applies only to fields the schema designates — in v1 only `name` (display text, never matched); identifiers, JSON keys and every matched value (SKU, category, brand, tags, attributes, branch, channel, segment) are kept byte-exact, so a rule can never match a different value than the one authored.

**Defaults** (applied by the compiler before checksumming, so an omitted field and its default produce the same checksum):

| Field | Default |
|---|---|
| `enabled` | `true` |
| `limit_key` | `id` |
| `availability.from` / `to` | open |
| `availability.branches` / `channels` | `["*"]` (all) |
| `eligibility`, `requires` | none (always true) |
| `pattern[].pick` | `any` |
| `policy.stackable`, `policy.standalone` | `false` |
| `policy.exclusivity_group` | none |
| `policy.repeat.max` | unlimited for rules with a pattern (bounded by units), 1 for order benefits |
| `policy.customer_limit` | none |

**Canonical form and checksum.** The compiler parses, applies defaults, sorts `rules` by `id`, sorts every `in` list and every `all`/`any` child list by its canonical serialisation, and serialises with RFC 8785 (JSON Canonicalization Scheme). `checksum = "sha256:" + hex(SHA-256(canonical bytes))`. Both replicas must report the same checksum at prepare, and the same checksum is stored in `rule_versions`. Semantically identical drafts therefore have identical checksums, whatever their formatting or key order. Integers are limited to ±(2⁵³ − 1) before serialisation, because RFC 8785 writes numbers as IEEE doubles; anything larger is rejected rather than silently rounded. Compiled plans evaluate `all`/`any` children **in canonical order**, so the checksum fully determines behaviour; this never changes a stage-1 reason, because reasons are per rule (`eligibility_false`), not per child. Pattern slots keep their authored order, which names and orders them in the trace.

**Compiler rules beyond the schema** (enforced by `internal/rules`; each closes an ambiguity the structural schema leaves open):

- Expression limits apply per tree: the eligibility tree, each slot's selector, and each `cart.qty` selector. Depth counts nodes from the root to the deepest leaf, so a leaf under five `not`s has depth 6.
- Comparisons (`eq`/`gte`/`lte`/`gt`/`lt`) combine into one inclusive range; an empty range is rejected. The canonical form writes the range as `gte`/`lte`, so `{"eq": 2}` and `{"gt": 1, "lt": 3}` have one checksum.
- `cart.qty` needs `gte` or `lte`; `attribute` needs exactly one of `eq` or `in`. Without these the predicate has no meaning.
- `"*"` must be the only entry of `branches`/`channels`; mixing it with names is ambiguous.
- `time_of_day` with `from` = `to` is rejected (empty or all-day is unclear); `from` > `to` wraps past midnight. Both ends are business-timezone minutes, half-open `[from, to)`.
- Order benefits allow only `repeat.max` 1, the default: they apply once per order.
- An item benefit's `slot` reference is checked before "needs a target slot", so the error names the precise problem.
- Error paths are RFC 6901 JSON Pointers (`/rules/3/pattern/1/select/all/0`); the dotted form `rules[3].pattern[1].select.all[0]` is derived for display.

**Schema compatibility.** `schema_version` is per rule set. Unknown fields are always rejected, so v1 never silently changes meaning. Any change in meaning, or any new field, is a new schema version; the engine supports a declared set of versions, and published versions are **never rewritten** — they replay with the decoder of their own schema version. Drafts may be migrated v1 → v2 by a tool whose output is re-validated and re-simulated before publish.

**Pricing semantics version.** Separate from the schema: an integer `semantics_version` compiled into the engine and stored with every quote. It increases whenever a code change could alter any total, unit assignment or trace for the same inputs (detected by the golden carts and a recorded quote corpus failing). Evaluators for every semantics version referenced by a retained quote stay in the binary as frozen packages; replay selects the one the quote recorded, and refuses with `replay_unsupported` (and an alert) rather than guess.

**Search version.** A second integer, `search_version`, identifies the deterministic search behaviour: effective optimization flags, traversal order and work-unit accounting. Defined so far: **1** per-unit baseline; **2** = 1 + `opt.unitclass`; **3** = 2 + `opt.decompose`, the default for new quotes (§4). Each quote records the version it ran under and replay passes that version explicitly, so changing the default never alters an existing quote's replay. Correct optimizations never change the winner, but they do change the work count, so a quote that succeeded within its work budget could fail on replay under different settings. Every quote stores `search_version` and its numeric work budget; replay runs the recorded search version with that budget and its own wall-clock deadline (2 s).

### Domain definitions

- **Unit**: one item of a line; units of a line are identical (same SKU, attributes, catalog price). Unit key = (line, index).
- **Visit**: one committed, non-cancelled order of the customer, at any branch or channel, in the business-calendar month of the business timezone, which the catalog version carries (pinned per quote; `catalog_versions.timezone`). Multiple orders on one day are multiple visits. ([ADR 0007](decisions/0007-visit-is-committed-order.md))
- **Customer limit**: at most `count` committed redemptions per `limit_key` in the trailing `window_hours` elapsed hours: claims strictly newer than `at − window_hours` count, so a claim exactly `window_hours` old has aged out. Eligible again at exactly `window_hours`. An order makes **one claim per `limit_key`** however many times its rules applied and however many applied rules share the key (rules sharing a key form one family; the claim names the smallest applied rule ID). Claims are written at checkout only, from the order's winning combination; history is read for up to 8,784 h (`rules.MaxLimitWindowHours`). `limit_key` defaults to `id`, cannot change for an existing ID, and IDs are never reused ([security.md](security.md#5-promotion-id-lifecycle)).
- **Validity window**: half-open `[from, to)`.

## 2. Compatibility policy (the single source of truth)

All unit and rule interactions are decided by this table, implemented in one module (`compat`), never inside individual rule handlers.

| Pair | Same unit? | Same cart? |
|---|---|---|
| Non-stackable item app ↔ non-stackable item app (any rules, incl. same rule) | **No** — a unit is consumed by at most one non-stackable application, whether as qualifier or target | yes, if units disjoint |
| Stackable item app ↔ non-stackable item app | **Yes** — stackable applies to the unit's remaining price after non-stackable discounts | yes |
| Stackable item app ↔ stackable item app (different rules) | **Yes**, applied in tie order on the remaining price | yes |
| Same stackable rule, repeated | **No** — its applications use distinct units | — |
| Order rule ↔ anything | consumes no units | non-stackable order rule: no other order rule; stackable order rules combine |
| Two rules in the same `exclusivity_group` | — | **No** — at most one distinct rule per group, across item and order rules |
| `standalone: true` rule ↔ any other rule | — | **No** |
| Any rule with zero effective saving | — | dropped from the applied list (cannot win ties by appearing) |

**Evaluation order** of a complete candidate: non-stackable item discounts on gross unit prices → stackable item discounts in tie order on remaining unit prices → stage-3 checks on the item subtotal *S* → order discounts in tie order, each `min(nominal(S), payable)`. Percent savings round down.

## 3. `pick` semantics (cheapest / most expensive)

For rule *r* and a slot *s* with `pick: cheapest`, let *T* be all units *r* places in *s* across all its applications. The **pool** is every unit matching *s*'s selector that is **not consumed by another rule's application** — it includes units left unused and units *r* itself uses as qualifiers or in other slots. Order units by key (unit price ↑, line ↑, unit ↑). The candidate is valid only if *T* are exactly the first |*T*| units of the pool by that key. `most_expensive` mirrors this; `any` has no constraint.

Consequences, each with a golden cart:

| Case | Result |
|---|---|
| Buy 2 get cheapest free, items 100 / 200 / 300, same selector | 100 is free (200, 300 qualify). The search cannot make 300 "cheapest" by spending 100 as a qualifier. |
| Equal prices on different lines | earlier line's unit is the reward |
| Repeated applications (buy 2 get 1 ×2 over 6 items) | the two cheapest units overall are free |
| Competing rule takes the cheapest unit (40 % off it) | the next cheapest remaining unit is free; allowed, because the competitor consumed it |
| Qualifier and target selectors partly overlap | pool rule above applies unit by unit |

Because units of a line are identical, the check runs per line class: violated iff some pool line has key strictly below the highest-key line holding a target unit.

## 4. Optimization

### Formulation

Units *U* with prices *p_u*. After stage 1, rules *R*. An **application** *a* of rule *r* assigns units to every slot of *r*. Choose a set *A* of applications and a set *O* of order rules such that:

1. each unit is in at most one non-stackable application;
2. each stackable rule's applications are unit-disjoint;
3. applications per rule ≤ `repeat.max`; `pick` validity (§3) holds;
4. ≤ 1 distinct chosen rule per exclusivity group; a `standalone` rule is chosen alone;
5. order rules: one non-stackable, or any set of stackable;
6. every chosen rule's stage-3 condition holds at the final item subtotal *S*;

minimising **total = S − order savings(S)** under the evaluation order of §2. This is weighted set packing with conflicts (NP-hard), hence exact branch-and-bound with explicit limits rather than greedy.

### Search

1. **Index and filter** (stage 1). Each rule is indexed under the keys of **one** of its slots — a rule can only apply if every slot is filled, so any one slot's keys suffice; the compiler picks the slot whose keys are most selective. Keys of a selector: `sku`/`category`/`brand`/`attribute` `in` lists and `tags.any` give their values; `tags.all` gives its first tag (every listed tag is required, so any one is a safe key); `all` gives the keys of its most selective keyed child; `any` gives the union only if every child is keyed. `not`, `unit_price` and unkeyed `any` give **no key**. Candidate retrieval ORs the posting bitsets of the cart lines' attribute values, then ORs two lists that are always evaluated: the **cart-wide list** (rules with an empty pattern) and the **fallback list** (rules with no keyed slot). Retrieval never drops a rule that could apply; the fallback list is capped at 100 rules per version and is part of every benchmark. Compiled eligibility plans then filter, and each rule dropped here gets a stage-1 reason.
2. **Units.** The baseline keeps **per-unit state**: stable unit IDs (line, position) and consumption bitsets covering the 500-unit limit. Units of one line start identical but can diverge during search (one takes a non-stackable discount, so its remaining balance and its place in a `pick` pool differ from its neighbours'). Grouping them into classes (`opt.unitclass`) is an optional optimization, valid only while the grouped units remain interchangeable.
3. **Incumbent.** Greedy by tie order (taking `pick` constraints into account) gives a feasible start; if its result is invalid the undiscounted cart is the incumbent.
4. **Branching.** Levels follow the evaluation order of §2: non-stackable item rules in tie order (priced at gross), then stackable item rules in tie order (on remaining balances), then order rules in tie order (at the final *S*). At each level: include with an application vector, or skip. Applications are generated lazily as unit sets per slot drawn from the still-available units (count vectors per run when `opt.unitclass` applies), larger repeat counts first and, within a slot, the most valuable units first, honouring `repeat.max`. Exclusivity and standalone are checked as rules are included. A `pick` choice is checked as soon as it is certain (a unit left below it that no later rule can take); the rest of the check runs on the complete non-stackable assignment, when every pool is final.
5. **Leaf.** Check stage 3 on *S*; evaluate order options (each `min(nominal(S), payable)`, non-positive savings not applied); compare under ADR 0008.

**Semantics fixed by the implementation** (each has a golden cart or oracle coverage):

- **Zero saving.** An application that saves nothing is not made, and a rule with no positive application is not chosen, so it holds no unit, group or pool position (Phase 2 acceptance: a zero-saving rule cannot change another offer's reward pool).
- **Canonical dealing.** A rule's slot units are kept ascending by unit index; application *a* takes positions [*a*·qty, (*a*+1)·qty) of each slot. The assignment key and per-application roles use this dealing.
- **Pools.** For a non-stackable rule, a `pick` slot's pool is every unit matching the slot that no *other* non-stackable rule holds (stackable rules consume nothing). For a stackable rule it is every matching unit no non-stackable rule holds, keyed by remaining balance (§3 key with balance in place of price).
- **`most_expensive` key:** price ↓, then line ↑, unit ↑ (the mirror of `cheapest` on price only, so equal prices still favour the earlier line).
- **Order-rule qualifier slots** are a presence condition: the cart must hold disjoint units for every slot (Hall's condition over the slots' matching units). They consume nothing and do not interact with item rules.
- **Stackable `bundle_price`** saves Σ remaining balances − amount and spreads the saving over its units by remaining balance (largest remainder, ties to the later unit, §5).
- **Unit classes** (`opt.unitclass`) are runs of consecutive positions of one line with identical history. A run splits at a segment taken by a rule and at a bundle application boundary (applications of a bundle can diverge in balance). Within a run a rule takes the lowest positions, and `pick` slots are filled before other slots, so the choice is the canonical one.
- **Unit state** is kept as per-unit holder arrays (holding level and slot per unit, free units per line) rather than bitsets: the same information, with the holder of a unit available in O(1) for pool checks.
- **Rejection reasons are evidence-based.** `tie_break`: an evaluated valid candidate containing the rule has the winner's total. `worse_total`: one exists and costs more — either evaluated, or found by a separate search of the rule alone within 500 work units (pruning is strict and never drops a tie, so any valid candidate with the rule not seen at the winner's total costs more). Otherwise `not_selected`. `no_matching_units` comes from a static check: Hall's condition on the slots and a positive saving for some application.

### Bound (safe)

A node is cut when a lower bound on the total of every completion is **strictly greater** than the incumbent's total (ties are never pruned). Let *f* be the fixed non-stackable savings so far. The item subtotal of any completion lies in [*lo*, *hi*] with *hi* = gross − *f* and *lo* = *hi* − UB_ns − UB_st, where UB_st sums each stackable rule's capacity at gross prices (balances never exceed gross). UB_ns, the most the unresolved non-stackable rules can still save, is the **smallest** of three bounds, each valid on its own:

1. **Per-unit attribution.** Every application's saving is split over its units so that the units' values sum to at least the saving; since non-stackable applications use disjoint units, Σ over free units of the largest value any remaining rule gives that unit bounds them all. A rule may attribute its saving to any one slot (each unit there gets its own gain plus an equal share, rounded up, of the most the other slots can add, less a bundle's amount) or, for a bundle, spread the amount over all its units. The attribution is chosen jointly for the cart so the root bound is smallest: rules drawing on one scarce slot (meal deals sharing the drinks) then count at most as many applications as that slot can fill.
2. **Per-rule caps on the current state.** A rule fits at most *k*max applications (each slot needs `qty` free units of its lines, each application Σqty distinct units of the union, and `repeat.max`). *k* applications save at most their best units: for a bundle, the *k*·Σqty dearest free units less *k*·amount (best *k*); otherwise the *k*max·qty largest per-unit savings. When the benefit slot is `pick: cheapest` and every slot lies within its selector, §3 makes the targets the cheapest *k*·qty of the rule's own *k*·Σqty units, so they save at most the same ranks among the free units. Rules of one exclusivity group count once (the largest).
3. **Lagrangian.** Give every free unit of line *l* a price λ_l ≥ 0. Any set of applications saves at most Σ λ over free units plus, per rule, the most that rule alone gains from applications valued at saving − Σλ of their units (relaxed: each slot takes its best units independently, `pick` and stage 3 ignored; at most one rule per group). Every λ is valid; a few deterministic integer subgradient steps from the attribution values (bounded, counted as work) tighten it per cart.

Inside generation the same bounds are applied to partial choices: each chosen unit adds a fixed amount to the child's bound (its saving less the later rules' per-unit value, or its saving under the caps), and the units still to choose are bounded by the best remaining value of their slot.

**Order stage.** With the order rules the state still admits and every `requires` range ignored, a completion with item subtotal *S* pays at least min over (one non-stackable order rule; all stackable ones, one per group) of *S* − percentOf(*S*, *b*) − *a* (a sum of floors is at most the floor of the sum). For *b* ≤ 100% this is non-decreasing in *S*, so evaluating it at *lo* bounds every *S* in range; for *b* > 100% it is evaluated at *hi*. Totals are never negative.

**What the order term bounds, and why it is safe in schema v1.** The search never uses an upper bound on order *savings* evaluated at one subtotal: at 10%, the lowest reachable subtotal of 80 gives 8 off while a reachable 100 gives 10 off, so 8 does not bound the saving. It uses a **lower bound on the payable total** over the whole reachable range [*lo*, *hi*]: lb = max(0, min over order options of *S* − percentOf(*S*, *b*) − *a*), evaluated at *lo* when *b* ≤ 100% and at *hi* otherwise (above; at 10% over [80, 100] it is 72, and the real totals are 72 at 80 and 90 at 100). Safe because, in schema v1: every order benefit is a percentage of *S* or a fixed amount (no tiered amounts; tiers are separate rules in an exclusivity group, so one rule applies); stackable rules each save min(nominal(*S*), payable) and a sum of rounded-down percentages is at most the rounded-down sum; one rule per group is bounded by the group's largest percentage and largest amount; `requires` ranges are ignored, which only adds options; and *S* − floor(*S*·*b*/10000) − *a* is non-decreasing in *S* for *b* ≤ 10000 because the floor rises by at most 1 per unit of *S*. `TestOrderLowerBound` checks this against a brute-force order stage (every legal subset, tie order, payable cap, rounding) on random rules and ranges. At a leaf, where *S* is exact, the remaining order rules are bounded by their nominal savings at that *S*. A new benefit type whose payable total is not monotone in *S* (for example a tiered amount schedule) must bring its own proven bound before it can ship.

### Speed-ups: preconditions and enablement

Per-unit state, lazy best-first generation, the bound and bitsets are the base search. `opt.unitclass` and `opt.decompose` are enabled by default in `search_version = 3` after oracle verification ([ADR 0009](decisions/0009-production-solver.md)); `opt.memo` and `opt.dominance` remain off by default, switched on only when the evidence in the last column exists. Enabling one changes `search_version`.

| Flag | Technique | Precondition that preserves the total **and** the tie-break | Evidence to enable |
|---|---|---|---|
| `opt.unitclass` | Treat units of one line as a class: applications choose counts per class, canonical unit IDs assigned after search | The grouped units are interchangeable for every remaining decision: same remaining balance, same slot roles so far, same position in every `pick` pool that can still be filled. A class splits as soon as one of its units diverges. | Per-unit baseline and oracle: identical totals, winners and canonical assignments on ≥ 10,000 seeded carts, including carts with unequal balances on same-line units; benchmark on dense carts |
| `opt.decompose` | Conflict graph over item rules (shared line or exclusivity group); solve connected components separately and combine | No `standalone` rule; no exclusivity group holds both an item and an order rule; the stackable order percentages (one per group) sum to ≤ 100%; and **every `requires` range is constant over the reachable subtotal** [gross − item bound, gross] (holds throughout, so the rule is unconditional, or nowhere, so it is never chosen). Then the total is *f*(*S*) = *S* − best order saving(*S*), non-decreasing, so the lowest total takes every component at its largest saving. *f* can be flat for a step where a percentage's floor jumps; candidates whose *S* lies in that flat run tie on the total, so a second pass finds each component's best candidate at every saving within the run, and the combinations are compared under ADR 0008. That comparison decomposes: the first differing rule in tie order (and the first differing key segment) lies in exactly one component. | Oracle: identical totals, winners and reasons with the flag on/off on ≥ 10,000 seeded carts plus a separable population, ≥ 2,000 of them decomposed; golden carts unchanged (one golden cart exercises the flat run) |
| `opt.memo` | Memoise item-stage sub-problems keyed by everything later decisions depend on: (rule index, available units with their remaining balances, roles already held in `pick` pools, occupied exclusivity groups and standalone state, repeat counts so far, claimed customer limits, and the threshold inputs: item subtotal so far) | Same as decomposition. Rules are visited in tie order and canonical units are assigned in rank order, so for a fixed prefix the remaining order of candidates is decided by (saving, chosen-rule suffix, suffix unit codes) — exactly what the memo stores and compares. | Same as above, plus a hit-rate measurement on the dense corpus |
| `opt.dominance` | Within one rule, drop application *A* if another application *B* uses a subset of *A*'s units (or component-wise ≤ units per line, for units that are still interchangeable) and saves strictly more, or saves equally with a smaller canonical unit code | All of the rule's slots are `pick: any`, and no eligible rule has a stage-3 condition or threshold (a larger saving must not be able to break one). | Same as decomposition |

When a precondition fails for a cart, that technique is skipped for that cart and the search runs jointly; the bound always applies.

### Order benefits that depend on item choices

The item subtotal *S* is decided by the item stage, and order benefits depend on *S*: thresholds (`requires.items_subtotal`) can switch on or off, and order percentages scale with *S*. So the cheapest total is **not** always reached by the largest item saving. Example: gross 5,100; item rule saves 200; order rule "S ≥ 5,000 → 500 off". With the item rule *S* = 4,900, the threshold fails and the total is 4,900. Without it *S* = 5,100 and the total is 4,600 — better. The search therefore evaluates order options at every **complete** candidate (leaf), not after choosing items greedily; stage-3 conditions of item rules are checked on the same final *S*. The bound stays safe because it adds every order rule's nominal saving at the **gross** subtotal (order percentages are monotone in *S* ≤ gross, and thresholds are ignored, which only overestimates).

### Deterministic winner

Compare (1) total; (2) the **characteristic vector of chosen rules in tie order**: at the first rule where the candidates differ, the one that **includes** it wins (higher priority wins; it decomposes over independent components, unlike a sorted-list prefix rule); (3) the canonical unit assignment: the key lists, for each chosen item rule (non-stackable rules in tie order, then stackable rules in tie order — the evaluation order of §2), per slot the unit count and then the unit indices ascending; the lexicographically smaller key wins. Rules with zero saving are not "chosen". The trace is built from the winner in a fixed traversal order. No map iteration, clock or randomness.

### Limits (explicit, never a silently worse price)

| Limit | Value | On breach |
|---|---|---|
| Calculation deadline | 35 ms (quote), 2 s (replay) | `503 search_budget_exceeded` |
| Work budget | 200,000 units, saved with the quote (see accounting below) | same |
| Cart | ≤ 100 lines, ≤ 99 per line, ≤ 500 units | `400 cart_too_large` |
| Rule set | ≤ 2,000 rules, ≤ 1 MiB JSON, per-rule limits in §1 | publish rejected |

**What counts.** The deadline covers everything from candidate retrieval to the finished trace: retrieval, eligibility evaluation, incumbent construction, search, allocation and trace. Work units are deterministic (wall time is not): 1 per rule retrieved, 1 per eligibility-plan node evaluated, 1 per generation step and 1 per application vector generated, 1 per search node, 1 per unresolved rule scanned by the bound at a node (and at the end of the non-stackable stage), 1 per line scanned by a `pick` check, and per subgradient step 1 per non-stackable rule. Charging scans per rule keeps wall time per unit bounded on rule-dense carts: the highest observed cost on the Phase 2 corpora was 140 ns per unit on the reference machine (an observation, not a guarantee: other carts or hardware may cost more), so the 35 ms deadline stays an independent guard checked every 256 units. The work budget is saved with the quote, so replay reaches the same proof or the same error. Allocation and trace are linear in units and are not counted.

### Worst-case size and why the budget holds

Unpruned, *k* overlapping include/skip decisions cost 2^*k* leaves (20 → 1 M, 30 → 1 G), so the design never relies on the raw tree:

- **Indexing** reduces 500 rules to those whose selectors match the cart's lines; a 30-line restaurant cart typically touches a few categories, not all 500 rules.
- **Decomposition** turns one search over *k* = Σ*k_i* rules into independent searches of size *k_i*: cost Σ2^*k_i* instead of 2^*k*. Ten components of 3 rules cost 80 leaves, not 1 G.
- **Unit classes** (`opt.unitclass`, once enabled) make the branching factor depend on lines and slot quantities, not units: 30 lines × qty 5 is 30 classes, not 150 units. Until then, large-quantity carts branch per unit and show up as budget errors in the dense and adversarial corpora.
- **Exclusivity groups** cap how many rules of a group can be chosen together; tiers in one group cost |group| + 1 branches, not 2^|group|.
- **Publish limits** (§1) bound slots, quantities and repeats per rule; **simulation** rejects a rule set whose benchmark corpus exceeds the budget.
- What remains — many overlapping rules coupled by an order threshold over many lines — is exactly the adversarial corpus below. It is measured and its budget-error rate reported, not assumed away.

**Benchmark corpora** (fixed seeds in `harness/generator/pricing.go`): *representative* (`PricingRepresentative`, menu-like catalog, 500 rules, ≤ 30 lines); *dense overlap* (`PricingDense`, 500 rules, 10 matches/line, 4 orders); *adversarial* (`PricingAdversarial`, thresholds coupling all components, overlapping `pick` slots, max qty 8). Each reports p50/p95/p99, work units and budget-error rate.

ns per work unit is calibrated by benchmark so 200k units fit in 35 ms; budget errors are a metric with an alert. A rule set whose benchmark corpus exceeds the budget on representative carts fails **simulation** before publish ([api.md](api.md#control-plane)).

## 5. Money, allocation and trace

- Integer minor units (`int64`), basis points, 128-bit intermediates for every product; percentages round down.
- **Item savings** go to their target units (`bundle_price` savings spread over all the application's units by largest remainder weighted by unit price).
- **Order savings** are spread over the **remaining balances of lines**, then over units of each line, by largest remainder; ties go to the **last** line / unit. Allocations are subtracted before the next rule.
- Every unit stores `paid = price − Σ its discounts`. Refunds return the stored `paid` of specific units; current rules and rounding play no part.

**Invariants (checked on every quote in tests, and by the invariant checker over stored data):**

| # | Invariant |
|---|---|
| M1 | gross − total discount = total |
| M2 | Σ line discounts = total discount; Σ allocations of a rule = its actual saving |
| M3 | Σ unit `paid` = total |
| M4 | 0 ≤ unit discount ≤ unit price; no negative `paid` |
| M5 | Σ refunded ≤ Σ paid per order; each unit refunded at most once |
| M6 | no floating-point type in pricing or money code |

Worked: $10 across three $10 lines → **333, 333, 334**; returning the 334 line refunds **666**. Aptos greedy trap → **$34** (Y on both shirts); greedy gives $40.

**Trace** (canonical, hashed with SHA-256): rule-set, catalog, semantics and search versions, totals, applied rules with units and savings, per-unit allocations and `paid`, rejected rules with one reason each by precedence: `revoked` > `disabled` > `outside_window` > `branch_or_channel` > `facts_unavailable` > `limit_used` > `eligibility_false` > `no_matching_units` > `standalone_conflict` > `exclusive_with:<id>` > `unit_conflict:<id>` > `threshold_not_met` > `worse_total` > `tie_break` > `not_selected`. Reasons need evidence: `worse_total` only when the search established that the best valid alternative containing the rule costs more, `tie_break` only when it established an equal-price alternative that loses the tie. When the search pruned the rule's branches without that evidence, the reason is `not_selected`. Quote ID, timings and replica ID are outside the hash.

## 6. Verification

| Check | Evidence |
|---|---|
| Oracle | Independent brute force (no shared search code) on ≥ 10,000 seeded carts covering every primitive, pick mode, stacking pair, group, standalone and stage-3 case: same total and chosen rules as B&B; pruning on/off identical |
| Golden carts | 40 local carts incl. 8 greedy traps and every case in §3; official pack, if supplied, reported separately |
| Determinism | 1,000 runs and both replicas: identical totals and trace hashes |
| Money | `rapid` properties for M1–M5, incl. two 1¢ lines with two 1¢ discounts and overlapping refunds |
| Fuzz | parser and compiler never panic; never accept an invalid rule |
| Performance | benchmarks per stage (§ latency budget in DESIGN.md); representative and adversarial corpora; each speed-up measured on/off |

## 7. Worked derivations (from the rules above alone)

### 7.1 The greedy trap: $34

Cart: line 0 `shirt` (category `shirts`) 2 × 2000; line 1 `cap` 1 × 1000. Gross = 5000. Rules (templates in `schema/examples/aptos-templates.json`):
**X** (priority 10, non-stackable): qualifier slot `shirts` qty 2, target slot `cap` qty 1 `pick: cheapest`, 100 % off. **Y** (priority 5, non-stackable): target slot `shirts` qty 1, 40 % off, unlimited repeat.

1. Stage 1: both rules are available; both are candidates (X via `cap`/`shirts`, Y via `shirts`).
2. Applications. X needs 2 shirt units + 1 cap unit; saving = 1000 (cap free). Y applies per shirt unit; saving = ⌊2000 × 4000 / 10000⌋ = 800 per unit.
3. Compatibility (§2): X and Y are both non-stackable, so a shirt unit can be in at most one of their applications. X consumes **both** shirts as qualifiers, so X excludes every Y application.
4. Legal combinations and totals: ∅ → 5000; X → 5000 − 1000 = **4000**; Y×1 → 4200; Y×2 → 5000 − 1600 = **3400**; X + Y → illegal (unit conflict).
5. Minimum = **3400 = $34** (Y on both shirts, cap at full price). Trace: X rejected `worse_total`.
6. Greedy by priority takes X first (priority 10), which consumes both shirts, then cannot apply Y: **$40**. Branch-and-bound starts from greedy's 4000 as incumbent; the include-X subtree's best is 4000, the skip-X subtree reaches 3400, so 3400 wins.

### 7.2 Exact spread: 333 / 333 / 334

Order discount 1000 over three lines with remaining balances 1000, 1000, 1000 (sum 3000).

1. Exact shares: 1000 × 1000 / 3000 = 333.33… each. Floors: 333, 333, 333 (sum 999). Remainders (1000 × 1000 mod 3000) = 1000, 1000, 1000.
2. Leftover = 1000 − 999 = 1 minor unit; it goes to the largest remainder; all are equal, so the tie goes to the **last** line.
3. Result **333, 333, 334**; sum exactly 1000. Each line has one unit, so the unit split equals the line split.

### 7.3 Partial refund: 666

The line that carried 334 has stored unit `paid` = 1000 − 334 = **666**. Refunding that unit returns its stored `paid`, **666** minor units ($6.66) — not 1000, and not recomputed from current rules or rounding (§5). The order's remaining refundable amount is 667 + 667 = 1334, so M5 (Σ refunded ≤ Σ paid) holds.

## References

- Sandholm et al., *CABOB*, Management Science 2005 — branch-and-bound for set packing. [Paper](https://pubsonline.informs.org/doi/10.1287/mnsc.1040.0336)
- Composable conditions/effects in commercial engines: [Talon.One rules](https://docs.talon.one/docs/product/rules/overview), [commercetools cart discounts](https://docs.commercetools.com/api/projects/cartDiscounts), [Shopify discount combinations](https://help.shopify.com/en/manual/discounts/discount-combinations).
- PostgreSQL `LISTEN` before snapshot; `clock_timestamp()` vs `now()`: [PostgreSQL docs](https://www.postgresql.org/docs/16/functions-datetime.html).
- Largest remainder with ties to the last line, and the $34 example: Aptos P3 brief.

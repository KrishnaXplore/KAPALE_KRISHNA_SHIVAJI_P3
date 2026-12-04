# P3 — Assignment instructions and marking scheme

The Aptos brief for Problem 3, copied from the assignment. Where the source text we received was cut off, this is marked **[gap in source]**.

---

## 1. Problem statement

**PROBLEM ID: P3 | ALGORITHMS · VERSIONING · LOW LATENCY**
**Promotion and pricing engine with best-price stacking**

This builds on the restaurant case. A 50-branch chain with online ordering wants marketing to publish promotions without engineering releases. Customers complain that the till gives a worse price than the app. Auditors want to know why a given price was charged three months ago. You own the engine that prices every cart.

### Requirements

- Define rules in JSON:
  - percentage or fixed discount on an item or category
  - buy X, get Y (cheapest free)
  - bundle price
  - order-level spend threshold
  - Nth visit in a month
  - once per customer per 30 days
- Each cart unit can be used by only one non-stackable promotion. Promotions belong to exclusivity groups and have priorities.
- Return the lowest valid total, deterministically, with clear tie-breaks and a trace of rules applied or rejected and why.
- Version rule sets. Publishing a version is atomic across replicas. Every quote records its version. `GET /quotes/{id}/replay` reprices the cart under that version and must match.
- Spread order-level discounts across lines so a partial return refunds the correct amount. Line allocations must sum exactly to the discount.
- Enforce once-per-30-days customer limits even when two branches price the same customer in the same second.
- Target p95 under 50 ms for a 30-line cart, with 500 active rules, at 200 requests per second.

### The hard core

- Best-price stacking is a combinatorial search. Greedy gives wrong answers on adversarial carts. Choose pruning, dynamic programming, or branch-and-bound, and explain how it stays within the latency budget.
- Pricing must not block on the database. Index or compile rules so only relevant ones are evaluated.
- Quoting is read-only, but redeeming changes state. Where is a once-per-30-days claim reserved, and what happens if the order is abandoned?
- Spread discounts without losing a cent when, for example, 1,000 minor units are split across three lines.

---

## 2. Completion levels

| Level 1 · Pass bar | Level 2 · Strong | Level 3 · Exceptional (any one) |
|---|---|---|
| All rule types, with item-level use and exclusivity | Versioned rule sets with atomic publish and replay | Rule simulation: "what would last week's orders have cost under this draft?" |
| Correct on the 40-cart golden pack | Customer limits safe across replicas | Property-based tests for the exact-sum spread |
| Explanation trace | p95 under 50 ms at target load | |

---

## 3. Worked examples

*"Use these examples to check expected behaviour. The harness tests these cases and many more like them."*

| Scenario | Given / when | Expected result |
|---|---|---|
| **Greedy is wrong** | Cart: 2 shirts at $20 and 1 cap at $10 (total $50). Rule X: buy 2 shirts, get a cap free (save $10). Rule Y: 40% off shirts (save $8 per shirt). Each unit can be used by one promotion. | Best price is Rule Y on both shirts, cap at full price = **$34**. Greedy picks X first and gets $40, which is wrong. |
| **Exclusivity group** | Rules P (10% off) and Q (15% off) are in the same exclusivity group. Both match the cart. | Only one can apply. Choose the one that gives the lower total. Trace the other as rejected (for example, `exclusive_with Q`). |
| **Tie-break** | Two rule combinations give exactly the same total. | Choose the same combination every time (for example, higher priority, then lower rule ID). 1,000 runs produce identical traces. |
| **Exact spread** | An order-level discount of $10.00 is spread across three lines of $10.00 each. | Line discounts are **333, 333 and 334** minor units (largest remainder, ties to the last line). Their sum is exactly 1,000. |
| **Partial return** | Customer returns the line that carried 334 of the discount. | Refund = 1,000 − 334 = **666** minor units ($6.66), not $10.00. |
| **Version replay** | Quote Q-1 was priced under rule set v12 on 3 August. Marketing publishes v13 on 5 August. | `GET /quotes/Q-1/replay` uses v12 and returns the same total and trace as on 3 August. |
| **Once per 30 days** | One customer redeems an offer at branches 4 and 9 in the same second. | Exactly one redemption succeeds. Price the other order without the offer and explain why in the trace. |
| **Trace** | Any quote. | Return a trace showing applied rules, affected units, savings, rejected rules and reasons, and the rule-set version. Example below. |

```json
{"applied":[{"rule":"Y","units":["shirt#1","shirt#2"],"saving":1600}],
 "rejected":[{"rule":"X","reason":"worse_total"}],
 "version":12}
```

---

## 4. Definition of done

- [ ] All 40 golden carts give the expected total, including the eight where greedy is wrong.
- [ ] The same cart priced 1,000 times gives the same total and trace.
- [ ] The harness publishes a new version mid-load. No quote mixes rules from two versions, and replaying 200 old quotes gives matching totals.
- [ ] For every quote, line-level discount amounts add up exactly to the total discount, in integer minor units.
- [ ] For 200 concurrent redemptions of a once-per-30-days offer by one customer across two replicas, exactly one succeeds.
- [ ] The load script reports p95 under 50 ms. If not, show the profile and identify the fix.

---

## 5. Common rules (all problems)

- **Time:** choose one problem and complete it in 24 hours.
- **Tools:** you may hand-code or use any code-generation LLM.
- **Originality:** if the design or the code is copied, both participants are disqualified. This applies to whoever copied and whoever shared.
- **GitHub:** create the project in your own GitHub account and commit at least every 2 hours. Commit history is part of the evidence.
- **Language:** any language and framework may be used.
- **Infrastructure:** if you use Postgres, Redis, Kafka, RabbitMQ or similar, use the open-source Docker images.
- **Hosting:** the application can run on any cloud you are comfortable with, or on your local machine.
- **Harness:** build your own data generator, mock external services, load script and invariant checker. Keep them in a `harness/` folder, separate from the application code.
- **Own reasoning:** the design document must reflect your own reasoning.

The brief's own summary: *"Design the architecture, build it, deploy it, and prove it works. Each problem looks small on the surface; each hides a hard core problem that only good design solves."*

---

## 6. Deliverables

**[gap in source]:** the list we received starts at item 3. Items 1–2 are probably the GitHub repository and the zip submission; check the original PDF.

3. **Design document (1–2 pages):** component diagram, data model, consistency model, failure modes and how each is handled, and what was deliberately left out.
4. **Code with automated tests for the hard core** (concurrency, money, ordering), not only the happy path.
5. **Deployment:** `docker compose up` starts everything.
6. **README:** how to run it, known limits, and what you would do next with another week.

---

## 7. Submission

| Item | Value |
|---|---|
| Deadline | **5 December 2026, 10:00 AM** (from the HR email) |
| File name | `FullName_P3.zip` (example from the brief: `JoeDane_P1.zip`). For this project: **`KapaleKrishnaShivaji_P3.zip`** |
| Send to | **hr.india@aptos.com**, or share a Drive link |
| Also | Code on your own GitHub account, with commits at least every 2 hours |

---

## 8. How marks are given

### 8.1 Rubric (same for all four problems)

Each dimension is rated from **1 (weak) to 4 (strong)**.

| Dimension | Weight | Strong (4) | Weak (1) |
|---|---|---|---|
| **Architecture and design** | 25 | Names the hard core in the design doc before coding starts. Picks a consistency model on purpose and states its failure modes. The diagram matches what was built. | Generic layered diagram. The hard part appears for the first time during coding, or never. |
| **Correctness of the hard core** | 30 | Harness invariants pass under concurrency and chaos. Includes tests that try to break the design. | Works with one user. Fails or is not tested under load, retries or restarts. |
| **Code quality and tests** | 15 | Clear module boundaries, small surface area, tests aimed at risk, and no dead abstractions. | Framework boilerplate, one giant handler, or tests only for trivial paths. |
| **Trade-offs and scoping** | 15 | Cuts scope deliberately and explains what was cut and the risk that remains. Defends choices under pushback, or changes them for a stated reason. | Tries everything and finishes nothing, or cannot explain why a choice was made. |
| **[gap in source]** | 15 | The four weights above add up to 85, so one more 15-point dimension is probably missing from the text we received. Check the original PDF. | |

### 8.2 Score formula

```
Score = Σ (rating ÷ 4 × weight)          out of 100
```

Example: ratings of 3 (Architecture), 3 (Correctness), 3 (Code), 4 (Trade-offs) and 3 (missing dimension) give
`3/4×25 + 3/4×30 + 3/4×15 + 4/4×15 + 3/4×15 = 18.75 + 22.5 + 11.25 + 15 + 11.25 = 78.75`.

### 8.3 Pass condition

- **Pass:** a score of **60 or more**, **and** every Level 1 Definition of Done item met.
- A score above 60 with a Level 1 item missing is **not** a pass.

### 8.4 Automatic fail

An invariant broken in the **live harness run** fails the submission automatically. The brief's examples are oversell, money that does not add up, a lost event, and events delivered out of order for one key. The only exception is when **the candidate finds it and explains the cause before the panel does**.

For P3, the invariants that fall under this rule are:
- more than one redemption of a once-per-30-days offer (the P3 version of oversell)
- line allocations not summing exactly to the discount
- a lost cent on refund
- a quote that mixes two rule versions
- a replay that does not match

### 8.5 Bonus points

| Bonus | Points |
|---|---|
| Completing **Level 2** | up to **+5** |
| Any working **Level 3** item | up to **+5** |

The total is **capped at 100**.

### 8.6 What this means in practice

1. **Level 1 is mandatory.** Without all Level 1 items, no score passes.
2. **Correctness under chaos carries the most weight (30).** Invariants must hold with concurrency, retries and restarts, not only with a single user.
3. **The design must come first in git history.** The design doc should name the hard core before the code commits.
4. **The diagram must match the code.** Don't describe components that weren't built.
5. **Be ready to defend every choice.** Scope cuts and their remaining risk must be stated in the design and README.
6. **Run the invariant checker during the demo, and know its weak spots.** Anything you can't guarantee goes in known limits, so you explain it before the panel finds it.

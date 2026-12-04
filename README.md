# P3 · Promotion and Pricing Engine

## Problem Statement

### What to Build
- Apply **JSON promotion rules** to find the **lowest valid cart price**.
- Enforce **item-use** and **promotion exclusivity** constraints.
- **Explain** which rules won and each pricing decision.
- **Split discounts exactly** across cart lines (so line discounts always sum to the total discount).
- **Version the rules** atomically for **quote replay**.
- Enforce **once-per-30-days customer redemption** limits across replicas.

### What to Prove
- Pass **40 golden carts**, including **8 where greedy fails**.
- Show **deterministic quotes** and **exact discount totals**.
- Target **p95 under 50 ms** with **500 active rules** at **200 requests per second**.

---

## Evaluation Levels

| Level | Criteria |
| :--- | :--- |
| **Level 1 · Pass** | Support all rule types, enforce item-use and promotion exclusivity, pass all 40 golden carts, and explain each pricing decision. |
| **Level 2 · Strong** | Publish rule versions atomically and replay old quotes, enforce customer redemption limits across replicas, and reach p95 under 50 ms at the target load. |
| **Level 3 · Exceptional** | Simulate how draft rules would price past orders, or use property-based tests to prove line discounts always sum to the total discount. |

---

## Required Deliverables & Submission Guidelines
- **Design Document:** 1–2 page design document.
- **Automated Tests:** Automated tests covering the hardest behavior (golden carts, non-greedy optimization, exact line splitting, versioning/replay, cross-replica redemption limits, load).
- **Setup:** A `README.md` and a setup that starts with `docker compose up`.
- **Harness:** Put synthetic data generator, mocks, load script, and invariant checker in `harness/`.
- **Version Control:** Commit to your own GitHub repo at least every two hours.
- **Submission:**
  - **Deadline:** 05 December 2026, 10:00 AM
  - **Format:** `KAPALE_KRISHNA_SHIVAJI_P3.zip`
  - **Submit to:** [hr.india@aptos.com](mailto:hr.india@aptos.com) or share a Drive link.

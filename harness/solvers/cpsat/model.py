"""CP-SAT pricing model for the Phase 2 solver comparison (harness only).

Protocol: one JSON problem per stdin line, one JSON answer per stdout line.
The Go side (cpsat.go) does retrieval, stage 1, slot matching and the
support check; this file builds the integer model, solves it, applies the
ADR 0008 tie-break and decodes unit positions.

Model, all counts per cart line (a line's units are interchangeable until
rules split them into classes):

  non-stackable item rules (priced at gross):
    k_r applications, y_r <=> k_r >= 1, x[r,j,L] units of line L in slot j,
    sum_L x[r,j,L] = qty_j * k_r, per line sum x <= qty_L.
    kind "unit": percent/amount/unit price (and one-unit bundles): fixed
      per-unit saving per line, zero-saving lines removed on the Go side.
    kind "pair": a bundle of two qty-1 slots. Each slot's units are dealt
      to applications in unit order, so application a pairs the a-th unit
      of both slots; P[L0,L1] = |[c0(L0-1), c0(L0)) ∩ [c1(L1-1), c1(L1))|
      on the cumulative counts. Each pair's saving (sum - amount, must be
      > 0) and its largest-remainder split are constants.
    kind "bundle": any other bundle whose every application saves (Go
      side); saving = sum x*price - k*amount. Never shares a line with a
      stackable rule (its unit balances would depend on the split).
  pick slots (§3): along the slot's pool order of lines, using line b
    means every matching line before b is fully held by other rules or by
    this slot; two pick slots of one rule never share a line.
  stackable item rules (one qty-1 "any" slot, per-unit benefit): before
    the stackable stage every unit of line L is in a class with a known
    balance (free, held in a rule's slot, a pair with a given partner).
    cnt[L,c,S] counts the class's units to which exactly the stackable
    rules S apply (in tie order); balances and savings along S are
    constants, and S is allowed only if every rule in it saves > 0.
  stage 3: y_r => S_items in requires; groups at most one; standalone.
  order stage: in tie order a_o = y_o ? min(nominal_o(S), payable) : 0,
    y_o => a_o >= 1; percent nominal = floor(S*bp/10000) by two linear
    inequalities; a non-stackable order rule is the only order rule.

Objectives, in sequence (ADR 0008):
  1. minimize the total                          -> proven price if OPTIMAL
  2. fix it; chosen rules in tie order, includer first (chunks of 50 with
     power-of-two weights)
  3. key, rule by rule in level order (non-stackable, then stackable, each
     in tie order): minimize the count; then the smallest unit list,
     region by region in position order (see key_ns / key_st)
                                                 -> proven winner if all OPTIMAL
Positions (decode): non-stackable rules in tie order take the lowest free
positions of each line, pick slots first; free units are the highest.
Within a class, units are ordered by which stackable rules apply to them,
earlier rules first (descending membership in tie order).
"""

import json
import resource
import sys
import time

from ortools.sat.python import cp_model

CHUNK = 50
MAX_STACK_PER_LINE = 8


class Unsupported(Exception):
    pass


def allocate(total, w):
    """Largest remainder; equal remainders to the later index."""
    s = sum(w)
    out, rem = [], []
    for v in w:
        q, r = divmod(total * v, s)
        out.append(q)
        rem.append(r)
    idx = sorted(range(len(w)), key=lambda i: (-rem[i], -i))
    for i in range(total - sum(out)):
        out[idx[i]] += 1
    return out


def unit_saving(b, bal):
    t = b["type"]
    if t == "percent":
        return bal * b["bp"] // 10000
    if t == "amount":
        return min(b["amount"], bal)
    if t == "unit_price":
        return max(0, bal - b["amount"])
    raise ValueError(t)


class Model:
    def __init__(self, p):
        self.p = p
        self.t0 = time.perf_counter()
        self.deadline = self.t0 + p.get("time_limit", 10.0)
        self.workers = p.get("workers", 8)
        self.lines = p["lines"]
        self.nl = len(self.lines)
        self.start = [0] * self.nl
        for i in range(1, self.nl):
            self.start[i] = self.start[i - 1] + self.lines[i - 1]["qty"]
        items = p.get("items") or []
        for it in items:  # Go encodes empty slices as null
            it["save"] = it.get("save") or []
            it["after"] = it.get("after") or []
            for sl in it["slots"]:
                sl["lines"] = sl.get("lines") or []
                sl["order"] = sl.get("order") or []
            it["slot_order"] = [j for j, s in enumerate(it["slots"]) if s["pick"]] + \
                               [j for j, s in enumerate(it["slots"]) if not s["pick"]]
        self.ns = [it for it in items if not it["stackable"]]
        self.st = [it for it in items if it["stackable"]]
        self.orders = p.get("orders") or []
        self.m = cp_model.CpModel()
        self.stats = {"solves": 0, "solve_ms": 0.0, "workers": self.workers}

    # ---- model ---------------------------------------------------------------

    def build(self):
        m, lines = self.m, self.lines
        self.y, self.k, self.x = {}, {}, {}
        self.used_by = [[] for _ in range(self.nl)]
        self.pair = {}  # (r, L0, L1) -> var
        savings = []
        for it in self.ns + self.st:
            r = it["snap"]
            self.y[r] = m.NewBoolVar(f"y{r}")
            self.k[r] = m.NewIntVar(0, it["kmax"], f"k{r}")
            m.Add(self.k[r] >= 1).OnlyEnforceIf(self.y[r])
            m.Add(self.k[r] == 0).OnlyEnforceIf(self.y[r].Not())
        for it in self.ns:
            r = it["snap"]
            for j, sl in enumerate(it["slots"]):
                xs = {}
                for L in sl["lines"]:
                    v = m.NewIntVar(0, lines[L]["qty"], f"x{r}_{j}_{L}")
                    xs[L] = v
                    self.used_by[L].append((r, v))
                self.x[(r, j)] = xs
                m.Add(sum(xs.values()) == sl["qty"] * self.k[r])
            if it["kind"] == "unit":
                b = it["bslot"]
                for L, s in zip(it["slots"][b]["lines"], it["save"]):
                    savings.append(s * self.x[(r, b)][L])
            elif it["kind"] == "bundle":
                for j, sl in enumerate(it["slots"]):
                    for L in sl["lines"]:
                        savings.append(lines[L]["price"] * self.x[(r, j)][L])
                savings.append(-it["amount"] * self.k[r])
            else:  # pair
                savings.extend(self.build_pair(it))
        for L in range(self.nl):
            if self.used_by[L]:
                m.Add(sum(v for _, v in self.used_by[L]) <= lines[L]["qty"])
        self.build_picks()
        savings.extend(self.build_stack())

        S = m.NewIntVar(0, self.p["gross"], "S")
        m.Add(S == self.p["gross"] - sum(savings))
        for it in self.ns + self.st:
            if it.get("lo") is not None:
                m.Add(S >= it["lo"]).OnlyEnforceIf(self.y[it["snap"]])
                m.Add(S <= it["hi"]).OnlyEnforceIf(self.y[it["snap"]])
        self.total = self.build_orders(S)

        groups = {}
        everything = self.ns + self.st + self.orders
        for rule in everything:
            if rule["group"] >= 0:
                groups.setdefault(rule["group"], []).append(self.y[rule["snap"]])
        for g in groups.values():
            if len(g) > 1:
                m.AddAtMostOne(g)
        for rule in everything:
            if rule["standalone"]:
                rest = [v for s, v in self.y.items() if s != rule["snap"]]
                if rest:
                    m.Add(sum(rest) == 0).OnlyEnforceIf(self.y[rule["snap"]])

    def build_pair(self, it):
        """Bundle of two qty-1 slots: pair counts from cumulative counts."""
        m, lines, r = self.m, self.lines, it["snap"]
        cum = []
        for j in (0, 1):
            ls = sorted(it["slots"][j]["lines"])
            c, prev, acc = {}, {}, 0
            for L in ls:
                v = m.NewIntVar(0, it["kmax"], "")
                m.Add(v == acc + self.x[(r, j)][L])
                prev[L], c[L] = acc, v
                acc = v
            cum.append((c, prev))
        terms = []
        (c0, p0), (c1, p1) = cum
        order = it["slot_order"]
        for L0 in c0:
            for L1 in c1:
                hi = m.NewIntVar(0, it["kmax"], "")
                m.AddMinEquality(hi, [c0[L0], c1[L1]])
                lo = m.NewIntVar(0, it["kmax"], "")
                m.AddMaxEquality(lo, [p0[L0], p1[L1]])
                d = m.NewIntVar(-it["kmax"], it["kmax"], "")
                m.Add(d == hi - lo)
                P = m.NewIntVar(0, it["kmax"], "")
                m.AddMaxEquality(P, [0, d])
                self.pair[(r, L0, L1)] = P
                s = lines[L0]["price"] + lines[L1]["price"] - it["amount"]
                if s <= 0:
                    m.Add(P == 0)
                else:
                    terms.append(s * P)
        return terms

    def pair_after(self, it, L0, L1):
        """Balances (slot 0 unit, slot 1 unit) after one application."""
        p0, p1 = self.lines[L0]["price"], self.lines[L1]["price"]
        s = p0 + p1 - it["amount"]
        # unit order: lower line first; in one line the slot decoded first
        first0 = L0 < L1 or (L0 == L1 and it["slot_order"].index(0) < it["slot_order"].index(1))
        if first0:
            a0, a1 = allocate(s, [p0, p1])
        else:
            a1, a0 = allocate(s, [p1, p0])
        return p0 - a0, p1 - a1

    def build_picks(self):
        m = self.m
        for it in self.ns:
            r = it["snap"]
            picks = [j for j, sl in enumerate(it["slots"]) if sl["pick"]]
            ts = {}
            for j in picks:
                order = it["slots"][j]["order"]
                xs = self.x[(r, j)]
                t = {}
                for L in order:
                    t[L] = m.NewBoolVar("")
                    m.Add(xs[L] >= 1).OnlyEnforceIf(t[L])
                    m.Add(xs[L] == 0).OnlyEnforceIf(t[L].Not())
                need_next = None
                for i in range(len(order) - 2, -1, -1):
                    L = order[i]
                    need = m.NewBoolVar("")
                    m.AddImplication(t[order[i + 1]], need)
                    if need_next is not None:
                        m.AddImplication(need_next, need)
                    others = [v for rr, v in self.used_by[L] if rr != r]
                    m.Add(sum(others) + xs[L] == self.lines[L]["qty"]).OnlyEnforceIf(need)
                    need_next = need
                ts[j] = t
            for a in range(len(picks)):
                for b in range(a + 1, len(picks)):
                    for L in set(ts[picks[a]]) & set(ts[picks[b]]):
                        m.AddBoolOr([ts[picks[a]][L].Not(), ts[picks[b]][L].Not()])

    def classes(self, L):
        """Balance classes of line L before the stackable stage, as
        (class id, count expression, balance). Class ids are stable keys
        the decoder reproduces."""
        price = self.lines[L]["price"]
        out = []
        held = []
        for it in self.ns:
            r = it["snap"]
            for j, sl in enumerate(it["slots"]):
                if L not in self.x[(r, j)]:
                    continue
                v = self.x[(r, j)][L]
                held.append(v)
                if it["kind"] == "pair":
                    other = 1 - j
                    for L2 in it["slots"][other]["lines"]:
                        key = (r, L, L2) if j == 0 else (r, L2, L)
                        bal = self.pair_after(it, *key[1:])[j]
                        out.append((("pair", r, j, L2), self.pair[key], bal))
                elif it["kind"] == "unit" and j == it["bslot"]:
                    i = it["slots"][j]["lines"].index(L)
                    out.append((("slot", r, j), v, it["after"][i]))
                elif it["kind"] == "bundle":
                    raise Unsupported("bundle shares a line with a stackable rule")
                else:
                    out.append((("slot", r, j), v, price))
        out.append((("free",), self.lines[L]["qty"] - sum(held), price))
        return out

    def build_stack(self):
        m = self.m
        self.cnt = {}       # (L, cid) -> {S(tuple of snaps): var}
        self.cls = {}       # L -> [(cid, bal)]
        self.st_rules = {}  # L -> [snap] in tie order
        terms = []
        if not self.st:
            return terms
        by_snap = {it["snap"]: it for it in self.st}
        uses = {it["snap"]: [] for it in self.st}
        for L in range(self.nl):
            E = [it["snap"] for it in self.st if L in it["slots"][0]["lines"]]
            if not E:
                continue
            if len(E) > MAX_STACK_PER_LINE:
                raise Unsupported(f"{len(E)} stackable rules on one line")
            self.st_rules[L] = E
            self.cls[L] = []
            for cid, count, bal in self.classes(L):
                self.cls[L].append((cid, bal))
                vs = {}
                for mask in range(1 << len(E)):
                    S = tuple(E[i] for i in range(len(E)) if mask >> i & 1)
                    b, save, ok = bal, 0, True
                    for e in S:
                        d = unit_saving(by_snap[e]["benefit"], b)
                        if d <= 0:
                            ok = False
                            break
                        b -= d
                        save += d
                    if not ok:
                        continue
                    v = m.NewIntVar(0, self.lines[L]["qty"], "")
                    vs[S] = v
                    for e in S:
                        uses[e].append(v)
                    if save:
                        terms.append(save * v)
                m.Add(sum(vs.values()) == count)
                self.cnt[(L, cid)] = vs
        for e, vs in uses.items():
            m.Add(self.k[e] == sum(vs))
        return terms

    def build_orders(self, S):
        m, gross = self.m, self.p["gross"]
        payable = S
        for o in self.orders:
            r = o["snap"]
            self.y[r] = m.NewBoolVar(f"y{r}")
            if o.get("lo") is not None:
                m.Add(S >= o["lo"]).OnlyEnforceIf(self.y[r])
                m.Add(S <= o["hi"]).OnlyEnforceIf(self.y[r])
            if o.get("bp") is not None:
                nom = m.NewIntVar(0, gross, "")
                m.Add(10000 * nom <= o["bp"] * S)
                m.Add(o["bp"] * S <= 10000 * nom + 9999)
            else:
                nom = o["amount"]
            mn = m.NewIntVar(0, gross, "")
            m.AddMinEquality(mn, [nom, payable])
            a = m.NewIntVar(0, gross, "")
            m.Add(a == mn).OnlyEnforceIf(self.y[r])
            m.Add(a == 0).OnlyEnforceIf(self.y[r].Not())
            m.Add(mn >= 1).OnlyEnforceIf(self.y[r])
            nxt = m.NewIntVar(0, gross, "")
            m.Add(nxt == payable - a)
            payable = nxt
        for o in self.orders:
            if not o["stackable"]:
                rest = [self.y[q["snap"]] for q in self.orders if q["snap"] != o["snap"]]
                if rest:
                    m.Add(sum(rest) == 0).OnlyEnforceIf(self.y[o["snap"]])
        return payable

    # ---- solving ---------------------------------------------------------------

    def setup_solver(self):
        self.proto = self.m.Proto()
        self.solver = cp_model.CpSolver()
        self.solver.parameters.num_workers = self.workers
        self.solver.parameters.random_seed = 0

    def run(self, objective, maximize=False):
        """One proven-optimal solve, or None (deadline, or not proven)."""
        m, solver = self.m, self.solver
        left = self.deadline - time.perf_counter()
        if left <= 0:
            return None
        solver.parameters.max_time_in_seconds = left
        if maximize:
            m.Maximize(objective)
        else:
            m.Minimize(objective)
        s0 = time.perf_counter()
        st = solver.Solve(m)
        self.stats["solve_ms"] += (time.perf_counter() - s0) * 1e3
        self.stats["solves"] += 1
        if st not in (cp_model.OPTIMAL, cp_model.FEASIBLE):
            return None
        m.ClearHints()
        hint = m.Proto().solution_hint
        for i in range(len(m.Proto().variables)):
            hint.vars.append(i)
            hint.values.append(solver.Value(m.GetIntVarFromProtoIndex(i)))
        return st == cp_model.OPTIMAL, int(round(solver.ObjectiveValue()))

    def val(self, v):
        return self.solver.Value(v)

    def fix_best(self, expr, maximize=False):
        res = self.run(expr, maximize)
        if res is None or not res[0]:
            raise TimeoutError
        self.m.Add(expr == res[1])
        return res[1]

    def key_ns(self, it):
        """Smallest count, then per slot in pattern order the smallest unit
        list: for each line ascending, use it if possible, at the lowest
        offset (own slots decoded earlier on that line), as much as
        possible."""
        r, m = it["snap"], self.m
        self.fix_best(self.k[r])
        order = it["slot_order"]
        for j in range(len(it["slots"])):
            earlier = order[:order.index(j)]
            for L in sorted(it["slots"][j]["lines"]):
                v = self.x[(r, j)][L]
                b = m.NewBoolVar("")
                m.Add(v >= 1).OnlyEnforceIf(b)
                if not self.fix_best(b, maximize=True):
                    m.Add(v == 0)
                    continue
                m.Add(v >= 1)
                off = [self.x[(r, e)][L] for e in earlier if L in self.x[(r, e)]]
                if off:
                    self.fix_best(sum(off))
                self.fix_best(v, maximize=True)

    def decode_ns(self):
        """Positions of the chosen non-stackable rules; per line the class
        of every unit in position order."""
        nxt = list(self.start)
        slots = {}
        unit_cls = {}
        for it in self.ns:
            r = it["snap"]
            if not self.val(self.y[r]):
                continue
            ss = [[] for _ in it["slots"]]
            for j in it["slot_order"]:
                for L in sorted(it["slots"][j]["lines"]):
                    n = self.val(self.x[(r, j)][L])
                    ss[j].extend(range(nxt[L], nxt[L] + n))
                    nxt[L] += n
            for j, units in enumerate(ss):
                units.sort()
                for u in units:
                    unit_cls[u] = ("slot", r, j)
            if it["kind"] == "pair":
                for a, (u0, u1) in enumerate(zip(ss[0], ss[1])):
                    unit_cls[u0] = ("pair", r, 0, self.line_of(u1))
                    unit_cls[u1] = ("pair", r, 1, self.line_of(u0))
            slots[r] = ss
        return slots, unit_cls

    def line_of(self, u):
        L = 0
        while L + 1 < self.nl and self.start[L + 1] <= u:
            L += 1
        return L

    def blocks(self, L, unit_cls):
        """Class ids of line L in position order (each class contiguous)."""
        out = []
        for u in range(self.start[L], self.start[L] + self.lines[L]["qty"]):
            c = unit_cls.get(u, ("free",))
            if not out or out[-1] != c:
                out.append(c)
        return out

    def key_st(self, it, chosen_st, unit_cls):
        """Smallest count, then the smallest unit list: per line ascending,
        per class block in position order, per region of units sharing the
        earlier chosen stackable rules (in decode order), as many units as
        possible."""
        e = it["snap"]
        self.fix_best(self.k[e])
        earlier = [s for s in chosen_st if s < e]
        for L in sorted(it["slots"][0]["lines"]):
            if L not in self.st_rules:
                continue
            for cid in self.blocks(L, unit_cls):
                vs = self.cnt[(L, cid)]
                pats = sorted({tuple(s in S for s in earlier) for S in vs}, reverse=True)
                for pat in pats:
                    region = [v for S, v in vs.items() if tuple(s in S for s in earlier) == pat]
                    if not sum(self.val(v) for v in region):
                        continue
                    mine = [v for S, v in vs.items() if e in S and tuple(s in S for s in earlier) == pat]
                    if mine:
                        self.fix_best(sum(mine), maximize=True)

    def decode_st(self, chosen_st, unit_cls):
        units = {e: [] for e in chosen_st}
        for L, E in self.st_rules.items():
            for cid in self.blocks(L, unit_cls):
                us = [u for u in range(self.start[L], self.start[L] + self.lines[L]["qty"]) if unit_cls.get(u, ("free",)) == cid]
                vs = self.cnt[(L, cid)]
                order = sorted(vs, key=lambda S: tuple(s in S for s in chosen_st), reverse=True)
                i = 0
                for S in order:
                    n = self.val(vs[S])
                    for u in us[i:i + n]:
                        for s in S:
                            units[s].append(u)
                    i += n
        return {e: [sorted(us)] for e, us in units.items()}

    def solve(self):
        out = self.stats
        try:
            self.build()
        except Unsupported as u:
            out["status"] = "unsupported"
            out["error"] = str(u)
            return out
        self.setup_solver()
        out["vars"] = len(self.proto.variables)
        out["constraints"] = len(self.proto.constraints)
        out["build_ms"] = (time.perf_counter() - self.t0) * 1e3
        res = self.run(self.total)
        out["price_ms"] = (time.perf_counter() - self.t0) * 1e3  # build + first solve
        if res is None:
            out["status"] = "no_solution"
            return out
        out["total"], out["price_proven"], out["winner_proven"] = res[1], res[0], False
        if not res[0]:
            out["status"] = "price_not_proven"
            return out
        try:
            self.m.Add(self.total == res[1])
            snaps = sorted(self.y)
            for c in range(0, len(snaps), CHUNK):
                part = snaps[c:c + CHUNK]
                n = len(part)
                self.fix_best(sum((1 << (n - 1 - i)) * self.y[s] for i, s in enumerate(part)), maximize=True)
            # fix_best leaves the chunk's optimum as a constraint; the values
            # are then forced, but pin them explicitly for the later steps
            for s in snaps:
                self.m.Add(self.y[s] == self.val(self.y[s]))
            chosen = [s for s in snaps if self.val(self.y[s])]
            for it in self.ns:
                if self.val(self.y[it["snap"]]):
                    self.key_ns(it)
            slots, unit_cls = self.decode_ns()
            chosen_st = [it["snap"] for it in self.st if self.val(self.y[it["snap"]])]
            for it in self.st:
                if it["snap"] in chosen_st:
                    self.key_st(it, chosen_st, unit_cls)
            # final values: decode once more from the last solution
            slots, unit_cls = self.decode_ns()
            slots.update(self.decode_st(chosen_st, unit_cls))
        except TimeoutError:
            out["status"] = "tie_break_incomplete"
            return out
        out["status"] = "ok"
        out["winner_proven"] = True
        out["applied"] = [
            {"snap": s, "count": self.val(self.k[s]) if s in self.k else 1, "slots": slots.get(s)}
            for s in chosen
        ]
        return out


def main():
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            ans = Model(json.loads(line)).solve()
        except Exception as e:  # report, keep serving
            ans = {"status": "error", "error": repr(e)}
        # ru_maxrss is bytes on macOS, KiB on Linux
        rss = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
        ans["peak_rss_bytes"] = rss if sys.platform == "darwin" else rss * 1024
        sys.stdout.write(json.dumps(ans) + "\n")
        sys.stdout.flush()


if __name__ == "__main__":
    main()

// Package checkout redeems quotes and refunds orders (docs/database.md
// §2–§4, Phase 5). Checkout is authoritative: under the customer lock it
// reprices the quote with facts read from PostgreSQL and the current
// revocations, and commits an order only if the customer still pays exactly
// the quoted amounts.
//
// Lock order, always: operations row → customers row → quotes row →
// revocation lock (shared) → orders row.
package checkout

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
)

// Principal is the authenticated caller (the gateway authenticates it and
// the replica verifies its signature). ID is the stable identity
// (svc:<service> or user:<sub>); Scope is the caller scope its quotes were
// created under. RefundAny and RefundBranch carry the refund.any and
// refund.branch roles (docs/security.md §4).
type Principal struct {
	ID, Scope    string
	RefundAny    bool
	RefundBranch string // refund.branch: the branch whose orders it may refund
}

// mayRefund: the redeeming principal, refund.any, or refund.branch for the
// order's branch.
func (p Principal) mayRefund(owner, branch string) bool {
	return owner == p.ID || p.RefundAny || (p.RefundBranch != "" && p.RefundBranch == branch)
}

// Errors returned without storing a response (nothing is committed).
var (
	ErrForbidden    = errors.New("checkout: forbidden")              // 403
	ErrNotFound     = errors.New("checkout: not found")              // 404
	ErrInvalidUnits = errors.New("checkout: invalid units")          // 400
	ErrRetryLater   = postgres.ErrRetryLater                         // 503 retry_later
	ErrKeyReused    = errors.New("checkout: idempotency_key_reused") // 422
)

// Response is what an operation returns; it is stored on the operation row
// and returned byte for byte to matching retries.
type Response struct {
	Status int         `json:"status"`           // 200 or 409
	Code   string      `json:"code,omitempty"`   // price_changed, quote_expired, quote_already_redeemed, unit_already_refunded
	Reason string      `json:"reason,omitempty"` // price_changed: limit_used, revoked, facts_unavailable, eligibility_changed
	Order  *OrderView  `json:"order,omitempty"`
	Quote  *QuoteView  `json:"quote,omitempty"` // revised (price_changed) or fresh (quote_expired)
	Refund *RefundView `json:"refund,omitempty"`
	Units  [][2]int    `json:"units,omitempty"` // unit_already_refunded: the refunded units
}

// OrderView is an order in a response.
type OrderView struct {
	OrderID string     `json:"order_id"`
	QuoteID string     `json:"quote_id"`
	Total   int64      `json:"total"`
	Units   []UnitPaid `json:"units"`
}

// UnitPaid is one unit's stored paid amount.
type UnitPaid struct {
	Line int   `json:"line"`
	Unit int   `json:"unit"`
	Paid int64 `json:"paid"`
}

// QuoteView is a revised or fresh quote in a response.
type QuoteView struct {
	QuoteID        string    `json:"quote_id"`
	Total          int64     `json:"total"`
	RuleVersion    int64     `json:"rule_version"`
	CatalogVersion int64     `json:"catalog_version"`
	RedeemBy       time.Time `json:"redeem_by"`
	TraceHash      string    `json:"trace_hash"`
}

// RefundView is a refund in a response.
type RefundView struct {
	RefundID string     `json:"refund_id"`
	OrderID  string     `json:"order_id"`
	Amount   int64      `json:"amount"`
	Units    []UnitPaid `json:"units"`
}

// Result is a response with how it was produced.
type Result struct {
	Response Response
	Raw      []byte // the stored response bytes
	Replayed bool   // a stored response returned for a matching retry
	Timing   Timing
}

// Timing splits a checkout transaction.
type Timing struct {
	GateWait       time.Duration // in-process wait for the customer's turn (no connection held)
	PoolWait       time.Duration // waiting for a pooled connection
	Operation      time.Duration // operation row insert and lock
	CustomerInsert time.Duration // INSERT customers … ON CONFLICT DO NOTHING
	CustomerLock   time.Duration // SELECT … FOR UPDATE on the customer row (waits behind other checkouts)
	QuoteLock      time.Duration
	RevocationWait time.Duration // shared revocation lock
	Pricing        time.Duration // facts read + repricing
	Write          time.Duration // writes through commit
	Total          time.Duration // transaction start through commit
}

// Service runs checkouts.
type Service struct {
	DB     *postgres.DB
	Quotes *quotes.Service // version store and quote builder
	// Deadline bounds repricing under the customer lock (default 35 ms).
	Deadline time.Duration
	// GateWait bounds the in-process wait for a customer's turn (default
	// 2 s, like lock_timeout).
	GateWait time.Duration

	gate gate
}

const defaultDeadline = 35 * time.Millisecond

// internalScope is the caller scope of checkout's revised and fresh quotes.
const internalScope = quotes.InternalScopePrefix + "checkout"

// RedeemRequest redeems a quote for a customer ("" for anonymous quotes).
type RedeemRequest struct{ QuoteID, CustomerID string }

// Redeem runs the redeem transaction (docs/database.md §3).
func (s *Service) Redeem(ctx context.Context, p Principal, key string, req RedeemRequest) (*Result, error) {
	owner, err := s.DB.QuoteOwner(ctx, req.QuoteID)
	if errors.Is(err, postgres.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if owner.Scope != p.Scope || owner.CustomerID != req.CustomerID {
		return nil, ErrForbidden
	}
	op := postgres.Op{PrincipalID: p.ID, Scope: "redeem", Key: key, Fingerprint: fingerprint("redeem", req.QuoteID, req.CustomerID)}
	var gateWait time.Duration
	if req.CustomerID != "" {
		release, w, err := s.gate.enter(ctx, req.CustomerID, cmp(s.GateWait, defaultGateWait))
		if err != nil {
			return nil, err
		}
		defer release()
		gateWait = w
	}
	start := time.Now()
	tx, stored, err := s.DB.BeginOperation(ctx, op)
	if res, done, err := s.stored(stored, err); done {
		return res, err
	}
	r := &Result{Timing: Timing{GateWait: gateWait, PoolWait: tx.PoolWait, Operation: tx.OpWait}}
	resp, err := s.redeem(ctx, tx, p, op, req, &r.Timing)
	if err != nil {
		tx.Rollback(ctx)
		return nil, classify(err)
	}
	if err := s.finish(ctx, tx, r, resp, start); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *Service) stored(stored []byte, err error) (*Result, bool, error) {
	switch {
	case errors.Is(err, postgres.ErrOperationReused):
		return nil, true, ErrKeyReused
	case err != nil:
		return nil, true, classify(err)
	case stored != nil:
		r := &Result{Raw: stored, Replayed: true}
		if err := json.Unmarshal(stored, &r.Response); err != nil {
			return nil, true, err
		}
		return r, true, nil
	}
	return nil, false, nil
}

func (s *Service) finish(ctx context.Context, tx *postgres.OpTx, r *Result, resp Response, start time.Time) error {
	raw, err := json.Marshal(resp)
	if err != nil {
		tx.Rollback(ctx)
		return err
	}
	w := time.Now()
	if err := tx.Finish(ctx, raw); err != nil {
		return classify(err)
	}
	r.Timing.Write += time.Since(w)
	r.Timing.Total = time.Since(start) - r.Timing.PoolWait
	r.Response, r.Raw = resp, raw
	return nil
}

func classify(err error) error {
	err = postgres.Classify(err)
	if errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

func (s *Service) redeem(ctx context.Context, tx *postgres.OpTx, p Principal, op postgres.Op, req RedeemRequest, tm *Timing) (Response, error) {
	var cust postgres.Customer
	if req.CustomerID != "" {
		t0 := time.Now()
		if err := tx.InsertCustomer(ctx, req.CustomerID); err != nil {
			return Response{}, err
		}
		t1 := time.Now()
		tm.CustomerInsert = t1.Sub(t0)
		var err error
		if cust, err = tx.LockCustomer(ctx, req.CustomerID); err != nil {
			return Response{}, err
		}
		tm.CustomerLock = time.Since(t1)
	}
	t0 := time.Now()
	q, err := tx.LockQuote(ctx, req.QuoteID)
	if err != nil {
		return Response{}, err
	}
	tm.QuoteLock = time.Since(t0)
	if q.Status == "redeemed" {
		o, err := tx.OrderForQuote(ctx, q.QuoteID)
		if err != nil {
			return Response{}, err
		}
		if o.PrincipalID != p.ID {
			return Response{Status: 409, Code: "quote_already_redeemed"}, nil
		}
		return Response{Status: 200, Order: orderView(o)}, nil
	}
	now, err := tx.Now(ctx)
	if err != nil {
		return Response{}, err
	}
	revoked, wait, err := tx.LockRevocationsShared(ctx)
	if err != nil {
		return Response{}, err
	}
	tm.RevocationWait = wait

	inputs := func(month time.Time) (quotes.Inputs, error) {
		in := quotes.Inputs{Revoked: revoked}
		if req.CustomerID == "" {
			return in, nil
		}
		f, err := tx.ReadFacts(ctx, req.CustomerID, cust, month, now)
		if err != nil {
			return in, err
		}
		in.Facts = &rules.CustomerFacts{VisitsThisMonth: f.Visits[month], Segments: f.Segments, Redemptions: f.Claims}
		in.FactsRevision = f.Revision
		return in, nil
	}
	qs := *s.Quotes
	qs.Deadline = cmp(s.Deadline, defaultDeadline)
	st := quotes.Stamp{CallerScope: internalScope, RequestID: operationID(op), EvaluatedAt: now}

	pstart := time.Now()
	if !now.Before(q.RedeemBy) { // expired: a fresh quote at the active versions
		a := s.Quotes.Store.Active()
		if a == nil {
			return Response{}, quotes.ErrVersionUnavailable
		}
		skus, err := quotes.SKULines(q)
		if err != nil {
			return Response{}, err
		}
		st.RuleVersion, st.CatalogVersion = a.RuleVersion, a.CatalogVersion
		st.SemanticsVersion, st.SearchVersion, st.WorkBudget = pricing.SemanticsV1, pricing.DefaultSearchVersion, pricing.DefaultWorkBudget
		d, err := qs.Draft(ctx, st, quotes.Request{Branch: q.Branch, Channel: q.Channel, CustomerID: q.CustomerID, Lines: skus}, inputs)
		tm.Pricing = time.Since(pstart)
		if err != nil {
			return Response{}, err
		}
		w := time.Now()
		if err := tx.InsertQuote(ctx, d.Row); err != nil {
			return Response{}, err
		}
		tm.Write = time.Since(w)
		return Response{Status: 409, Code: "quote_expired", Quote: quoteView(d.Row)}, nil
	}

	d, err := qs.Reprice(ctx, q, st, inputs)
	tm.Pricing = time.Since(pstart)
	if err != nil {
		return Response{}, err
	}
	w := time.Now()
	defer func() { tm.Write += time.Since(w) }()
	if !samePrice(q, d.Row) {
		if err := tx.InsertQuote(ctx, d.Row); err != nil {
			return Response{}, err
		}
		return Response{Status: 409, Code: "price_changed", Reason: changeReason(q, d.Result), Quote: quoteView(d.Row)}, nil
	}

	snap, err := s.Quotes.Store.Rules(ctx, q.RuleVersion)
	if err != nil {
		return Response{}, err
	}
	cat, err := s.Quotes.Store.Catalog(ctx, q.CatalogVersion)
	if err != nil {
		return Response{}, err
	}
	units, err := quoteUnits(q)
	if err != nil {
		return Response{}, err
	}
	o := postgres.Order{OrderID: newID("o_", now), QuoteID: q.QuoteID, CustomerID: q.CustomerID, PrincipalID: p.ID,
		Total: q.Total, RedeemedAt: now, Units: units}
	if _, err := tx.Redeem(ctx, postgres.Redemption{Order: o, Claims: Claims(snap, d.Result.Applied), BusinessMonth: quotes.BusinessMonth(now, cat.Location())}); err != nil {
		return Response{}, err
	}
	return Response{Status: 200, Order: orderView(&o)}, nil
}

// Claims are the customer-limit claims of a winning combination: at most
// one per limit_key, however many times its rules applied or how many
// rules share the key (docs/ALGORITHM.md §5). The claim names the smallest
// rule ID applied under the key. Sorted by limit_key.
func Claims(snap *rules.Snapshot, applied []pricing.AppliedRule) []postgres.Claim {
	byKey := map[string]string{}
	for _, a := range applied {
		i, ok := snap.Lookup(a.RuleID)
		if !ok {
			continue
		}
		r := snap.Rule(i)
		if r.Policy.Limit == nil {
			continue
		}
		if cur, ok := byKey[r.LimitKey]; !ok || a.RuleID < cur {
			byKey[r.LimitKey] = a.RuleID
		}
	}
	out := make([]postgres.Claim, 0, len(byKey))
	for k, id := range byKey {
		out = append(out, postgres.Claim{LimitKey: k, RuleID: id})
	}
	slices.SortFunc(out, func(a, b postgres.Claim) int {
		if a.LimitKey < b.LimitKey {
			return -1
		}
		if a.LimitKey > b.LimitKey {
			return 1
		}
		return 0
	})
	return out
}

// samePrice: what the customer pays is unchanged — total, applied rules
// with counts, per-unit allocations. The trace is not compared: it carries
// the evaluation time.
func samePrice(q, r *postgres.QuoteRow) bool {
	return q.Total == r.Total && sameJSON(q.Applied, r.Applied) && sameJSON(q.Allocations, r.Allocations)
}

// sameJSON compares JSON values, not bytes: jsonb reorders object keys and
// changes spacing. Amounts stay exact (|x| ≤ 10¹⁰ < 2⁵³).
func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	cx, _ := json.Marshal(x)
	cy, _ := json.Marshal(y)
	return bytes.Equal(cx, cy)
}

// changeReason names why a quote's price changed: the strongest stage-1
// reason among the rules it applied that no longer apply.
func changeReason(q *postgres.QuoteRow, res *pricing.Result) string {
	var was []quotes.AppliedCount
	json.Unmarshal(q.Applied, &was) //nolint:errcheck // written by EncodeApplied
	now := map[string]bool{}
	for _, a := range res.Applied {
		now[a.RuleID] = true
	}
	reasons := map[string]string{}
	for _, r := range res.Rejected {
		reasons[r.RuleID] = r.Reason
	}
	best := ""
	rank := map[string]int{"revoked": 0, "limit_used": 1, "facts_unavailable": 2, "eligibility_changed": 3}
	for _, a := range was {
		if now[a.RuleID] {
			continue
		}
		r := reasons[a.RuleID]
		if _, ok := rank[r]; !ok {
			r = "eligibility_changed"
		}
		if best == "" || rank[r] < rank[best] {
			best = r
		}
	}
	if best == "" {
		best = "eligibility_changed"
	}
	return best
}

func quoteUnits(q *postgres.QuoteRow) ([]postgres.OrderUnit, error) {
	var saved []struct {
		Line int   `json:"line"`
		Unit int   `json:"unit"`
		Paid int64 `json:"paid"`
	}
	if err := json.Unmarshal(q.Allocations, &saved); err != nil {
		return nil, err
	}
	out := make([]postgres.OrderUnit, len(saved))
	for i, u := range saved {
		out[i] = postgres.OrderUnit{Line: u.Line, Unit: u.Unit, Paid: u.Paid}
	}
	return out, nil
}

func orderView(o *postgres.Order) *OrderView {
	v := &OrderView{OrderID: o.OrderID, QuoteID: o.QuoteID, Total: o.Total, Units: make([]UnitPaid, len(o.Units))}
	for i, u := range o.Units {
		v.Units[i] = UnitPaid{u.Line, u.Unit, u.Paid}
	}
	return v
}

func quoteView(q *postgres.QuoteRow) *QuoteView {
	return &QuoteView{QuoteID: q.QuoteID, Total: q.Total, RuleVersion: q.RuleVersion, CatalogVersion: q.CatalogVersion, RedeemBy: q.RedeemBy, TraceHash: q.TraceHash}
}

// RefundRequest refunds units of an order.
type RefundRequest struct {
	OrderID string
	Units   [][2]int // (line, unit)
}

// Refund runs the refund transaction (docs/database.md §4): all or
// nothing. If any requested unit is already refunded, nothing is refunded
// and the response is 409 unit_already_refunded naming those units.
func (s *Service) Refund(ctx context.Context, p Principal, key string, req RefundRequest) (*Result, error) {
	owner, branch, err := s.DB.OrderPrincipal(ctx, req.OrderID)
	if errors.Is(err, postgres.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !p.mayRefund(owner, branch) {
		return nil, ErrForbidden
	}
	units := slices.Clone(req.Units)
	slices.SortFunc(units, func(a, b [2]int) int {
		if a[0] != b[0] {
			return a[0] - b[0]
		}
		return a[1] - b[1]
	})
	parts := []string{"refund", req.OrderID}
	for _, u := range units {
		parts = append(parts, fmt.Sprintf("%d#%d", u[0], u[1]))
	}
	op := postgres.Op{PrincipalID: p.ID, Scope: "refund", Key: key, Fingerprint: fingerprint(parts...)}
	start := time.Now()
	tx, stored, err := s.DB.BeginOperation(ctx, op)
	if res, done, err := s.stored(stored, err); done {
		return res, err
	}
	r := &Result{Timing: Timing{PoolWait: tx.PoolWait, Operation: tx.OpWait}}
	resp, err := s.refund(ctx, tx, p, req.OrderID, units)
	if err != nil {
		tx.Rollback(ctx)
		return nil, classify(err)
	}
	if err := s.finish(ctx, tx, r, resp, start); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *Service) refund(ctx context.Context, tx *postgres.OpTx, p Principal, orderID string, req [][2]int) (Response, error) {
	o, err := tx.LockOrder(ctx, orderID)
	if err != nil {
		return Response{}, err
	}
	if len(req) == 0 {
		return Response{}, fmt.Errorf("%w: no units", ErrInvalidUnits)
	}
	units := make([]pricing.Unit, len(o.Units))
	for i, u := range o.Units {
		units[i] = pricing.Unit{Line: u.Line, Pos: u.Unit, Paid: u.Paid}
	}
	refs := make([]pricing.UnitRef, len(req))
	for i, u := range req {
		refs[i] = pricing.UnitRef{Line: u[0], Pos: u[1]}
	}
	amount, err := pricing.Refund(units, refs) // unknown (incl. another order's) or duplicate units
	if err != nil {
		return Response{}, fmt.Errorf("%w: %v", ErrInvalidUnits, err)
	}
	done, err := tx.RefundedUnits(ctx, orderID)
	if err != nil {
		return Response{}, err
	}
	var already [][2]int
	for _, u := range req {
		if done[u] {
			already = append(already, u)
		}
	}
	if len(already) > 0 {
		return Response{Status: 409, Code: "unit_already_refunded", Units: already}, nil
	}
	paid := map[[2]int]int64{}
	for _, u := range o.Units {
		paid[[2]int{u.Line, u.Unit}] = u.Paid
	}
	view := &RefundView{RefundID: newID("r_", time.Now()), OrderID: orderID, Amount: amount}
	var rows []postgres.OrderUnit
	for _, u := range req {
		rows = append(rows, postgres.OrderUnit{Line: u[0], Unit: u[1], Paid: paid[u]})
		view.Units = append(view.Units, UnitPaid{u[0], u[1], paid[u]})
	}
	if err := tx.InsertRefund(ctx, view.RefundID, orderID, p.ID, amount, rows); err != nil {
		return Response{}, err
	}
	return Response{Status: 200, Refund: view}, nil
}

func cmp(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

// fingerprint hashes length-prefixed fields (no separator ambiguity).
func fingerprint(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// operationID is the internal request ID of an operation's revised or fresh
// quote: its full identity, length-prefixed so distinct operations never
// share one, and so a matching retry finds the same quote.
func operationID(op postgres.Op) string {
	id := ""
	for _, f := range []string{op.PrincipalID, op.Scope, op.Key} {
		id += strconv.Itoa(len(f)) + ":" + f
	}
	return id
}

// newID is prefix + a ULID (48-bit millisecond time, 80 random bits).
func newID(prefix string, at time.Time) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(at.UnixMilli())<<16)
	rand.Read(b[6:]) //nolint:errcheck // crypto/rand never fails on supported platforms
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = alphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return prefix + string(out)
}

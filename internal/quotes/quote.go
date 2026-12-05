package quotes

import (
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
	"strings"
	"time"

	"p3/internal/catalog"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/rules"
)

// Stamp is what the gateway stamps on an admitted quote request, once;
// internal reroutes resend it unchanged (docs/database.md §5).
type Stamp struct {
	CallerScope, RequestID      string
	RuleVersion, CatalogVersion int64
	SemanticsVersion            int
	SearchVersion               int
	EvaluatedAt                 time.Time
	WorkBudget                  int
}

// Request is the client's request: SKU and quantity only (ADR 0006).
type Request struct {
	Branch, Channel, CustomerID string // CustomerID "": anonymous
	Lines                       []catalog.SKULine
}

// Facts is a customer facts snapshot as loaded (Phase 5 supplies the cache).
type Facts struct {
	Facts    *rules.CustomerFacts
	Revision int64
}

// FactsProvider returns a customer's facts with the visit count of the
// given business month (UTC date of the month's first day, resolved in the
// pinned catalog's timezone); ok = false means unavailable (not loaded,
// load failed): rules needing them are rejected with facts_unavailable,
// never treated as zero.
type FactsProvider interface {
	Facts(ctx context.Context, customerID string, month time.Time) (f Facts, ok bool, err error)
}

// RevocationProvider returns the revoked rule IDs at admission.
type RevocationProvider interface {
	Revoked(ctx context.Context) ([]string, error)
}

// Quote is a stored quote with its pricing result.
type Quote struct {
	Row    *postgres.QuoteRow
	Result *pricing.Result // nil when read back from a retry
	Timing Timing
	Reused bool // an existing quote returned for a matching retry
}

// Timing splits Create: version lookup + pricing + trace, then the write.
type Timing struct {
	Pricing time.Duration
	postgres.WriteTiming
}

// Errors of Create and Replay.
var (
	ErrUnsupported  = errors.New("quotes: unsupported semantics or search version") // replay_unsupported
	ErrBadStamp     = errors.New("quotes: invalid stamp")
	ErrIdempotency  = errors.New("quotes: request ID reused with different input") // 422 idempotency_key_reused
	ErrReplayDiffer = errors.New("quotes: replay differs from the stored quote")
	// ErrReservedScope: a client request used the internal caller-scope
	// namespace (InternalScopePrefix).
	ErrReservedScope = errors.New("quotes: caller scope is reserved")
)

// InternalScopePrefix marks the caller scopes of quotes the service creates
// itself (checkout's revised and fresh quotes). Client requests can never
// use it, so a client request ID cannot collide with an internal quote.
const InternalScopePrefix = "internal:"

// Service creates and replays quotes.
type Service struct {
	DB           *postgres.DB
	Store        *Store
	Facts        FactsProvider
	Revocations  RevocationProvider
	RedeemWindow time.Duration // default 15 min
	Deadline     time.Duration // pricing deadline; default 35 ms
}

const (
	defaultRedeemWindow = 15 * time.Minute
	defaultDeadline     = 35 * time.Millisecond
	replayDeadline      = 2 * time.Second
)

// supported reports whether this binary has the evaluator and trace encoder
// of a semantics version and the search of a search version.
func supported(semantics, search int) bool {
	return semantics == pricing.SemanticsV1 && search >= pricing.SearchV1PerUnit && search <= pricing.SearchV3Decompose
}

// Create prices the request with the stamped versions and stores it once.
// A matching retry (same caller scope, request ID and input) returns the
// stored quote; the same request ID with different input is ErrIdempotency.
// Facts come from the FactsProvider, revocations from the
// RevocationProvider.
func (s *Service) Create(ctx context.Context, st Stamp, req Request) (*Quote, error) {
	if strings.HasPrefix(st.CallerScope, InternalScopePrefix) {
		return nil, ErrReservedScope
	}
	start := time.Now()
	d, err := s.Draft(ctx, st, req, func(month time.Time) (Inputs, error) { return s.admissionInputs(ctx, req.CustomerID, month) })
	if err != nil {
		// A completed request can still be served if its pricing inputs are
		// currently unavailable. Keep the normal path to a single write.
		if ctx.Err() == nil && !errors.Is(err, ErrBadStamp) && !errors.Is(err, ErrUnsupported) {
			stored, lookupErr := s.DB.QuoteByRequest(ctx, st.CallerScope, st.RequestID, fingerprint(req))
			if lookupErr == nil {
				return &Quote{Row: stored, Reused: true, Timing: Timing{Pricing: time.Since(start)}}, nil
			}
			if errors.Is(lookupErr, postgres.ErrFingerprint) {
				return nil, fmt.Errorf("%w: %v", ErrIdempotency, lookupErr)
			}
		}
		return nil, err
	}
	tm := Timing{Pricing: time.Since(start)}
	stored, inserted, wt, err := s.DB.InsertQuote(ctx, d.Row)
	tm.WriteTiming = wt
	if errors.Is(err, postgres.ErrFingerprint) {
		return nil, fmt.Errorf("%w: %v", ErrIdempotency, err)
	}
	if err != nil {
		return nil, err
	}
	q := &Quote{Row: stored, Timing: tm, Reused: !inserted}
	if inserted {
		q.Result = d.Result
	}
	return q, nil
}

func (s *Service) admissionInputs(ctx context.Context, customerID string, month time.Time) (Inputs, error) {
	var in Inputs
	if customerID != "" && s.Facts != nil {
		f, ok, err := s.Facts.Facts(ctx, customerID, month)
		if err != nil {
			return in, err
		}
		if ok {
			in.Facts, in.FactsRevision = f.Facts, f.Revision
		}
	}
	if s.Revocations != nil {
		var err error
		if in.Revoked, err = s.Revocations.Revoked(ctx); err != nil {
			return in, err
		}
	}
	return in, nil
}

// Inputs are the customer facts and revocations a quote is priced with.
type Inputs struct {
	Facts         *rules.CustomerFacts // nil: unavailable or anonymous
	FactsRevision int64
	Revoked       []string
}

// InputsFunc supplies the inputs once the business month is known.
type InputsFunc func(month time.Time) (Inputs, error)

// Draft is a priced quote that is not stored yet.
type Draft struct {
	Row    *postgres.QuoteRow
	Result *pricing.Result
}

// Draft prices req with the stamped versions without storing it. It is
// the internal path (no reserved-scope check): checkout stores fresh
// quotes from it in its own transaction.
func (s *Service) Draft(ctx context.Context, st Stamp, req Request, inputs InputsFunc) (*Draft, error) {
	if err := checkStamp(st); err != nil {
		return nil, err
	}
	snap, err := s.Store.Rules(ctx, st.RuleVersion)
	if err != nil {
		return nil, err
	}
	cat, err := s.Store.Catalog(ctx, st.CatalogVersion)
	if err != nil {
		return nil, err
	}
	lines, err := cat.PricedLines(req.Branch, req.Lines)
	if err != nil {
		return nil, err
	}
	return s.build(snap, cat.Location(), cat.Timezone(), st, req.Branch, req.Channel, req.CustomerID, fingerprint(req), lines, inputs)
}

// Reprice prices a stored quote's saved priced lines again with its pinned
// rule and catalog versions, semantics, search version and work budget, at
// st.EvaluatedAt under st's caller scope and request ID (checkout's revised
// quote). Only time, facts and revocations can differ from the original.
func (s *Service) Reprice(ctx context.Context, q *postgres.QuoteRow, st Stamp, inputs InputsFunc) (*Draft, error) {
	st.RuleVersion, st.CatalogVersion = q.RuleVersion, q.CatalogVersion
	st.SemanticsVersion, st.SearchVersion, st.WorkBudget = q.SemanticsVersion, q.SearchVersion, q.WorkBudget
	if err := checkStamp(st); err != nil {
		return nil, err
	}
	snap, err := s.Store.Rules(ctx, q.RuleVersion)
	if err != nil {
		return nil, err
	}
	cat, err := s.Store.Catalog(ctx, q.CatalogVersion)
	if err != nil {
		return nil, err
	}
	lines, err := decodeLines(q.Lines)
	if err != nil {
		return nil, err
	}
	return s.build(snap, cat.Location(), cat.Timezone(), st, q.Branch, q.Channel, q.CustomerID, q.Fingerprint, lines, inputs)
}

// SKULines are the SKU and quantity lines of a stored quote (for a fresh
// quote at the active versions).
func SKULines(q *postgres.QuoteRow) ([]catalog.SKULine, error) {
	lines, err := decodeLines(q.Lines)
	if err != nil {
		return nil, err
	}
	out := make([]catalog.SKULine, len(lines))
	for i, l := range lines {
		out[i] = catalog.SKULine{SKU: l.Item.SKU, Qty: l.Qty}
	}
	return out, nil
}

func checkStamp(st Stamp) error {
	if st.CallerScope == "" || st.RequestID == "" || st.WorkBudget <= 0 || st.EvaluatedAt.IsZero() {
		return ErrBadStamp
	}
	if !supported(st.SemanticsVersion, st.SearchVersion) {
		return fmt.Errorf("%w: semantics %d, search %d", ErrUnsupported, st.SemanticsVersion, st.SearchVersion)
	}
	return nil
}

// BusinessMonth is the business month of at in loc, as the UTC date of its
// first day (the customer_visits key).
func BusinessMonth(at time.Time, loc *time.Location) time.Time {
	local := at.In(loc)
	return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func (s *Service) build(snap *rules.Snapshot, loc *time.Location, tz string, st Stamp, branch, channel, customer, fp string, lines []rules.Line, inputs InputsFunc) (*Draft, error) {
	at := st.EvaluatedAt.UTC().Truncate(time.Microsecond) // timestamptz precision
	bt := rules.ResolveBusinessTime(at, loc)
	local := at.In(loc)
	row := &postgres.QuoteRow{
		QuoteID: newQuoteID(at), CallerScope: st.CallerScope, RequestID: st.RequestID, Fingerprint: fp,
		RuleVersion: st.RuleVersion, CatalogVersion: st.CatalogVersion, SemanticsVersion: st.SemanticsVersion,
		SearchVersion: st.SearchVersion, WorkBudget: st.WorkBudget,
		Branch: branch, Channel: channel, CustomerID: customer,
		EvaluatedAt: at, Timezone: tz, BusinessWeekday: int(bt.Weekday), BusinessMinute: bt.Minute,
		BusinessDate:  time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC),
		BusinessMonth: BusinessMonth(at, loc),
		RedeemBy:      at.Add(cmp(s.RedeemWindow, defaultRedeemWindow)),
	}
	in, err := inputs(row.BusinessMonth)
	if err != nil {
		return nil, err
	}
	if customer == "" {
		in.Facts = nil
	}
	row.FactsAvailable, row.FactsRevision = in.Facts != nil, in.FactsRevision
	row.Revoked = slices.Sorted(slices.Values(in.Revoked))
	res, err := price(snap, input{Lines: lines, Branch: branch, Channel: channel, At: at, Business: bt, Facts: in.Facts, Revoked: row.Revoked},
		st.SearchVersion, st.WorkBudget, cmp(s.Deadline, defaultDeadline))
	if err != nil {
		return nil, err
	}
	meta := pricing.TraceMeta{RuleVersion: st.RuleVersion, CatalogVersion: st.CatalogVersion, SemanticsVersion: int64(st.SemanticsVersion)}
	if row.Trace, err = res.AppendTrace(nil, meta); err != nil {
		return nil, err
	}
	if row.TraceHash, err = res.TraceHash(meta); err != nil {
		return nil, err
	}
	row.Gross, row.ItemDiscount, row.OrderDiscount, row.Total = res.Gross, res.ItemSavings, res.OrderSavings, res.Total
	row.Lines, row.Facts, row.Allocations, row.Applied = encodeLines(lines), encodeFacts(in.Facts), encodeUnits(res.Units), EncodeApplied(res.Applied)
	return &Draft{Row: row, Result: res}, nil
}

// AppliedCount is one applied rule with its application count.
type AppliedCount struct {
	RuleID string `json:"rule"`
	Count  int    `json:"count"`
}

// EncodeApplied is the applied rules with counts, sorted by rule ID (the
// quotes.applied column; checkout compares it).
func EncodeApplied(applied []pricing.AppliedRule) []byte {
	out := make([]AppliedCount, len(applied))
	for i, a := range applied {
		out[i] = AppliedCount{a.RuleID, a.Count}
	}
	slices.SortFunc(out, func(a, b AppliedCount) int { return strings.Compare(a.RuleID, b.RuleID) })
	b, _ := json.Marshal(out)
	return b
}

func cmp(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

// input is everything pricing reads, as saved with the quote.
type input struct {
	Lines           []rules.Line
	Branch, Channel string
	At              time.Time
	Business        rules.BusinessTime
	Facts           *rules.CustomerFacts
	Revoked         []string
}

func price(snap *rules.Snapshot, in input, search, budget int, deadline time.Duration) (*pricing.Result, error) {
	revoked := make(map[string]bool, len(in.Revoked))
	for _, id := range in.Revoked {
		revoked[id] = true
	}
	end := time.Now().Add(deadline)
	return pricing.Price(pricing.Request{Rules: snap, Input: rules.EvalInput{
		At: in.At, Business: &in.Business, Branch: in.Branch, Channel: in.Channel,
		Lines: in.Lines, Facts: in.Facts, Revoked: revoked,
	}}, pricing.Options{SearchVersion: search, WorkBudget: budget, Expired: func() bool { return time.Now().After(end) }})
}

// fingerprint is the normalized request: branch, channel, customer and the
// ordered SKU lines (length-prefixed fields, so no separator ambiguity).
func fingerprint(req Request) string {
	h := sha256.New()
	field := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	field(req.Branch)
	field(req.Channel)
	field(req.CustomerID)
	for _, l := range req.Lines {
		field(l.SKU)
		field(strconv.Itoa(l.Qty))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Quote IDs: "q_" + a ULID (48-bit millisecond time, 80 random bits,
// Crockford base32).
func newQuoteID(at time.Time) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(at.UnixMilli())<<16)
	rand.Read(b[6:]) //nolint:errcheck // crypto/rand never fails on supported platforms
	// 128 bits → 26 base32 characters (the first carries 3 bits).
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = alphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return "q_" + string(out)
}

// --- saved input encoding (JSON columns) -----------------------------------

type savedLine struct {
	SKU       string      `json:"sku"`
	Qty       int         `json:"qty"`
	Category  string      `json:"category"`
	Brand     string      `json:"brand"`
	Tags      []string    `json:"tags"`
	Attrs     [][2]string `json:"attrs"`
	UnitPrice int64       `json:"unit_price"`
}

func encodeLines(lines []rules.Line) []byte {
	out := make([]savedLine, len(lines))
	for i, l := range lines {
		s := savedLine{SKU: l.Item.SKU, Qty: l.Qty, Category: l.Item.Category, Brand: l.Item.Brand, Tags: l.Item.Tags, UnitPrice: l.Item.UnitPrice, Attrs: [][2]string{}}
		if s.Tags == nil {
			s.Tags = []string{}
		}
		for _, a := range l.Item.Attrs {
			s.Attrs = append(s.Attrs, [2]string{a.Name, a.Value})
		}
		out[i] = s
	}
	b, _ := json.Marshal(out)
	return b
}

func decodeLines(b []byte) ([]rules.Line, error) {
	var in []savedLine
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	out := make([]rules.Line, len(in))
	for i, s := range in {
		it := rules.Item{SKU: s.SKU, Category: s.Category, Brand: s.Brand, UnitPrice: s.UnitPrice}
		if len(s.Tags) > 0 {
			it.Tags = s.Tags
		}
		for _, a := range s.Attrs {
			it.Attrs = append(it.Attrs, rules.Attr{Name: a[0], Value: a[1]})
		}
		out[i] = rules.Line{Item: it, Qty: s.Qty}
	}
	return out, nil
}

type savedFacts struct {
	VisitsThisMonth int64               `json:"visits_this_month"`
	Segments        []string            `json:"segments"`
	Redemptions     map[string][]string `json:"redemptions"` // limit_key → RFC 3339 (nanoseconds)
}

func encodeFacts(f *rules.CustomerFacts) []byte {
	if f == nil {
		return nil
	}
	s := savedFacts{VisitsThisMonth: f.VisitsThisMonth, Segments: f.Segments, Redemptions: map[string][]string{}}
	if s.Segments == nil {
		s.Segments = []string{}
	}
	for k, ts := range f.Redemptions {
		for _, t := range ts {
			s.Redemptions[k] = append(s.Redemptions[k], t.UTC().Format(time.RFC3339Nano))
		}
	}
	b, _ := json.Marshal(s) // map keys are sorted by encoding/json
	return b
}

func decodeFacts(b []byte) (*rules.CustomerFacts, error) {
	if b == nil {
		return nil, nil
	}
	var s savedFacts
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	f := &rules.CustomerFacts{VisitsThisMonth: s.VisitsThisMonth}
	if len(s.Segments) > 0 {
		f.Segments = s.Segments
	}
	if len(s.Redemptions) > 0 {
		f.Redemptions = map[string][]time.Time{}
		for k, ts := range s.Redemptions {
			for _, x := range ts {
				t, err := time.Parse(time.RFC3339Nano, x)
				if err != nil {
					return nil, err
				}
				f.Redemptions[k] = append(f.Redemptions[k], t)
			}
		}
	}
	return f, nil
}

type savedUnit struct {
	Line      int      `json:"line"`
	Unit      int      `json:"unit"`
	Price     int64    `json:"price"`
	Paid      int64    `json:"paid"`
	Discounts [][2]any `json:"discounts"` // [rule, amount]
}

func encodeUnits(units []pricing.Unit) []byte {
	out := make([]savedUnit, len(units))
	for i, u := range units {
		s := savedUnit{Line: u.Line, Unit: u.Pos, Price: u.Price, Paid: u.Paid, Discounts: [][2]any{}}
		for _, d := range u.Discounts {
			s.Discounts = append(s.Discounts, [2]any{d.RuleID, d.Amount})
		}
		out[i] = s
	}
	b, _ := json.Marshal(out)
	return b
}

// DBRevocations reads the revocations table at admission.
type DBRevocations struct{ DB *postgres.DB }

// Revoked lists the revoked rule IDs.
func (r DBRevocations) Revoked(ctx context.Context) ([]string, error) { return r.DB.Revocations(ctx) }

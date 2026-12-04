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

// FactsProvider returns a customer's facts; ok = false means unavailable
// (not loaded, load failed): rules needing them are rejected with
// facts_unavailable, never treated as zero.
type FactsProvider interface {
	Facts(ctx context.Context, customerID string) (f Facts, ok bool, err error)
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
)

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
func (s *Service) Create(ctx context.Context, st Stamp, req Request) (*Quote, error) {
	if st.CallerScope == "" || st.RequestID == "" || st.WorkBudget <= 0 || st.EvaluatedAt.IsZero() {
		return nil, ErrBadStamp
	}
	if !supported(st.SemanticsVersion, st.SearchVersion) {
		return nil, fmt.Errorf("%w: semantics %d, search %d", ErrUnsupported, st.SemanticsVersion, st.SearchVersion)
	}
	start := time.Now()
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
	at := st.EvaluatedAt.UTC().Truncate(time.Microsecond) // timestamptz precision
	bt := rules.ResolveBusinessTime(at, cat.Location())
	local := at.In(cat.Location())

	row := &postgres.QuoteRow{
		QuoteID: newQuoteID(at), CallerScope: st.CallerScope, RequestID: st.RequestID, Fingerprint: fingerprint(req),
		RuleVersion: st.RuleVersion, CatalogVersion: st.CatalogVersion, SemanticsVersion: st.SemanticsVersion,
		SearchVersion: st.SearchVersion, WorkBudget: st.WorkBudget,
		Branch: req.Branch, Channel: req.Channel, CustomerID: req.CustomerID,
		EvaluatedAt: at, Timezone: cat.Timezone(), BusinessWeekday: int(bt.Weekday), BusinessMinute: bt.Minute,
		BusinessDate:  time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC),
		BusinessMonth: time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC),
		RedeemBy:      at.Add(cmp(s.RedeemWindow, defaultRedeemWindow)),
	}
	var facts *rules.CustomerFacts
	if req.CustomerID != "" && s.Facts != nil {
		f, ok, err := s.Facts.Facts(ctx, req.CustomerID)
		if err != nil {
			return nil, err
		}
		if ok {
			facts, row.FactsAvailable, row.FactsRevision = f.Facts, true, f.Revision
		}
	}
	var revoked []string
	if s.Revocations != nil {
		if revoked, err = s.Revocations.Revoked(ctx); err != nil {
			return nil, err
		}
	}
	row.Revoked = slices.Sorted(slices.Values(revoked))

	in := input{Lines: lines, Branch: req.Branch, Channel: req.Channel, At: at, Business: bt, Facts: facts, Revoked: row.Revoked}
	res, err := price(snap, in, st.SearchVersion, st.WorkBudget, cmp(s.Deadline, defaultDeadline))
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
	row.Lines, row.Facts, row.Allocations = encodeLines(lines), encodeFacts(facts), encodeUnits(res.Units)
	tm := Timing{Pricing: time.Since(start)}

	stored, inserted, wt, err := s.DB.InsertQuote(ctx, row)
	tm.WriteTiming = wt
	if errors.Is(err, postgres.ErrFingerprint) {
		return nil, fmt.Errorf("%w: %v", ErrIdempotency, err)
	}
	if err != nil {
		return nil, err
	}
	q := &Quote{Row: stored, Timing: tm, Reused: !inserted}
	if inserted {
		q.Result = res
	}
	return q, nil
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

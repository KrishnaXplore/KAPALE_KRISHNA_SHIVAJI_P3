package control

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"p3/internal/catalog"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
)

// Service is the control plane on a replica: drafts, validation,
// simulation, revocation, versions, audit and credentials. Publish runs on
// the gateway (Publisher with a prepare hook to every replica) after
// CheckPublish.
type Service struct {
	DB     *postgres.DB
	Quotes *quotes.Service
	// Corpus is the benchmark corpus every simulation includes, so the gate
	// never divides by zero (harness/generator carts; injected by cmd/p3).
	Corpus []quotes.SimCart
	// SimWorkers bounds simulation CPU (default GOMAXPROCS/4, at least 1);
	// SimQueue bounds waiting simulations (default 4). Beyond it:
	// ErrSimulationBusy.
	SimWorkers, SimQueue int
	// SimCartsPerSecond limits aggregate background work across the simulation
	// pool. The zero value admits 500 carts per second in bursts of four.
	SimCartsPerSecond int
	// FourEyes: the publisher must not have edited the draft.
	FourEyes bool

	once  sync.Once
	slots chan struct{} // running simulations (1 at a time; each uses SimWorkers goroutines)
	queue chan struct{} // admitted simulations
}

// Errors of the control plane.
var (
	ErrSimulationBusy = errors.New("control: simulation queue full")
	ErrFourEyes       = errors.New("control: four-eyes: the publisher edited this draft")
	ErrNoSimulation   = errors.New("control: no simulation of this draft checksum within the gate")
	ErrDraftKind      = errors.New("control: unknown draft kind")
)

// MaxBudgetErrorRate is the publish gate: budget errors over the whole
// simulated corpus, 0.1 % (docs/api.md).
const MaxBudgetErrorRate = 0.001

func (s *Service) init() {
	s.once.Do(func() {
		q := s.SimQueue
		if q <= 0 {
			q = 4
		}
		s.queue = make(chan struct{}, q)
		s.slots = make(chan struct{}, 1)
	})
}

func (s *Service) simWorkers() int {
	if s.SimWorkers > 0 {
		return s.SimWorkers
	}
	return max(1, runtime.GOMAXPROCS(0)/4)
}

// Checksum is the sha256 of a draft document.
func Checksum(doc []byte) string {
	sum := sha256.Sum256(doc)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SaveDraft stores a new draft (id "") or replaces one, recording the editor.
func (s *Service) SaveDraft(ctx context.Context, id, kind string, doc []byte, by string) (*postgres.Draft, error) {
	if kind != "rules" && kind != "catalog" {
		return nil, ErrDraftKind
	}
	create := id == ""
	if create {
		id = newID("d_")
	}
	d := postgres.Draft{DraftID: id, Kind: kind, Document: doc, Checksum: Checksum(doc)}
	if err := s.DB.SaveDraft(ctx, create, d, by); err != nil {
		return nil, err
	}
	return s.DB.GetDraft(ctx, id)
}

// Validate compiles the draft: every error with its JSON path, the
// complexity limits, and the promotion ID history (rules drafts).
func (s *Service) Validate(ctx context.Context, d *postgres.Draft) error {
	switch d.Kind {
	case "rules":
		snap, err := rules.Compile(d.Document)
		if err != nil {
			return err
		}
		return s.DB.CheckHistory(ctx, ruleKeys(snap, d.Document))
	case "catalog":
		_, err := catalog.Decode(d.Document)
		return err
	}
	return ErrDraftKind
}

// SimResult is a simulation summary.
type SimResult struct {
	DraftID         string         `json:"draft_id"`
	Checksum        string         `json:"checksum"`
	Window          [2]time.Time   `json:"window"`
	Orders          int            `json:"orders"`
	CorpusCarts     int            `json:"corpus_carts"`
	Carts           int            `json:"carts"`
	BudgetErrors    int            `json:"budget_errors"`
	BudgetErrorRate float64        `json:"budget_error_rate"`
	OtherErrors     map[string]int `json:"other_errors,omitempty"` // e.g. a SKU missing from a catalog draft
	OldTotal        int64          `json:"old_total"`              // historical orders
	NewTotal        int64          `json:"new_total"`
	RuleUsage       map[string]int `json:"rule_usage"`
	PricingP95      time.Duration  `json:"pricing_p95_ns"`
	MissingSKUs     []string       `json:"missing_skus,omitempty"`
	Publishable     bool           `json:"publishable"`
	Elapsed         time.Duration  `json:"elapsed_ns"`
}

// Simulate reprices the window's orders (at most maxOrders) and the
// benchmark corpus under the draft, on the bounded simulation pool, and
// stores the result with the draft checksum.
func (s *Service) Simulate(ctx context.Context, d *postgres.Draft, since time.Time, maxOrders int, by string) (*SimResult, error) {
	s.init()
	select {
	case s.queue <- struct{}{}:
		defer func() { <-s.queue }()
	default:
		return nil, ErrSimulationBusy
	}
	select { // one simulation at a time; the rest wait in the bounded queue
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	start := time.Now()
	snap, cat, err := s.draftVersions(ctx, d)
	if err != nil {
		return nil, err
	}
	res := &SimResult{DraftID: d.DraftID, Checksum: d.Checksum, Window: [2]time.Time{since.UTC(), time.Now().UTC()},
		CorpusCarts: len(s.Corpus), RuleUsage: map[string]int{}, OtherErrors: map[string]int{}}
	type job struct {
		order *postgres.HistoricalOrder
		cart  quotes.SimCart
	}
	jobs := make(chan job)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var durs []time.Duration
	missing := map[string]bool{}
	for w := 0; w < s.simWorkers(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				cart := j.cart
				var err error
				if j.order != nil {
					cart, err = s.Quotes.OrderCart(ctx, j.order.Quote, j.order.RedeemedAt, cat)
				}
				var priced *pricing.Result
				t := time.Now()
				if err == nil {
					priced, err = quotes.SimulateCart(snap, cart)
				}
				elapsed := time.Since(t)
				mu.Lock()
				res.Carts++
				switch {
				case errors.Is(err, pricing.ErrSearchBudget):
					res.BudgetErrors++
				case err != nil:
					res.OtherErrors[errorKind(err)]++
					if errors.Is(err, catalog.ErrUnknownSKU) || errors.Is(err, catalog.ErrNoPrice) {
						missing[err.Error()] = true
					}
				default:
					durs = append(durs, elapsed)
					for _, a := range priced.Applied {
						res.RuleUsage[a.RuleID] += a.Count
					}
					if j.order != nil {
						res.OldTotal += j.order.Total
						res.NewTotal += priced.Total
					}
				}
				mu.Unlock()
			}
		}()
	}
	rate := s.SimCartsPerSecond
	if rate <= 0 {
		rate = 500
	}
	const burst = 4
	ticks := time.NewTicker(max(time.Nanosecond, burst*time.Second/time.Duration(rate)))
	defer ticks.Stop()
	remaining := burst
	submit := func(j job) error {
		if remaining == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticks.C:
				remaining = burst
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case jobs <- j:
			remaining--
			return nil
		}
	}
	err = s.DB.VisitRecentOrders(ctx, since, maxOrders, 128, func(orders []postgres.HistoricalOrder) error {
		res.Orders += len(orders)
		for i := range orders {
			if err := submit(job{order: &orders[i]}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		for _, cart := range s.Corpus {
			if err = submit(job{cart: cart}); err != nil {
				break
			}
		}
	}
	close(jobs)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for k := range missing {
		res.MissingSKUs = append(res.MissingSKUs, k)
	}
	sort.Strings(res.MissingSKUs)
	if len(res.OtherErrors) == 0 {
		res.OtherErrors = nil
	}
	if len(durs) > 0 {
		slices.Sort(durs)
		res.PricingP95 = durs[min(len(durs)-1, len(durs)*95/100)]
	}
	if res.Carts > 0 {
		res.BudgetErrorRate = float64(res.BudgetErrors) / float64(res.Carts)
	}
	res.Publishable = res.Carts > 0 && res.BudgetErrorRate <= MaxBudgetErrorRate && res.OtherErrors == nil
	res.Elapsed = time.Since(start)
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	if err := s.DB.SaveSimulation(ctx, postgres.Simulation{DraftID: d.DraftID, Checksum: d.Checksum, Carts: res.Carts, BudgetErrors: res.BudgetErrors, Result: raw}, by); err != nil {
		return nil, err
	}
	return res, nil
}

func errorKind(err error) string {
	switch {
	case errors.Is(err, catalog.ErrUnknownSKU):
		return "unknown_sku"
	case errors.Is(err, catalog.ErrNoPrice):
		return "no_branch_price"
	}
	return "other"
}

// draftVersions compiles the draft; the other side is the active version.
func (s *Service) draftVersions(ctx context.Context, d *postgres.Draft) (*rules.Snapshot, *catalog.Catalog, error) {
	switch d.Kind {
	case "rules":
		snap, err := rules.Compile(d.Document)
		return snap, nil, err
	case "catalog":
		cat, err := catalog.Decode(d.Document)
		if err != nil {
			return nil, nil, err
		}
		a := s.Quotes.Store.Active()
		if a == nil {
			return nil, nil, postgres.ErrNoActive
		}
		return a.Rules, cat, nil
	}
	return nil, nil, ErrDraftKind
}

// CheckPublish is the publish gate: four-eyes, and a simulation of exactly
// this draft checksum within MaxBudgetErrorRate and without other errors.
func (s *Service) CheckPublish(ctx context.Context, d *postgres.Draft, publisher string) error {
	if s.FourEyes && slices.Contains(d.Editors, publisher) {
		return ErrFourEyes
	}
	sim, err := s.DB.LatestSimulation(ctx, d.DraftID, d.Checksum)
	if errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("%w: none", ErrNoSimulation)
	}
	if err != nil {
		return err
	}
	var r SimResult
	if err := json.Unmarshal(sim.Result, &r); err != nil {
		return err
	}
	if !r.Publishable {
		return fmt.Errorf("%w: budget-error rate %.4f%% over %d carts", ErrNoSimulation, 100*r.BudgetErrorRate, r.Carts)
	}
	return nil
}

// Revoke withdraws a rule immediately (Phase 5 lock order); revoking an
// already revoked rule is a no-op, so retries are safe.
func (s *Service) Revoke(ctx context.Context, ruleID, by, reason string) (time.Duration, error) {
	if ruleID == "" || len(ruleID) > 128 {
		return 0, fmt.Errorf("%w: rule id", postgres.ErrNotFound)
	}
	return s.DB.RevokeLocked(ctx, ruleID, by, reason)
}

// IssuedCredential is a new credential with its secret (shown once).
type IssuedCredential struct {
	postgres.Credential
	Token string // p3s_<kid>_<secret>
}

// IssueCredential creates a service credential for service with scopes
// (role:…, branch:…, channel:…), valid for ttl (≤ 90 days).
func IssueCredential(ctx context.Context, db *postgres.DB, service string, scopes []string, ttl time.Duration, by string) (*IssuedCredential, error) {
	if ttl <= 0 || ttl > 90*24*time.Hour {
		return nil, fmt.Errorf("control: credential lifetime must be within 90 days")
	}
	for _, sc := range scopes {
		if strings.HasPrefix(sc, "service:") {
			return nil, fmt.Errorf("control: the service scope is set from the service name")
		}
	}
	var sec [32]byte
	rand.Read(sec[:]) //nolint:errcheck // crypto/rand never fails on supported platforms
	secret := hex.EncodeToString(sec[:])
	kid := strings.ToLower(newID("")[10:])
	sum := sha256.Sum256([]byte(secret))
	now := time.Now()
	c := postgres.Credential{CredentialID: newID("c_"), Kid: kid, Service: service, SecretHash: sum[:],
		Scopes: append([]string{"service:" + service}, scopes...), CreatedAt: now, ExpiresAt: now.Add(ttl)}
	if err := db.InsertCredential(ctx, c, by); err != nil {
		return nil, err
	}
	return &IssuedCredential{Credential: c, Token: "p3s_" + kid + "_" + secret}, nil
}

// newID is prefix + a ULID (48-bit millisecond time, 80 random bits).
func newID(prefix string) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixMilli())<<16)
	rand.Read(b[6:]) //nolint:errcheck
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = alphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return prefix + string(out)
}

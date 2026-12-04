package quotes

import (
	"context"
	"fmt"
	"time"

	"p3/internal/pricing"
	"p3/internal/rules"
)

// Replay is the outcome of replaying a stored quote.
type Replay struct {
	QuoteID                    string
	Match                      bool
	StoredTotal, ReplayedTotal int64
	StoredHash, ReplayedHash   string
	Load, Pricing              time.Duration // version loading, repricing
}

// Replay reprices a stored quote from its saved inputs only: the priced
// lines, evaluation time, saved business time (never re-derived from the
// timezone), facts snapshot and revocations, with the recorded rule, catalog,
// semantics and search versions and work budget. A 2 s deadline covers
// version loading and repricing. An unknown semantics or search version is
// ErrUnsupported (replay_unsupported). A total or trace hash that differs is
// reported with Match = false and an ErrReplayDiffer error. Quotes past
// redeem_by replay the same way.
func (s *Service) Replay(ctx context.Context, quoteID string) (*Replay, error) {
	ctx, cancel := context.WithTimeout(ctx, replayDeadline)
	defer cancel()
	q, err := s.DB.Quote(ctx, quoteID)
	if err != nil {
		return nil, err
	}
	out := &Replay{QuoteID: quoteID, StoredTotal: q.Total, StoredHash: q.TraceHash}
	if !supported(q.SemanticsVersion, q.SearchVersion) {
		return out, fmt.Errorf("%w: quote %s recorded semantics %d, search %d", ErrUnsupported, quoteID, q.SemanticsVersion, q.SearchVersion)
	}
	start := time.Now()
	snap, err := s.Store.Rules(ctx, q.RuleVersion)
	if err != nil {
		return out, err
	}
	// The catalog version is not read: the saved lines carry the items and
	// prices, and the version enters only the trace.
	lines, err := decodeLines(q.Lines)
	if err != nil {
		return out, fmt.Errorf("quote %s lines: %w", quoteID, err)
	}
	facts, err := decodeFacts(q.Facts)
	if err != nil {
		return out, fmt.Errorf("quote %s facts: %w", quoteID, err)
	}
	out.Load = time.Since(start)
	remaining := replayDeadline - out.Load
	if dl, ok := ctx.Deadline(); ok {
		remaining = time.Until(dl)
	}
	in := input{
		Lines: lines, Branch: q.Branch, Channel: q.Channel, At: q.EvaluatedAt,
		Business: rules.BusinessTime{Weekday: time.Weekday(q.BusinessWeekday), Minute: q.BusinessMinute},
		Facts:    facts, Revoked: q.Revoked,
	}
	pstart := time.Now()
	res, err := price(snap, in, q.SearchVersion, q.WorkBudget, remaining)
	out.Pricing = time.Since(pstart)
	if err != nil {
		return out, err
	}
	meta := pricing.TraceMeta{RuleVersion: q.RuleVersion, CatalogVersion: q.CatalogVersion, SemanticsVersion: int64(q.SemanticsVersion)}
	if out.ReplayedHash, err = res.TraceHash(meta); err != nil {
		return out, err
	}
	out.ReplayedTotal = res.Total
	out.Match = out.ReplayedTotal == out.StoredTotal && out.ReplayedHash == out.StoredHash
	if !out.Match {
		return out, fmt.Errorf("%w: quote %s: total %d → %d, hash %s → %s", ErrReplayDiffer, quoteID, q.Total, res.Total, q.TraceHash, out.ReplayedHash)
	}
	return out, nil
}

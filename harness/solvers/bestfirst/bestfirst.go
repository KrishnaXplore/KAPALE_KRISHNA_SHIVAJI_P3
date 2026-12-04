// Package bestfirst is the best-first branch-and-bound solver of the Phase 2
// comparison (docs/phases/phase-2.md §2). It must use the production
// branching, bounds and tie-break, which are unexported in internal/pricing,
// so the traversal itself lives there (pricing.PriceBestFirst, not used in
// production); this package is its harness entry point and holds its oracle
// comparison.
package bestfirst

import "p3/internal/pricing"

// Options configure a solve.
type Options struct {
	Pricing     pricing.Options // search version (1 or 2), work budget, deadline
	MaxFrontier int             // open-node cap (memory guard); 0 means 1,000,000
}

// Solve prices req best-first.
func Solve(req pricing.Request, opt Options) (*pricing.Result, pricing.BestFirstStats, error) {
	return pricing.PriceBestFirst(req, opt.Pricing, pricing.BestFirstOptions{MaxFrontier: opt.MaxFrontier})
}

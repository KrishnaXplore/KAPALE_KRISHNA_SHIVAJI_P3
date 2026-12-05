package quotes

import (
	"context"
	"fmt"
	"time"

	"p3/internal/catalog"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/rules"
)

// simulationDeadline is generous on purpose: simulation counts work-budget
// errors, which are deterministic; wall time on a busy pool is not.
const simulationDeadline = 2 * time.Second

// SimCart is one cart to simulate: priced lines, where and when, and facts.
type SimCart struct {
	Lines           []rules.Line
	Branch, Channel string
	At              time.Time
	Location        *time.Location
	Facts           *rules.CustomerFacts
}

// SimulateCart prices one cart under snap with the default search version
// and work budget. A budget error is returned as pricing.ErrSearchBudget.
func SimulateCart(snap *rules.Snapshot, c SimCart) (*pricing.Result, error) {
	bt := rules.ResolveBusinessTime(c.At, c.Location)
	return price(snap, input{Lines: c.Lines, Branch: c.Branch, Channel: c.Channel, At: c.At, Business: bt, Facts: c.Facts},
		pricing.DefaultSearchVersion, pricing.DefaultWorkBudget, simulationDeadline)
}

// OrderCart is the cart of a historical order for simulation: its quote's
// saved inputs at the order's redemption time. With a draft catalog (cat
// non-nil) the quote's SKUs and quantities are priced from the draft for
// the quote's branch; otherwise the saved priced lines are used. A SKU or
// branch price missing from a draft catalog is the catalog error, naming
// the SKU.
func (s *Service) OrderCart(ctx context.Context, q *postgres.QuoteRow, redeemedAt time.Time, cat *catalog.Catalog) (SimCart, error) {
	c := SimCart{Branch: q.Branch, Channel: q.Channel, At: redeemedAt}
	var err error
	if cat != nil {
		skus, err := SKULines(q)
		if err != nil {
			return c, err
		}
		if c.Lines, err = cat.PricedLines(q.Branch, skus); err != nil {
			return c, err
		}
		c.Location = cat.Location()
	} else {
		if c.Lines, err = decodeLines(q.Lines); err != nil {
			return c, fmt.Errorf("quote %s lines: %w", q.QuoteID, err)
		}
		pinned, err := s.Store.Catalog(ctx, q.CatalogVersion)
		if err != nil {
			return c, err
		}
		c.Location = pinned.Location()
	}
	if q.CustomerID != "" {
		if c.Facts, err = decodeFacts(q.Facts); err != nil {
			return c, fmt.Errorf("quote %s facts: %w", q.QuoteID, err)
		}
	}
	return c, nil
}

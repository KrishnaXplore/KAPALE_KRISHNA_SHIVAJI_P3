package quotes

import (
	"time"

	"p3/internal/postgres"
)

// DecodeLines exposes the saved-line decoder to the external tests.
var DecodeLines = decodeLines

// NewQuoteID exposes the quote ID generator to the benchmarks.
var NewQuoteID = newQuoteID

// SetAfterSnapshot runs f between a cache snapshot and its apply.
func SetAfterSnapshot(c *FactsCache, f func(id string)) { c.afterSnapshot = f }

// ApplySnapshot installs s as if loaded now (revision-order checks apply).
func ApplySnapshot(c *FactsCache, id string, s postgres.Facts) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.apply(id, s, notice{}, time.Now())
}

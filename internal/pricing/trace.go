package pricing

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// TraceMeta is the version stamp of a quote. Pricing is pure, so the
// versions come from the caller (the gateway stamp).
type TraceMeta struct {
	RuleVersion, CatalogVersion, SemanticsVersion int64
}

// SemanticsV1 is pricing semantics version 1. The trace encoding is pinned
// by the semantics version: an incompatible encoding change is a new
// version, and replay keeps the encoder of every recorded one.
const SemanticsV1 = 1

// ErrSemanticsVersion reports a semantics version without a trace encoder.
var ErrSemanticsVersion = errors.New("pricing: unknown pricing semantics version")

// AppendTrace appends the canonical trace of res (ALGORITHM §5) to dst,
// encoded for m.SemanticsVersion. An unknown version is an error.
func (res *Result) AppendTrace(dst []byte, m TraceMeta) ([]byte, error) {
	switch m.SemanticsVersion {
	case SemanticsV1:
		return res.appendTraceV1(dst, m), nil
	}
	return dst, fmt.Errorf("%w: %d", ErrSemanticsVersion, m.SemanticsVersion)
}

// appendTraceV1 is the version 1 encoding: JSON with a fixed field order,
// integers only, no whitespace and no maps, so equal results give equal
// bytes. Quote and request IDs, timings, replica ID and Stats are not part
// of it.
func (res *Result) appendTraceV1(dst []byte, m TraceMeta) []byte {
	b := dst
	field := func(name string, v int64, first bool) {
		if !first {
			b = append(b, ',')
		}
		b = append(b, '"')
		b = append(b, name...)
		b = append(b, '"', ':')
		b = strconv.AppendInt(b, v, 10)
	}
	unit := func(u int) {
		b = append(b, '"')
		b = strconv.AppendInt(b, int64(res.Units[u].Line), 10)
		b = append(b, '#')
		b = strconv.AppendInt(b, int64(res.Units[u].Pos), 10)
		b = append(b, '"')
	}
	b = append(b, '{')
	field("rule_version", m.RuleVersion, true)
	field("catalog_version", m.CatalogVersion, false)
	field("semantics_version", m.SemanticsVersion, false)
	field("search_version", int64(res.SearchVersion), false)
	field("gross", res.Gross, false)
	field("item_savings", res.ItemSavings, false)
	field("order_savings", res.OrderSavings, false)
	field("total", res.Total, false)

	b = append(b, `,"applied":[`...)
	for i, a := range res.Applied {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"rule":`...)
		b = appendJSONString(b, a.RuleID)
		field("count", int64(a.Count), false)
		field("saving", a.Saving, false)
		b = append(b, `,"slots":[`...)
		for j, slot := range a.Slots {
			if j > 0 {
				b = append(b, ',')
			}
			b = append(b, '[')
			for k, u := range slot {
				if k > 0 {
					b = append(b, ',')
				}
				unit(u)
			}
			b = append(b, ']')
		}
		b = append(b, "]}"...)
	}

	b = append(b, `],"units":[`...)
	for u, x := range res.Units {
		if u > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"unit":`...)
		unit(u)
		field("price", x.Price, false)
		field("paid", x.Paid, false)
		b = append(b, `,"discounts":[`...)
		for k, d := range x.Discounts {
			if k > 0 {
				b = append(b, ',')
			}
			b = append(b, '[')
			b = appendJSONString(b, d.RuleID)
			b = append(b, ',')
			b = strconv.AppendInt(b, d.Amount, 10)
			b = append(b, ']')
		}
		b = append(b, "]}"...)
	}

	b = append(b, `],"rejected":[`...)
	for i, r := range res.Rejected {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '[')
		b = appendJSONString(b, r.RuleID)
		b = append(b, ',')
		b = appendJSONString(b, r.Reason)
		b = append(b, ']')
	}
	return append(b, "]}"...)
}

// TraceHash is "sha256:" and the hex SHA-256 of the canonical trace.
func (res *Result) TraceHash(m TraceMeta) (string, error) {
	buf := make([]byte, 0, 128+96*len(res.Units)+64*(len(res.Applied)+len(res.Rejected)))
	tr, err := res.AppendTrace(buf, m)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(tr)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// appendJSONString appends s as a JSON string (RFC 8259): quote, backslash
// and control characters escaped, everything else, UTF-8 included, as is.
func appendJSONString(b []byte, s string) []byte {
	const hexDigits = "0123456789abcdef"
	b = append(b, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			b = append(b, '\\', c)
		case c < 0x20:
			b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
		default:
			b = append(b, c)
		}
	}
	return append(b, '"')
}

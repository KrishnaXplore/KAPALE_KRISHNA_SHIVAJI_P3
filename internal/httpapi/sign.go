// Package httpapi is the replica's HTTP layer: the gateway signature and
// principal it trusts, strict request decoding, error mapping, and the
// data-plane and control-plane handlers (docs/phases/phase-6.md §2–§6).
// Handlers decode, call quotes, checkout or control, and encode; no
// correctness rule lives here.
package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Headers the gateway sets. Every P3-* header is covered by the signature.
const (
	HeaderSignature   = "P3-Signature"
	HeaderPrincipal   = "P3-Principal"
	HeaderRequestID   = "P3-Request-Id"
	HeaderRuleVersion = "P3-Rule-Version"
	HeaderCatalog     = "P3-Catalog-Version"
	HeaderSemantics   = "P3-Semantics-Version"
	HeaderSearch      = "P3-Search-Version"
	HeaderEvaluatedAt = "P3-Evaluated-At"
	HeaderWorkBudget  = "P3-Work-Budget"
	HeaderIdempotency = "Idempotency-Key"
)

// MaxSkew is the largest accepted |now − ts| of a signature.
const MaxSkew = 30 * time.Second

// Roles (docs/security.md §4).
const (
	RoleCheckout  = "checkout.service"
	RoleRefundBr  = "refund.branch"
	RoleRefundAny = "refund.any"
	RoleEditor    = "marketing.editor"
	RolePublisher = "marketing.publisher"
	RoleEmergency = "marketing.emergency"
	RoleAdmin     = "admin"
)

// Principal is the authenticated caller as the gateway passes it.
type Principal struct {
	ID           string   `json:"id"`              // svc:<service> | user:<sub> (stable identity)
	Scope        string   `json:"scope"`           // caller scope (= ID)
	Roles        []string `json:"roles,omitempty"` // sorted
	Branch       string   `json:"branch,omitempty"`
	Channel      string   `json:"channel,omitempty"`
	Customer     string   `json:"customer,omitempty"` // verified customer (token sub); "" anonymous
	CredentialID string   `json:"cred,omitempty"`     // audit and logs only
}

// Has reports whether p has role.
func (p *Principal) Has(role string) bool { return slices.Contains(p.Roles, role) }

// Keys are the HMAC keys a replica accepts, by kid (two during rotation).
type Keys map[string][]byte

// ErrBadSignature is 401 bad_signature.
var ErrBadSignature = errors.New("bad_signature")

func canonical(r *http.Request, bodySum []byte, ts string) []byte {
	var b strings.Builder
	b.WriteString(r.Method)
	b.WriteByte('\n')
	b.WriteString(r.URL.EscapedPath())
	b.WriteByte('\n')
	b.WriteString(r.URL.RawQuery)
	b.WriteByte('\n')
	b.WriteString(hex.EncodeToString(bodySum))
	b.WriteByte('\n')
	var names []string
	for k := range r.Header {
		if c := http.CanonicalHeaderKey(k); strings.HasPrefix(c, "P3-") && c != HeaderSignature {
			names = append(names, c)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		b.WriteString(strings.ToLower(n))
		b.WriteByte(':')
		b.WriteString(strings.Join(r.Header.Values(n), ","))
		b.WriteByte('\n')
	}
	b.WriteString(ts)
	return []byte(b.String())
}

func mac(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	return m.Sum(nil)
}

// Sign sets P3-Signature on r for body, after every other P3-* header is set.
func Sign(r *http.Request, body []byte, kid string, key []byte, now time.Time) {
	sum := sha256.Sum256(body)
	ts := strconv.FormatInt(now.Unix(), 10)
	r.Header.Set(HeaderSignature, fmt.Sprintf("kid=%s,ts=%s,sig=%s", kid, ts, hex.EncodeToString(mac(key, canonical(r, sum[:], ts)))))
}

// Verify checks r's signature over body against keys at now. It never
// decodes the body.
func Verify(r *http.Request, body []byte, keys Keys, now time.Time) error {
	h := r.Header.Get(HeaderSignature)
	if h == "" || len(r.Header.Values(HeaderSignature)) != 1 {
		return fmt.Errorf("%w: missing", ErrBadSignature)
	}
	var kid, ts, sig string
	for _, part := range strings.Split(h, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return fmt.Errorf("%w: malformed", ErrBadSignature)
		}
		switch k {
		case "kid":
			kid = v
		case "ts":
			ts = v
		case "sig":
			sig = v
		default:
			return fmt.Errorf("%w: malformed", ErrBadSignature)
		}
	}
	key, ok := keys[kid]
	if !ok || kid == "" {
		return fmt.Errorf("%w: unknown kid", ErrBadSignature)
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: malformed ts", ErrBadSignature)
	}
	if d := now.Sub(time.Unix(sec, 0)); d > MaxSkew || d < -MaxSkew {
		return fmt.Errorf("%w: timestamp skew", ErrBadSignature)
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return fmt.Errorf("%w: malformed sig", ErrBadSignature)
	}
	sum := sha256.Sum256(body)
	if !hmac.Equal(got, mac(key, canonical(r, sum[:], ts))) {
		return fmt.Errorf("%w: mismatch", ErrBadSignature)
	}
	return nil
}

// SetPrincipal encodes p into the principal header.
func SetPrincipal(h http.Header, p *Principal) {
	b, _ := json.Marshal(p)
	h.Set(HeaderPrincipal, string(b))
}

// ReadPrincipal decodes the (signed) principal header.
func ReadPrincipal(h http.Header) (*Principal, error) {
	v := h.Get(HeaderPrincipal)
	if v == "" {
		return nil, fmt.Errorf("%w: no principal", ErrBadSignature)
	}
	var p Principal
	d := json.NewDecoder(strings.NewReader(v))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil || p.ID == "" || p.Scope == "" {
		return nil, fmt.Errorf("%w: malformed principal", ErrBadSignature)
	}
	return &p, nil
}

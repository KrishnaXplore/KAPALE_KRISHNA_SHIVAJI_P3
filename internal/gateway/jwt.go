// Package gateway is the only component that authenticates callers: service
// tokens, SSO and customer JWTs, the role matrix, per-principal rate limits,
// quote stamping, signed routing to ready replicas with safe retries, and
// publish orchestration (docs/phases/phase-6.md §1–§2).
package gateway

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"p3/internal/httpapi"
)

// ErrUnauthenticated is 401 unauthenticated.
var ErrUnauthenticated = httpapi.ErrUnauthenticated

var b64 = base64.RawURLEncoding

// Claims are the JWT claims the gateway reads.
type Claims struct {
	Iss   string   `json:"iss"`
	Sub   string   `json:"sub"`
	Aud   audience `json:"aud"`
	Exp   int64    `json:"exp"`
	Nbf   int64    `json:"nbf,omitempty"`
	Iat   int64    `json:"iat,omitempty"`
	Roles []string `json:"roles,omitempty"`
}

// audience is a JWT "aud": a string or an array of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

func (a audience) MarshalJSON() ([]byte, error) {
	if len(a) == 1 {
		return json.Marshal(a[0])
	}
	return json.Marshal([]string(a))
}

// JWKS is an Ed25519 key set loaded from a file or URL and cached for at
// most TTL (≤ 10 min).
type JWKS struct {
	Source string        // file path or https URL
	TTL    time.Duration // default 10 min
	Client *http.Client

	mu     sync.Mutex
	keys   map[string]ed25519.PublicKey
	loaded time.Time
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	X   string `json:"x"`
}

// Key returns the key for kid, reloading the set when its TTL has passed.
func (j *JWKS) Key(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	ttl := j.TTL
	if ttl <= 0 || ttl > 10*time.Minute {
		ttl = 10 * time.Minute
	}
	if j.keys == nil || time.Since(j.loaded) > ttl {
		keys, err := j.load(ctx)
		if err != nil {
			if j.keys == nil {
				return nil, err
			}
		} else {
			j.keys, j.loaded = keys, time.Now()
		}
	}
	k, ok := j.keys[kid]
	if !ok {
		return nil, fmt.Errorf("%w: unknown kid", ErrUnauthenticated)
	}
	return k, nil
}

func (j *JWKS) load(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	var raw []byte
	var err error
	if strings.HasPrefix(j.Source, "https://") || strings.HasPrefix(j.Source, "http://") {
		c := j.Client
		if c == nil {
			c = &http.Client{Timeout: 5 * time.Second}
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, j.Source, nil)
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, err
		}
	} else if raw, err = os.ReadFile(j.Source); err != nil {
		return nil, err
	}
	return ParseJWKS(raw)
}

// ParseJWKS reads the OKP/Ed25519 keys of a JWK set.
func ParseJWKS(raw []byte) (map[string]ed25519.PublicKey, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	out := map[string]ed25519.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" || k.Kid == "" {
			continue
		}
		x, err := b64.DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			continue
		}
		out[k.Kid] = ed25519.PublicKey(x)
	}
	return out, nil
}

// JWKSFor encodes public keys as a JWK set (for tests and `p3 token`).
func JWKSFor(keys map[string]ed25519.PublicKey) []byte {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	for kid, k := range keys {
		set.Keys = append(set.Keys, jwk{Kty: "OKP", Crv: "Ed25519", Kid: kid, X: b64.EncodeToString(k)})
	}
	b, _ := json.Marshal(set)
	return b
}

// Verifier checks JWTs from one issuer for one audience: alg EdDSA only
// (never none or HMAC), signature by the kid's key, iss, aud, exp and nbf
// with Skew (default 60 s).
type Verifier struct {
	Issuer, Audience string
	Keys             *JWKS
	Skew             time.Duration
	Now              func() time.Time
}

// Verify returns the token's claims or ErrUnauthenticated.
func (v *Verifier) Verify(ctx context.Context, token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 8<<10 {
		return nil, fmt.Errorf("%w: malformed token", ErrUnauthenticated)
	}
	hb, err := b64.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: malformed header", ErrUnauthenticated)
	}
	var h struct {
		Alg, Kid, Typ string
		Crit          []string
	}
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, fmt.Errorf("%w: malformed header", ErrUnauthenticated)
	}
	if h.Alg != "EdDSA" || len(h.Crit) > 0 {
		return nil, fmt.Errorf("%w: alg %q not accepted", ErrUnauthenticated, h.Alg)
	}
	key, err := v.Keys.Key(ctx, h.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(key, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, fmt.Errorf("%w: bad signature", ErrUnauthenticated)
	}
	cb, err := b64.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: malformed claims", ErrUnauthenticated)
	}
	var c Claims
	if err := json.Unmarshal(cb, &c); err != nil {
		return nil, fmt.Errorf("%w: malformed claims", ErrUnauthenticated)
	}
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	skew := v.Skew
	if skew <= 0 {
		skew = 60 * time.Second
	}
	switch {
	case c.Iss != v.Issuer:
		return nil, fmt.Errorf("%w: issuer", ErrUnauthenticated)
	case !contains(c.Aud, v.Audience):
		return nil, fmt.Errorf("%w: audience", ErrUnauthenticated)
	case c.Exp == 0 || now.After(time.Unix(c.Exp, 0).Add(skew)):
		return nil, fmt.Errorf("%w: expired", ErrUnauthenticated)
	case c.Nbf != 0 && now.Add(skew).Before(time.Unix(c.Nbf, 0)):
		return nil, fmt.Errorf("%w: not yet valid", ErrUnauthenticated)
	case c.Sub == "" || len(c.Sub) > 256:
		return nil, fmt.Errorf("%w: subject", ErrUnauthenticated)
	}
	return &c, nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// Mint signs claims as an EdDSA JWT (`p3 token` and tests).
func Mint(priv ed25519.PrivateKey, kid string, c Claims) string {
	h, _ := json.Marshal(map[string]string{"alg": "EdDSA", "kid": kid, "typ": "JWT"})
	cb, _ := json.Marshal(c)
	in := b64.EncodeToString(h) + "." + b64.EncodeToString(cb)
	return in + "." + b64.EncodeToString(ed25519.Sign(priv, []byte(in)))
}

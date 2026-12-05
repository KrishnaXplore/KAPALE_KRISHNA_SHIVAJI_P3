package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"p3/internal/postgres"
)

// Credentials caches service credentials. It reloads on NOTIFY
// credentials_changed and every Poll (default 30 s), so a revoked token
// stops working within Poll even if a notification is lost.
type Credentials struct {
	DB   *postgres.DB
	Poll time.Duration
	Now  func() time.Time

	mu    sync.RWMutex
	byKid map[string]postgres.Credential
	at    time.Time // last load
}

// Start loads the credentials and keeps them current until ctx ends.
func (c *Credentials) Start(ctx context.Context) error {
	if err := c.Reload(ctx); err != nil {
		return err
	}
	go c.listen(ctx)
	go func() {
		poll := c.Poll
		if poll <= 0 {
			poll = 30 * time.Second
		}
		t := time.NewTicker(poll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := c.Reload(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("credentials poll failed", "err", err)
				}
			}
		}
	}()
	return nil
}

func (c *Credentials) listen(ctx context.Context) {
	for ctx.Err() == nil {
		conn, err := pgx.ConnectConfig(ctx, c.DB.Pool.Config().ConnConfig.Copy())
		if err == nil {
			if _, err = conn.Exec(ctx, `LISTEN credentials_changed`); err == nil {
				c.Reload(ctx) //nolint:errcheck // changes between the poll and LISTEN
				for err == nil {
					if _, err = conn.WaitForNotification(ctx); err == nil {
						if rerr := c.Reload(ctx); rerr != nil {
							slog.Warn("credentials reload failed", "err", rerr)
						}
					}
				}
			}
			conn.Close(context.Background()) //nolint:errcheck
		}
		select { // the poll covers the gap
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// Reload reads every credential.
func (c *Credentials) Reload(ctx context.Context) error {
	cs, err := c.DB.Credentials(ctx)
	if err != nil {
		return err
	}
	m := make(map[string]postgres.Credential, len(cs))
	for _, x := range cs {
		m[x.Kid] = x
	}
	c.mu.Lock()
	c.byKid, c.at = m, time.Now()
	c.mu.Unlock()
	return nil
}

// Authenticate checks a p3s_<kid>_<secret> token: known kid, constant-time
// hash match, not revoked, not expired.
func (c *Credentials) Authenticate(token string) (*postgres.Credential, error) {
	rest, ok := strings.CutPrefix(token, "p3s_")
	if !ok {
		return nil, fmt.Errorf("%w: not a service token", ErrUnauthenticated)
	}
	kid, secret, ok := strings.Cut(rest, "_")
	if !ok || kid == "" || secret == "" || len(secret) > 256 {
		return nil, fmt.Errorf("%w: malformed service token", ErrUnauthenticated)
	}
	c.mu.RLock()
	cred, found := c.byKid[kid]
	c.mu.RUnlock()
	sum := sha256.Sum256([]byte(secret))
	want := cred.SecretHash
	if !found {
		want = make([]byte, sha256.Size) // same work for unknown kids
	}
	match := subtle.ConstantTimeCompare(sum[:], want) == 1
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	switch {
	case !found || !match:
		return nil, fmt.Errorf("%w: unknown credential", ErrUnauthenticated)
	case cred.RevokedAt != nil:
		return nil, fmt.Errorf("%w: revoked", ErrUnauthenticated)
	case !now.Before(cred.ExpiresAt):
		return nil, fmt.Errorf("%w: expired", ErrUnauthenticated)
	}
	return &cred, nil
}

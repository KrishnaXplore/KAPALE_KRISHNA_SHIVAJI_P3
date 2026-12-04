// Package control is the control plane's publish protocol, database side
// (docs/database.md §5, ADR 0003): validate, prepare, run the prepare hook,
// activate. HTTP, auth and simulation arrive in Phase 6; the prepare hook is
// connected to the replicas there.
package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"p3/internal/catalog"
	"p3/internal/postgres"
	"p3/internal/rules"
)

// Versions names a version pair by ID with its compiled contents.
type Versions struct {
	RuleVersion, CatalogVersion int64
	Rules                       *rules.Snapshot  // nil when this side is unchanged
	Catalog                     *catalog.Catalog // nil when this side is unchanged
}

// PrepareHook verifies that the version pair can be loaded before it is
// activated: in-process in Phase 4, every replica in Phase 6. An error
// fails the publish and leaves the active pair unchanged.
type PrepareHook func(ctx context.Context, v Versions) error

// Request is one publish: a rule set, a catalog, or both (raw documents).
type Request struct {
	PublishID, RequestedBy string
	Rules, Catalog         []byte
}

// Outcome is the result of a publish.
type Outcome struct {
	PublishID string
	State     string          // active | failed
	Active    postgres.Active // state active: the activated pair and epoch
	Error     string          // state failed
	Retry     bool            // a recorded outcome returned for a matching retry
}

// Errors of Publish.
var (
	// ErrIdempotency: the publish_id was used for a different payload
	// (422 idempotency_key_reused).
	ErrIdempotency = errors.New("control: publish_id reused with a different payload")
	// ErrStale: the active epoch moved since prepare (409 version_conflict);
	// prepare again with a new publish_id.
	ErrStale = errors.New("control: stale prepare")
	ErrEmpty = errors.New("control: nothing to publish")
)

// Publisher runs publishes against the database.
type Publisher struct {
	DB   *postgres.DB
	Hook PrepareHook // nil: no hook
}

type validated struct {
	snap *rules.Snapshot
	keys []postgres.RuleKey
	cat  *catalog.Catalog
}

func validate(req Request) (validated, error) {
	var v validated
	if req.Rules == nil && req.Catalog == nil {
		return v, ErrEmpty
	}
	if req.Rules != nil {
		snap, err := rules.Compile(req.Rules)
		if err != nil {
			return v, err
		}
		v.snap = snap
		v.keys = ruleKeys(snap, req.Rules)
	}
	if req.Catalog != nil {
		cat, err := catalog.Decode(req.Catalog)
		if err != nil {
			return v, err
		}
		v.cat = cat
	}
	return v, nil
}

// ruleKeys lists the snapshot's rules with their position in the submitted
// document (so history errors point at /rules/<i>).
func ruleKeys(snap *rules.Snapshot, doc []byte) []postgres.RuleKey {
	var d struct {
		Rules []struct {
			ID string `json:"id"`
		} `json:"rules"`
	}
	json.Unmarshal(doc, &d) //nolint:errcheck // compiled already: well-formed
	pos := map[string]int{}
	for i, r := range d.Rules {
		pos[r.ID] = i
	}
	keys := make([]postgres.RuleKey, snap.Len())
	for i := range keys {
		r := snap.Rule(i)
		keys[i] = postgres.RuleKey{Index: pos[r.ID], RuleID: r.ID, LimitKey: r.LimitKey}
	}
	return keys
}

// fingerprint binds a publish_id to its payload: the canonical checksums,
// so formatting differences do not count as a different payload.
func fingerprint(v validated) string {
	h := sha256.New()
	if v.snap != nil {
		fmt.Fprintf(h, "rules:%s\n", v.snap.Checksum())
	}
	if v.cat != nil {
		fmt.Fprintf(h, "catalog:%s\n", v.cat.Checksum())
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func outcome(rec postgres.PublishRecord, retry bool) Outcome {
	return Outcome{PublishID: rec.PublishID, State: rec.State, Active: rec.Outcome, Error: rec.Error, Retry: retry}
}

// Publish validates and compiles the request, prepares it (stores the
// versions and a request pinned to the current epoch), runs the hook and
// activates. A retry with the same publish_id and payload returns the
// recorded outcome (or resumes a prepared request); a different payload is
// ErrIdempotency. Validation and history errors are returned as is
// (*rules.ValidationError, *catalog.ValidationError,
// *postgres.HistoryError). Any failure before the activation commits
// leaves the active pair unchanged.
func (p *Publisher) Publish(ctx context.Context, req Request) (Outcome, error) {
	v, err := validate(req)
	if err != nil {
		return Outcome{}, err
	}
	fp := fingerprint(v)

	rec, err := p.DB.Publish(ctx, req.PublishID)
	retry := err == nil
	switch {
	case err == nil:
		if rec.Fingerprint != fp {
			return Outcome{}, ErrIdempotency
		}
		if rec.State != "prepared" {
			return outcome(rec, true), nil
		}
	case errors.Is(err, postgres.ErrNotFound):
		if v.snap != nil { // early check; activation rechecks under its lock
			if err := p.DB.CheckHistory(ctx, v.keys); err != nil {
				return Outcome{}, err
			}
		}
		in := postgres.PrepareInput{PublishID: req.PublishID, RequestedBy: req.RequestedBy, Fingerprint: fp, Catalog: v.cat}
		if v.snap != nil {
			in.Rules = &postgres.RuleVersionInput{Checksum: v.snap.Checksum(), SchemaVersion: v.snap.SchemaVersion(), Canonical: v.snap.Canonical()}
		}
		var existed bool
		rec, existed, err = p.DB.Prepare(ctx, in)
		if err != nil {
			return Outcome{}, err
		}
		if existed { // a concurrent publish with the same ID won the insert
			if rec.Fingerprint != fp {
				return Outcome{}, ErrIdempotency
			}
			retry = true
			if rec.State != "prepared" {
				return outcome(rec, true), nil
			}
		}
	default:
		return Outcome{}, err
	}

	if p.Hook != nil {
		hv := Versions{RuleVersion: rec.RuleVersion, CatalogVersion: rec.CatalogVersion, Rules: v.snap, Catalog: v.cat}
		if err := p.Hook(ctx, hv); err != nil {
			return p.fail(ctx, rec, fmt.Errorf("prepare hook: %w", err))
		}
	}
	var keys []postgres.RuleKey
	if rec.RuleVersion != 0 {
		keys = v.keys
	}
	done, err := p.DB.Activate(ctx, req.PublishID, keys)
	var he *postgres.HistoryError
	switch {
	case errors.Is(err, postgres.ErrStaleEpoch):
		o, _ := p.fail(ctx, done, err)
		return o, fmt.Errorf("%w: %v", ErrStale, err)
	case errors.As(err, &he), errors.Is(err, postgres.ErrIncompletePair):
		o, _ := p.fail(ctx, done, err)
		return o, err
	case err != nil:
		return Outcome{}, err // e.g. the connection dropped: the request stays prepared, a retry resumes it
	}
	return outcome(done, retry), nil
}

func (p *Publisher) fail(ctx context.Context, rec postgres.PublishRecord, cause error) (Outcome, error) {
	if err := p.DB.FailPublish(ctx, rec.PublishID, cause.Error()); err != nil {
		return Outcome{}, err
	}
	return Outcome{PublishID: rec.PublishID, State: "failed", Error: cause.Error()}, cause
}

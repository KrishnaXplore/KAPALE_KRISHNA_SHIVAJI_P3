package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"p3/internal/control"
	"p3/internal/postgres"
)

// DraftBody is POST /control/drafts and PUT /control/drafts/{id}.
type DraftBody struct {
	Kind     string          `json:"kind"` // rules | catalog
	Document json.RawMessage `json:"document"`
}

// SimulateBody is POST /control/drafts/{id}/simulate (optional).
type SimulateBody struct {
	Days      int `json:"days"`       // window, default 7, at most 31
	MaxOrders int `json:"max_orders"` // default and maximum 10,000
}

// RevokeBody is POST /control/revocations/{rule_id}.
type RevokeBody struct {
	Reason string `json:"reason"`
}

// CredentialBody is POST /control/credentials.
type CredentialBody struct {
	Service  string   `json:"service"`
	Scopes   []string `json:"scopes"`
	TTLHours int      `json:"ttl_hours"`
}

func draftView(d *postgres.Draft) map[string]any {
	return map[string]any{"draft_id": d.DraftID, "kind": d.Kind, "checksum": d.Checksum, "created_by": d.CreatedBy,
		"editors": d.Editors, "updated_at": d.UpdatedAt.UTC(), "document": json.RawMessage(d.Document)}
}

func (s *Server) saveDraft(w http.ResponseWriter, r *http.Request, p *Principal, body []byte, id string) {
	if err := need(p, RoleEditor); err != nil {
		writeError(w, r, err)
		return
	}
	var b DraftBody
	if e := decodeStrict(r, body, &b, ""); e != nil {
		writeError(w, r, e)
		return
	}
	if len(b.Document) == 0 || b.Document[0] != '{' {
		writeError(w, r, errInvalid("/document", "document must be a JSON object"))
		return
	}
	d, err := s.Control.SaveDraft(r.Context(), id, b.Kind, b.Document, p.ID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	status := http.StatusOK
	if id == "" {
		status = http.StatusCreated
	}
	writeJSON(w, status, draftView(d))
}

func (s *Server) createDraft(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	s.saveDraft(w, r, p, body, "")
}

func (s *Server) updateDraft(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	id := r.PathValue("id")
	if !draftIDRe.MatchString(id) {
		writeError(w, r, postgres.ErrNotFound)
		return
	}
	s.saveDraft(w, r, p, body, id)
}

func (s *Server) loadDraft(w http.ResponseWriter, r *http.Request, p *Principal, roles ...string) *postgres.Draft {
	if err := need(p, roles...); err != nil {
		writeError(w, r, err)
		return nil
	}
	id := r.PathValue("id")
	if !draftIDRe.MatchString(id) {
		writeError(w, r, postgres.ErrNotFound)
		return nil
	}
	d, err := s.DB.GetDraft(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return nil
	}
	return d
}

func (s *Server) getDraft(w http.ResponseWriter, r *http.Request, p *Principal, _ []byte) {
	if d := s.loadDraft(w, r, p, RoleEditor, RolePublisher); d != nil {
		writeJSON(w, http.StatusOK, draftView(d))
	}
}

func (s *Server) validateDraft(w http.ResponseWriter, r *http.Request, p *Principal, _ []byte) {
	d := s.loadDraft(w, r, p, RoleEditor)
	if d == nil {
		return
	}
	if err := s.Control.Validate(r.Context(), d); err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"draft_id": d.DraftID, "checksum": d.Checksum, "valid": true})
}

func (s *Server) simulateDraft(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	d := s.loadDraft(w, r, p, RoleEditor)
	if d == nil {
		return
	}
	var b SimulateBody
	if len(body) > 0 {
		if e := decodeStrict(r, body, &b, ""); e != nil {
			writeError(w, r, e)
			return
		}
	}
	if b.Days <= 0 {
		b.Days = 7
	}
	if b.MaxOrders <= 0 || b.MaxOrders > 10_000 {
		b.MaxOrders = 10_000
	}
	if b.Days > 31 {
		writeError(w, r, errInvalid("/days", "at most 31 days"))
		return
	}
	res, err := s.Control.Simulate(r.Context(), d, s.Now().Add(-time.Duration(b.Days)*24*time.Hour), b.MaxOrders, p.ID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	if err := need(p, RoleEmergency); err != nil {
		writeError(w, r, err)
		return
	}
	if _, e := IdempotencyKey(r.Header); e != nil {
		writeError(w, r, e)
		return
	}
	var b RevokeBody
	if e := decodeStrict(r, body, &b, ""); e != nil {
		writeError(w, r, e)
		return
	}
	if b.Reason == "" || len(b.Reason) > 500 {
		writeError(w, r, errInvalid("/reason", "a reason (1–500 characters) is required"))
		return
	}
	id := r.PathValue("rule_id")
	wait, err := s.Control.Revoke(r.Context(), id, p.ID, b.Reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rule_id": id, "revoked": true, "lock_wait_ns": wait})
}

func (s *Server) versions(w http.ResponseWriter, r *http.Request, p *Principal, _ []byte) {
	if err := need(p, RoleEditor, RolePublisher); err != nil {
		writeError(w, r, err)
		return
	}
	vs, err := s.DB.Versions(r.Context())
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := make([]map[string]any, len(vs))
	for i, v := range vs {
		out[i] = map[string]any{"kind": v.Kind, "version": v.Version, "checksum": v.Checksum, "created_at": v.CreatedAt.UTC()}
	}
	a, _ := s.DB.ActivePointer(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"versions": out, "active": map[string]int64{"rule_version": a.RuleVersion, "catalog_version": a.CatalogVersion, "epoch": a.Epoch}})
}

func (s *Server) version(w http.ResponseWriter, r *http.Request, p *Principal, _ []byte) {
	if err := need(p, RoleEditor, RolePublisher); err != nil {
		writeError(w, r, err)
		return
	}
	v, err := strconv.ParseInt(r.PathValue("v"), 10, 64)
	if err != nil || v <= 0 {
		writeError(w, r, postgres.ErrNotFound)
		return
	}
	var doc []byte
	var sum string
	switch r.PathValue("kind") {
	case "rules":
		doc, sum, err = s.DB.RuleVersion(r.Context(), v)
	case "catalog":
		doc, sum, err = s.DB.CatalogVersion(r.Context(), v)
	default:
		err = postgres.ErrNotFound
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": r.PathValue("kind"), "version": v, "checksum": sum, "document": json.RawMessage(doc)})
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request, p *Principal, _ []byte) {
	if err := need(p, RoleAdmin); err != nil {
		writeError(w, r, err)
		return
	}
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	es, err := s.DB.Audit(r.Context(), before, limit)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := make([]map[string]any, len(es))
	for i, a := range es {
		out[i] = map[string]any{"id": a.ID, "at": a.At.UTC(), "actor": a.Actor, "action": a.Action, "subject": a.Subject, "checksum": a.Checksum}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out})
}

func (s *Server) issueCredential(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	if err := need(p, RoleAdmin); err != nil {
		writeError(w, r, err)
		return
	}
	var b CredentialBody
	if e := decodeStrict(r, body, &b, ""); e != nil {
		writeError(w, r, e)
		return
	}
	if b.TTLHours <= 0 || b.TTLHours > 90*24 {
		writeError(w, r, errInvalid("/ttl_hours", "1 to 2160 hours"))
		return
	}
	c, err := control.IssueCredential(r.Context(), s.DB, b.Service, b.Scopes, time.Duration(b.TTLHours)*time.Hour, p.ID)
	if err != nil {
		writeError(w, r, errInvalid("", err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"credential_id": c.CredentialID, "kid": c.Kid, "service": c.Service,
		"scopes": c.Scopes, "expires_at": c.ExpiresAt.UTC(), "token": c.Token})
}

// RotateBody is POST /control/credentials/{kid}/rotate (optional).
type RotateBody struct {
	TTLHours int `json:"ttl_hours"`
}

// rotateCredential issues a new credential for the same service with the
// same scopes; the old one keeps working until it is revoked.
func (s *Server) rotateCredential(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	if err := need(p, RoleAdmin); err != nil {
		writeError(w, r, err)
		return
	}
	var b RotateBody
	if len(body) > 0 {
		if e := decodeStrict(r, body, &b, ""); e != nil {
			writeError(w, r, e)
			return
		}
	}
	if b.TTLHours == 0 {
		b.TTLHours = 30 * 24
	}
	if b.TTLHours < 0 || b.TTLHours > 90*24 {
		writeError(w, r, errInvalid("/ttl_hours", "1 to 2160 hours"))
		return
	}
	old, err := s.DB.CredentialByKid(r.Context(), r.PathValue("kid"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	var scopes []string
	for _, sc := range old.Scopes {
		if !strings.HasPrefix(sc, "service:") {
			scopes = append(scopes, sc)
		}
	}
	c, err := control.IssueCredential(r.Context(), s.DB, old.Service, scopes, time.Duration(b.TTLHours)*time.Hour, p.ID)
	if err != nil {
		writeError(w, r, errInvalid("", err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"credential_id": c.CredentialID, "kid": c.Kid, "service": c.Service,
		"scopes": c.Scopes, "expires_at": c.ExpiresAt.UTC(), "token": c.Token, "replaces": old.Kid})
}

func (s *Server) revokeCredential(w http.ResponseWriter, r *http.Request, p *Principal, _ []byte) {
	if err := need(p, RoleAdmin); err != nil {
		writeError(w, r, err)
		return
	}
	kid := r.PathValue("kid")
	if err := s.DB.RevokeCredential(r.Context(), kid, p.ID); err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kid": kid, "revoked": true})
}

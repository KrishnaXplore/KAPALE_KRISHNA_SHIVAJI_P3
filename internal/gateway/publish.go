package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"p3/internal/control"
	"p3/internal/httpapi"
)

var randReader = rand.Reader

// publish is POST /control/drafts/{id}/publish (docs/database.md §5): the
// gate (four-eyes, a passing simulation of this exact checksum), then
// prepare on every replica, activation, and the pointer swap: the
// linearization point for admission.
func (g *Gateway) publish(w http.ResponseWriter, r *http.Request, p *httpapi.Principal, _ []byte) {
	key, e := httpapi.IdempotencyKey(r.Header)
	if e != nil {
		httpapi.WriteError(w, r, e)
		return
	}
	d, err := g.DB.GetDraft(r.Context(), r.PathValue("id"))
	if err != nil {
		httpapi.WriteError(w, r, err)
		return
	}
	if err := g.control.CheckPublish(r.Context(), d, p.ID); err != nil {
		httpapi.WriteError(w, r, err)
		return
	}
	sum := sha256.Sum256([]byte(p.ID + "\x00" + key))
	req := control.Request{PublishID: "pub-" + hex.EncodeToString(sum[:16]), RequestedBy: p.ID}
	if d.Kind == "rules" {
		req.Rules = d.Document
	} else {
		req.Catalog = d.Document
	}
	g.pubMu.Lock()
	defer g.pubMu.Unlock()
	pub := &control.Publisher{DB: g.DB, Hook: g.prepareAll}
	out, err := pub.Publish(r.Context(), req)
	if err != nil && out.State != "failed" {
		httpapi.WriteError(w, r, err)
		return
	}
	if out.State == "active" {
		if err := g.refreshPointer(r.Context()); err != nil {
			httpapi.WriteError(w, r, err)
			return
		}
	}
	status := http.StatusOK
	if out.State == "failed" {
		status = http.StatusConflict
	}
	httpapi.WriteJSON(w, status, map[string]any{"publish_id": out.PublishID, "state": out.State, "error": out.Error, "retry": out.Retry,
		"rule_version": out.Active.RuleVersion, "catalog_version": out.Active.CatalogVersion, "epoch": out.Active.Epoch, "draft_checksum": d.Checksum})
}

// prepareAll asks every replica to load and compile the versions and
// checks the checksums it reports. Any failure or timeout fails the publish.
func (g *Gateway) prepareAll(ctx context.Context, v control.Versions) error {
	body, _ := json.Marshal(httpapi.PrepareBody{RuleVersion: v.RuleVersion, CatalogVersion: v.CatalogVersion})
	hdr := http.Header{"Content-Type": {"application/json"}}
	httpapi.SetPrincipal(hdr, &httpapi.Principal{ID: httpapi.SystemGateway, Scope: httpapi.SystemGateway})
	errs := make([]error, len(g.Replicas))
	var wg sync.WaitGroup
	for i, base := range g.Replicas {
		wg.Add(1)
		go func(i int, base string) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, cmp(g.PrepareTimeout, 10*time.Second))
			defer cancel()
			resp, err := g.send(pctx, base, http.MethodPost, "/internal/prepare", "", hdr, body)
			if err != nil {
				errs[i] = fmt.Errorf("replica %s: %w", base, err)
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			if resp.StatusCode != http.StatusOK {
				errs[i] = fmt.Errorf("replica %s: prepare %d: %s", base, resp.StatusCode, raw)
				return
			}
			var got map[string]string
			if err := json.Unmarshal(raw, &got); err != nil {
				errs[i] = fmt.Errorf("replica %s: %w", base, err)
				return
			}
			if v.Rules != nil && got["rule_checksum"] != v.Rules.Checksum() {
				errs[i] = fmt.Errorf("replica %s: rule checksum %s, want %s", base, got["rule_checksum"], v.Rules.Checksum())
			}
			if v.Catalog != nil && got["catalog_checksum"] != v.Catalog.Checksum() {
				errs[i] = fmt.Errorf("replica %s: catalog checksum %s, want %s", base, got["catalog_checksum"], v.Catalog.Checksum())
			}
		}(i, base)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

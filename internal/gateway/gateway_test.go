package gateway_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"p3/internal/gateway"
	"p3/internal/httpapi"
	"p3/internal/observability"
	"p3/internal/postgres"
)

func TestCustomerIdentity(t *testing.T) {
	e := newEnv(t, envOpts{})
	till := e.till("till-b1", "B1")
	now := time.Now()
	good := gateway.Claims{Iss: "p3-customers", Sub: "cust-1", Aud: []string{"p3"}, Exp: now.Add(time.Hour).Unix()}
	mint := func(mut func(*gateway.Claims)) string {
		c := good
		mut(&c)
		return gateway.Mint(e.custKey, "c1", c)
	}
	b64 := base64.RawURLEncoding
	unsigned := func(alg string) string {
		h := b64.EncodeToString([]byte(`{"alg":"` + alg + `","kid":"c1"}`))
		cl, _ := json.Marshal(good)
		return h + "." + b64.EncodeToString(cl) + "."
	}
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	bad := map[string]string{
		"expired":     mint(func(c *gateway.Claims) { c.Exp = now.Add(-2 * time.Minute).Unix() }),
		"wrong aud":   mint(func(c *gateway.Claims) { c.Aud = []string{"other"} }),
		"wrong iss":   mint(func(c *gateway.Claims) { c.Iss = "evil" }),
		"not yet":     mint(func(c *gateway.Claims) { c.Nbf = now.Add(5 * time.Minute).Unix() }),
		"alg none":    unsigned("none"),
		"HS256":       unsigned("HS256") + b64.EncodeToString([]byte("sig")),
		"unknown kid": gateway.Mint(e.custKey, "nope", good),
		"wrong key":   gateway.Mint(otherKey, "c1", good),
		"garbage":     "a.b.c",
	}
	for name, tok := range bad {
		r := e.do(call{method: "POST", path: "/quotes", token: till, cust: tok, body: cart("B1", "burger:1")})
		if r.status != 401 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// Skew within 60 s is accepted.
	if r := e.do(call{method: "POST", path: "/quotes", token: till, body: cart("B1", "burger:1"),
		cust: mint(func(c *gateway.Claims) { c.Exp = now.Add(-30 * time.Second).Unix() })}); r.status != 201 {
		t.Errorf("within skew: %d %s", r.status, r.body)
	}

	// Another customer's quote → 403 customer_mismatch; anonymous both ways too.
	c1, c2 := e.customer("cust-1"), e.customer("cust-2")
	q := e.quote(till, c1, "B1", "burger:1")
	if r := e.redeem(till, c2, q, e.key()); r.status != 403 || r.code() != "customer_mismatch" {
		t.Errorf("other customer: %d %s", r.status, r.body)
	}
	if r := e.redeem(till, "", q, e.key()); r.status != 403 || r.code() != "customer_mismatch" {
		t.Errorf("anonymous redeeming a customer quote: %d %s", r.status, r.body)
	}
	anon := e.quote(till, "", "B1", "burger:1")
	if r := e.redeem(till, c1, anon, e.key()); r.status != 403 || r.code() != "customer_mismatch" {
		t.Errorf("customer redeeming an anonymous quote: %d %s", r.status, r.body)
	}
	if r := e.redeem(till, c1, q, e.key()); r.status != 200 {
		t.Errorf("own quote: %d %s", r.status, r.body)
	}
	// customer_id in the body, a client price.
	if r := e.do(call{method: "POST", path: "/quotes", token: till, body: `{"branch":"B1","channel":"app","customer_id":"cust-2","lines":[{"sku":"burger","qty":1}]}`}); r.status != 400 || r.code() != "invalid_request" {
		t.Errorf("customer_id: %d %s", r.status, r.body)
	}
	if r := e.do(call{method: "POST", path: "/quotes", token: till, body: `{"branch":"B1","channel":"app","lines":[{"sku":"burger","qty":1,"unit_price":1}]}`}); r.status != 400 || r.code() != "price_not_accepted" {
		t.Errorf("price: %d %s", r.status, r.body)
	}
	// The customer reaches the stored quote from the token.
	var cid string
	e.db.Pool.QueryRow(ctx, `SELECT coalesce(customer_id,'') FROM quotes WHERE quote_id=$1`, q).Scan(&cid) //nolint:errcheck
	if cid != "cust-1" {
		t.Errorf("stored customer %q", cid)
	}
}

// TestRoleMatrix calls every endpoint with every role (docs/phases/phase-6.md §1).
func TestRoleMatrix(t *testing.T) {
	e := newEnv(t, envOpts{})
	tillB1 := e.till("till-b1", "B1")
	tillB2 := e.till("till-b2", "B2")
	tillWeb := e.svc("till-web", "role:checkout.service", "branch:B1", "channel:web").Token
	refBr := e.svc("support-b1", "role:refund.branch", "branch:B1").Token
	refBr2 := e.svc("support-b2", "role:refund.branch", "branch:B2").Token
	refAny := e.svc("support-hq", "role:refund.any").Token
	tokens := map[string]string{
		"checkout":   tillB1,
		"refund.br":  refBr,
		"refund.any": refAny,
		"editor":     e.user("ed", "marketing.editor"),
		"publisher":  e.user("pub", "marketing.publisher"),
		"emergency":  e.user("em", "marketing.emergency"),
		"admin":      e.user("adm", "admin"),
		"none":       e.user("nobody"),
	}
	q := e.quote(tillB1, "", "B1", "burger:1")
	ord := e.order(tillB1, "", "B1")
	draft := e.do(call{method: "POST", path: "/control/drafts", token: tokens["editor"], body: map[string]any{"kind": "rules", "document": json.RawMessage(rulesDoc("R1"))}})
	if draft.status != 201 {
		t.Fatalf("draft: %d %s", draft.status, draft.body)
	}
	did := draft.json(t)["draft_id"].(string)
	cred := e.svc("victim", "role:checkout.service")

	type ep struct {
		name, method, path string
		body               any
		allowed            []string
	}
	refund := map[string]any{"units": []map[string]int{{"line": 0, "unit": 0}}}
	eps := []ep{
		{"quote", "POST", "/quotes", cart("B1", "burger:1"), []string{"checkout"}},
		{"replay", "GET", "/quotes/" + q + "/replay", nil, []string{"checkout", "admin"}},
		{"redeem", "POST", "/quotes/" + q + "/redeem", nil, []string{"checkout"}},
		{"refund", "POST", "/orders/" + ord + "/refunds", refund, []string{"checkout", "refund.br", "refund.any"}},
		{"draft create", "POST", "/control/drafts", map[string]any{"kind": "rules", "document": json.RawMessage(rulesDoc("R1"))}, []string{"editor"}},
		{"draft update", "PUT", "/control/drafts/" + did, map[string]any{"kind": "rules", "document": json.RawMessage(rulesDoc("R1"))}, []string{"editor"}},
		{"draft get", "GET", "/control/drafts/" + did, nil, []string{"editor", "publisher"}},
		{"validate", "POST", "/control/drafts/" + did + "/validate", nil, []string{"editor"}},
		{"simulate", "POST", "/control/drafts/" + did + "/simulate", nil, []string{"editor"}},
		{"publish", "POST", "/control/drafts/" + did + "/publish", nil, []string{"publisher"}},
		{"revoke", "POST", "/control/revocations/NOPE", map[string]string{"reason": "test"}, []string{"emergency"}},
		{"versions", "GET", "/control/versions", nil, []string{"editor", "publisher"}},
		{"version", "GET", "/control/versions/rules/1", nil, []string{"editor", "publisher"}},
		{"audit", "GET", "/control/audit", nil, []string{"admin"}},
		{"cred issue", "POST", "/control/credentials", map[string]any{"service": "x", "scopes": []string{}, "ttl_hours": 1}, []string{"admin"}},
		{"cred rotate", "POST", "/control/credentials/" + cred.Kid + "/rotate", nil, []string{"admin"}},
		{"cred revoke", "DELETE", "/control/credentials/nope", nil, []string{"admin"}},
	}
	for _, x := range eps {
		for role, tok := range tokens {
			r := e.do(call{method: x.method, path: x.path, token: tok, key: e.key(), body: x.body})
			allowed := false
			for _, a := range x.allowed {
				allowed = allowed || a == role
			}
			switch {
			case !allowed && r.status != 403:
				t.Errorf("%s as %s: %d, want 403 (%s)", x.name, role, r.status, r.body)
			case allowed && (r.status == 401 || r.status == 403 && r.code() == "forbidden" && x.name != "publish"):
				t.Errorf("%s as %s: %d, want allowed (%s)", x.name, role, r.status, r.body)
			}
		}
		if r := e.do(call{method: x.method, path: x.path, key: e.key(), body: x.body}); r.status != 401 {
			t.Errorf("%s unauthenticated: %d", x.name, r.status)
		}
	}

	// Refund ownership: own order, own branch, refund.any, another branch, another service.
	refundAs := func(tok, order string) int {
		return e.do(call{method: "POST", path: "/orders/" + order + "/refunds", token: tok, key: e.key(), body: refund}).status
	}
	for _, c := range []struct {
		name string
		tok  string
		want int
	}{
		{"own order", tillB1, 200},
		{"own branch", refBr, 200},
		{"refund.any", refAny, 200},
		{"another branch", refBr2, 403},
		{"another service", tillB2, 403},
	} {
		if got := refundAs(c.tok, e.order(tillB1, "", "B1")); got != c.want {
			t.Errorf("refund %s: %d, want %d", c.name, got, c.want)
		}
	}
	// Binding mismatches.
	if r := e.do(call{method: "POST", path: "/quotes", token: tillB1, body: cart("B2", "burger:1")}); r.status != 403 {
		t.Errorf("branch mismatch quote: %d", r.status)
	}
	if r := e.do(call{method: "POST", path: "/quotes", token: tillWeb, body: cart("B1", "burger:1")}); r.status != 403 {
		t.Errorf("channel mismatch quote: %d", r.status)
	}
	q2 := e.quote(tillB1, "", "B1", "burger:1")
	if r := e.redeem(tillWeb, "", q2, e.key()); r.status != 403 {
		t.Errorf("redeem by another service on the same branch: %d", r.status)
	}
	if r := e.do(call{method: "GET", path: "/quotes/" + q2 + "/replay", token: tillB2}); r.status != 404 {
		t.Errorf("replay of another caller's quote: %d", r.status)
	}
	if r := e.do(call{method: "GET", path: "/quotes/" + q2 + "/replay", token: tokens["admin"]}); r.status != 200 || r.json(t)["match"] != true {
		t.Errorf("admin replay: %d %s", r.status, r.body)
	}
	// /internal is never reachable through the gateway.
	if r := e.do(call{method: "POST", path: "/internal/prepare", token: tokens["admin"], body: map[string]int{}}); r.status != 404 {
		t.Errorf("internal route via gateway: %d", r.status)
	}
}

func TestCredentials(t *testing.T) {
	e := newEnv(t, envOpts{})
	admin := e.user("adm", "admin")
	old := e.svc("till-rot", "role:checkout.service", "branch:B1", "channel:app")

	// Quote and order with the old token.
	q := e.quote(old.Token, "", "B1", "burger:1")
	key := e.key()
	first := e.redeem(old.Token, "", q, key)
	if first.status != 200 {
		t.Fatalf("redeem: %d %s", first.status, first.body)
	}
	ord := first.json(t)["order"].(map[string]any)["order_id"].(string)

	// Rotate through the API.
	rot := e.do(call{method: "POST", path: "/control/credentials/" + old.Kid + "/rotate", token: admin, body: map[string]int{"ttl_hours": 2}})
	if rot.status != 201 {
		t.Fatalf("rotate: %d %s", rot.status, rot.body)
	}
	newTok := rot.json(t)["token"].(string)
	e.gw.Creds.Reload(ctx) //nolint:errcheck
	// Both work; the identity is the same service.
	for name, tok := range map[string]string{"old": old.Token, "new": newTok} {
		if r := e.do(call{method: "GET", path: "/quotes/" + q + "/replay", token: tok}); r.status != 200 {
			t.Errorf("%s token replay: %d %s", name, r.status, r.body)
		}
	}
	// An idempotent retry across the rotation returns the stored response.
	if again := e.redeem(newTok, "", q, key); again.status != 200 || !bytes.Equal(again.body, first.body) {
		t.Errorf("retry across rotation: %d, identical %v", again.status, bytes.Equal(again.body, first.body))
	}
	// A quote made with the old token is redeemed with the new one, the order refunded with it.
	q2 := e.quote(old.Token, "", "B1", "burger:1")
	if r := e.redeem(newTok, "", q2, e.key()); r.status != 200 {
		t.Errorf("redeem old quote with new token: %d %s", r.status, r.body)
	}
	if r := e.do(call{method: "POST", path: "/orders/" + ord + "/refunds", token: newTok, key: e.key(),
		body: map[string]any{"units": []map[string]int{{"line": 0, "unit": 0}}}}); r.status != 200 {
		t.Errorf("refund with new token: %d %s", r.status, r.body)
	}

	// Revocation takes effect via NOTIFY (no manual reload), well within 30 s.
	start := time.Now()
	if r := e.do(call{method: "DELETE", path: "/control/credentials/" + old.Kid, token: admin}); r.status != 200 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	took := eventually(t, 30*time.Second, func() bool {
		return e.do(call{method: "GET", path: "/quotes/" + q + "/replay", token: old.Token}).status == 401
	})
	t.Logf("revocation effective after %v (revoke call at +0, %v total)", took, time.Since(start))
	if r := e.do(call{method: "GET", path: "/quotes/" + q + "/replay", token: newTok}); r.status != 200 {
		t.Errorf("new token after revoking old: %d", r.status)
	}
	// A repeated revoke is a no-op with one audit row.
	e.do(call{method: "DELETE", path: "/control/credentials/" + old.Kid, token: admin})
	var n int
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='credential.revoke' AND subject=$1`, old.CredentialID).Scan(&n) //nolint:errcheck
	if n != 1 {
		t.Errorf("revoke audit rows: %d", n)
	}

	// Expired.
	exp := e.svc("till-exp", "role:checkout.service", "branch:B1", "channel:app")
	if _, err := e.db.Pool.Exec(ctx, `UPDATE credentials SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE kid=$1`, exp.Kid); err != nil {
		t.Fatal(err)
	}
	e.gw.Creds.Reload(ctx) //nolint:errcheck
	if r := e.do(call{method: "POST", path: "/quotes", token: exp.Token, body: cart("B1", "burger:1")}); r.status != 401 {
		t.Errorf("expired: %d", r.status)
	}
	// Wrong secret, malformed.
	for _, tok := range []string{"p3s_" + exp.Kid + "_deadbeef", "p3s_", "p3s_x", "notatoken"} {
		if r := e.do(call{method: "POST", path: "/quotes", token: tok, body: cart("B1", "burger:1")}); r.status != 401 {
			t.Errorf("token %q: %d", tok, r.status)
		}
	}
}

func TestReplicaSignatureRotation(t *testing.T) {
	// Replicas accept k1 and k2; a gateway signing with k2 works.
	e := newEnv(t, envOpts{gwKeys: [2]string{kid2}})
	till := e.till("till-b1", "B1")
	e.quote(till, "", "B1", "burger:1")
	// A replica called directly without the gateway's signature → 401.
	r := doURL(t, e.replicas[0].srv.URL, call{method: "POST", path: "/quotes", token: till, body: cart("B1", "burger:1")})
	if r.status != 401 || r.code() != "bad_signature" {
		t.Errorf("direct call: %d %s", r.status, r.body)
	}
}

func TestPublish(t *testing.T) {
	e := newEnv(t, envOpts{fourEyes: true})
	ed := e.user("ed", "marketing.editor")
	ed2 := e.user("ed2", "marketing.editor", "marketing.publisher")
	pub := e.user("pub", "marketing.publisher")
	newDraft := func(kind, doc string) string {
		r := e.do(call{method: "POST", path: "/control/drafts", token: ed, body: map[string]any{"kind": kind, "document": json.RawMessage(doc)}})
		if r.status != 201 {
			t.Fatalf("draft: %d %s", r.status, r.body)
		}
		return r.json(t)["draft_id"].(string)
	}
	publish := func(tok, id string) resp {
		return e.do(call{method: "POST", path: "/control/drafts/" + id + "/publish", token: tok, key: e.key()})
	}
	simulate := func(id string) map[string]any {
		r := e.do(call{method: "POST", path: "/control/drafts/" + id + "/simulate", token: ed})
		if r.status != 200 {
			t.Fatalf("simulate: %d %s", r.status, r.body)
		}
		return r.json(t)
	}
	d := newDraft("rules", rulesDoc("R1", "R2"))
	if r := e.do(call{method: "POST", path: "/control/drafts/" + d + "/publish", key: e.key()}); r.status != 401 {
		t.Errorf("unauthenticated: %d", r.status)
	}
	if r := publish(ed, d); r.status != 403 {
		t.Errorf("editor role: %d", r.status)
	}
	if r := publish(pub, d); r.status != 422 {
		t.Errorf("no simulation: %d %s", r.status, r.body)
	}
	// Simulating with no historical orders still produces a rate.
	sim := simulate(d)
	if sim["orders"].(float64) != 0 || sim["carts"].(float64) == 0 || sim["publishable"] != true {
		t.Errorf("empty-history simulation: %v", sim)
	}
	// A simulation of a different checksum does not count.
	if r := e.do(call{method: "PUT", path: "/control/drafts/" + d, token: ed, body: map[string]any{"kind": "rules", "document": json.RawMessage(rulesDoc("R1", "R3"))}}); r.status != 200 {
		t.Fatalf("update: %d", r.status)
	}
	if r := publish(pub, d); r.status != 422 {
		t.Errorf("stale simulation: %d %s", r.status, r.body)
	}
	simulate(d)
	// Four-eyes: an editor of the draft cannot publish it.
	e.do(call{method: "PUT", path: "/control/drafts/" + d, token: ed2, body: map[string]any{"kind": "rules", "document": json.RawMessage(rulesDoc("R1", "R3"))}})
	if r := publish(ed2, d); r.status != 403 {
		t.Errorf("four-eyes: %d %s", r.status, r.body)
	}
	// Budget-error rate above 0.1 %: forge a failing simulation for the checksum.
	var sum string
	e.db.Pool.QueryRow(ctx, `SELECT checksum FROM drafts WHERE draft_id=$1`, d).Scan(&sum) //nolint:errcheck
	bad := postgres.Simulation{DraftID: d, Checksum: sum, Carts: 100, BudgetErrors: 2, Result: []byte(`{"publishable":false,"budget_error_rate":0.02,"carts":100}`)}
	if err := e.db.SaveSimulation(ctx, bad, "test"); err != nil {
		t.Fatal(err)
	}
	if r := publish(pub, d); r.status != 422 {
		t.Errorf("rate over 0.1%%: %d %s", r.status, r.body)
	}
	simulate(d)
	before := e.gw.Active().Epoch
	r := publish(pub, d)
	if r.status != 200 || r.json(t)["state"] != "active" {
		t.Fatalf("publish: %d %s", r.status, r.body)
	}
	if e.gw.Active().Epoch <= before {
		t.Errorf("gateway pointer not swapped")
	}
	// The next quote is stamped with the new version.
	till := e.till("till-b1", "B1")
	qr := e.do(call{method: "POST", path: "/quotes", token: till, body: cart("B1", "burger:1")})
	if got := int64(qr.json(t)["rule_version"].(float64)); got != e.gw.Active().RuleVersion {
		t.Errorf("stamped rule version %d, active %d", got, e.gw.Active().RuleVersion)
	}

	// A catalog draft missing a SKU used by a historical order reports it.
	e.order(till, "", "B1")
	cd := newDraft("catalog", `{"schema_version":1,"timezone":"Europe/London","items":[{"sku":"cola","category":"drink","brand":"x","prices":[{"branch":"B1","unit_price":300}]}]}`)
	cs := simulate(cd)
	if cs["publishable"] != false || cs["missing_skus"] == nil {
		t.Errorf("catalog draft missing a SKU: %v", cs)
	}

	// Prepare failing on one replica leaves the active version unchanged.
	fail := func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/internal/prepare" {
			http.Error(w, `{"error":{"code":"boom"}}`, 500)
			return false
		}
		return true
	}
	e.replicas[1].gate.Store(&fail)
	d3 := newDraft("rules", rulesDoc("R1", "R4"))
	simulate(d3)
	active := *e.gw.Active()
	r = publish(pub, d3)
	if r.status != 409 || r.json(t)["state"] != "failed" {
		t.Errorf("prepare failure: %d %s", r.status, r.body)
	}
	if a, _ := e.db.ActivePointer(ctx); a.Epoch != active.Epoch {
		t.Errorf("active changed after a failed prepare")
	}
	e.fiveHund.Add(-1) // the injected 500 above
	// A prepare timeout behaves the same.
	slow := func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/internal/prepare" {
			time.Sleep(3 * time.Second)
		}
		return true
	}
	e.replicas[1].gate.Store(&slow)
	d4 := newDraft("rules", rulesDoc("R1", "R5"))
	simulate(d4)
	if r := publish(pub, d4); r.status != 409 {
		t.Errorf("prepare timeout: %d %s", r.status, r.body)
	}
	e.replicas[1].gate.Store(nil)

	// Audit: one row per publish and per revoke.
	em := e.user("em", "marketing.emergency")
	for i := 0; i < 2; i++ {
		if r := e.do(call{method: "POST", path: "/control/revocations/R2", token: em, key: e.key(), body: map[string]string{"reason": "oops"}}); r.status != 200 {
			t.Errorf("revoke: %d %s", r.status, r.body)
		}
	}
	var revokes, publishes, okPublishes int
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='revoke' AND subject LIKE 'R2:%'`).Scan(&revokes) //nolint:errcheck
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='publish'`).Scan(&publishes)                      //nolint:errcheck
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM publish_requests WHERE state='active'`).Scan(&okPublishes)               //nolint:errcheck
	if revokes != 1 {
		t.Errorf("revoke audit rows: %d", revokes)
	}
	if publishes != okPublishes {
		t.Errorf("publish audit rows %d, active publishes %d", publishes, okPublishes)
	}
}

func TestRetries(t *testing.T) {
	e := newEnv(t, envOpts{})
	till := e.till("till-b1", "B1")
	// A replica dies mid-request (connection dropped, no response): the
	// gateway retries the quote on the other replica with the same stamp.
	var once sync.Once
	var killed bool
	kill := func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/quotes" {
			return true
		}
		first := false
		once.Do(func() { first = true })
		if !first {
			return true
		}
		killed = true
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return false
		}
		c.Close()
		return false
	}
	for _, r := range e.replicas {
		r.gate.Store(&kill)
	}
	r := e.do(call{method: "POST", path: "/quotes", token: till, key: "quote-key-1", body: cart("B1", "burger:1")})
	if !killed || r.status != 201 {
		t.Fatalf("quote after a dropped replica: killed %v, %d %s", killed, r.status, r.body)
	}
	var n int
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM quotes`).Scan(&n) //nolint:errcheck
	if n != 1 {
		t.Errorf("quotes stored: %d", n)
	}
	// Same Idempotency-Key → same request ID → same quote.
	again := e.do(call{method: "POST", path: "/quotes", token: till, key: "quote-key-1", body: cart("B1", "burger:1")})
	if again.json(t)["quote_id"] != r.json(t)["quote_id"] {
		t.Errorf("retry with the same key made a new quote")
	}

	// A redeem whose connection drops after the replica committed: the
	// retry returns byte-identical bodies and one order.
	q := e.quote(till, "", "B1", "burger:1")
	var once2 sync.Once
	drop := func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/redeem") {
			return true
		}
		first := false
		once2.Do(func() { first = true })
		if !first {
			return true
		}
		// Let the replica handle it fully, then drop the connection.
		rec := &discard{h: http.Header{}}
		e.replicaHandler(r, rec)
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return false
		}
		c.Close()
		return false
	}
	for _, r := range e.replicas {
		r.gate.Store(&drop)
	}
	key := e.key()
	r1 := e.redeem(till, "", q, key)
	r2 := e.redeem(till, "", q, key)
	if r1.status != 200 || !bytes.Equal(r1.body, r2.body) {
		t.Errorf("redeem retry: %d/%d identical %v", r1.status, r2.status, bytes.Equal(r1.body, r2.body))
	}
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM orders WHERE quote_id=$1`, q).Scan(&n) //nolint:errcheck
	if n != 1 {
		t.Errorf("orders: %d", n)
	}
}

type discard struct {
	h    http.Header
	code int
	buf  bytes.Buffer
}

func (d *discard) Header() http.Header         { return d.h }
func (d *discard) Write(b []byte) (int, error) { return d.buf.Write(b) }
func (d *discard) WriteHeader(c int)           { d.code = c }

// replicaHandler runs the request on replica 0's handler without its gate.
func (e *env) replicaHandler(r *http.Request, w http.ResponseWriter) {
	g := e.replicas[0].gate.Swap(nil)
	defer e.replicas[0].gate.Store(g)
	req, _ := http.NewRequest(r.Method, e.replicas[0].srv.URL+r.URL.RequestURI(), r.Body)
	req.Header = r.Header.Clone()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Error(err)
		return
	}
	res.Body.Close()
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.gw.Limits.User = gateway.Limit{Rate: 5, Burst: 10}
	noisy, quiet := e.user("noisy", "marketing.editor"), e.user("quiet", "marketing.editor")
	var limited []time.Duration
	for i := 0; i < 30; i++ {
		s := time.Now()
		r := e.do(call{method: "GET", path: "/control/versions", token: noisy})
		if r.status == 429 {
			limited = append(limited, time.Since(s))
			if r.hdr.Get("Retry-After") == "" || r.code() != "rate_limited" {
				t.Errorf("429 without Retry-After or code: %s", r.body)
			}
		}
	}
	if len(limited) < 15 {
		t.Errorf("only %d of 30 limited", len(limited))
	}
	if r := e.do(call{method: "GET", path: "/control/versions", token: quiet}); r.status != 200 {
		t.Errorf("other principal: %d", r.status)
	}
	t.Logf("429s: %d, first %v", len(limited), limited[0])
}

func TestRoutesMatchGateway(t *testing.T) {
	// Every public gateway route is served by a replica route.
	e := newEnv(t, envOpts{replicas: 1})
	rep := map[string]bool{}
	for _, r := range (&httpapi.Server{}).Routes() {
		rep[r] = true
	}
	for _, r := range e.gw.Routes() {
		if strings.HasSuffix(r, "/publish") {
			continue // orchestrated by the gateway
		}
		if !rep[r] {
			t.Errorf("gateway route %s has no replica route", r)
		}
	}
	_ = fmt.Sprint
}

func TestGatewayObservabilityAndDraining(t *testing.T) {
	e := newEnv(t, envOpts{})
	reg := observability.NewRegistry(true)
	var draining atomic.Bool
	e.gw.Obs = reg
	e.gw.Draining = &draining

	if r := e.do(call{method: "GET", path: "/readyz"}); r.status != 200 {
		t.Fatalf("readyz before drain: %d %s", r.status, r.body)
	}
	draining.Store(true)
	if r := e.do(call{method: "GET", path: "/readyz"}); r.status != 503 || r.code() != "not_ready" {
		t.Fatalf("readyz while draining: %d %s", r.status, r.body)
	}
	draining.Store(false)

	till := e.till("till-b1", "B1")
	if r := e.do(call{method: "POST", path: "/quotes", token: till, body: cart("B1", "burger:1")}); r.status != 201 {
		t.Fatalf("quote: %d %s", r.status, r.body)
	}

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		"p3_stage_gateway_admit_seconds_count 1",
		"p3_stage_end_to_end_seconds_count 1",
		`p3_http_responses_total{route="POST /quotes",status="201",code="ok"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in metrics:\n%s", want, out)
		}
	}
}

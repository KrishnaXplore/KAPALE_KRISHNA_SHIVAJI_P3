import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';

// Configuration via environment variables:
//   GATEWAY_URL      Base URL of the gateway (default: http://127.0.0.1:8080)
//   RATE             Arrival rate in req/s (default: 200)
//   DURATION         Test duration (default: 5m)
//   WORKLOAD         representative | dense | both (default: representative)
//   DENSE_RATE       Arrival rate for dense-overlap scenario (default: RATE)
//   DENSE_DURATION   Duration for dense-overlap scenario (default: 1m)
//   TOKENS           JSON array or comma-separated list of >= 4 service tokens
//   CUSTOMER_TOKENS  JSON array or comma-separated list of customer JWTs
//   REDEEM_SHARE     Fraction of quotes to redeem (default: 0.30)
//   REPLAY_SHARE     Fraction of quotes to replay (default: 0.10)
//   PUBLISH_MID_LOAD Set to "true" or "1" to run a mid-load draft+simulate+publish
//   PUBLISH_AT       startTime for mid-load publish scenario (default: 30s)
//   EDITOR_TOKEN     SSO/service token with role:editor (for PUBLISH_MID_LOAD)
//   PUBLISHER_TOKEN  SSO/service token with role:publisher (different principal, four-eyes)

const GATEWAY_URL = __ENV.GATEWAY_URL || 'http://127.0.0.1:8080';
const RATE = Number(__ENV.RATE || 200);
const DURATION = __ENV.DURATION || '5m';
const WORKLOAD = (__ENV.WORKLOAD || 'representative').toLowerCase();
const DENSE_RATE = Number(__ENV.DENSE_RATE || RATE);
const DENSE_DURATION = __ENV.DENSE_DURATION || '1m';
const REDEEM_SHARE = Number(__ENV.REDEEM_SHARE || 0.30);
const REPLAY_SHARE = Number(__ENV.REPLAY_SHARE || 0.10);
const PUBLISH_MID_LOAD = __ENV.PUBLISH_MID_LOAD === 'true' || __ENV.PUBLISH_MID_LOAD === '1';
const PUBLISH_AT = __ENV.PUBLISH_AT || '30s';

function parseTokenList(raw, fallback) {
  if (!raw || raw.trim() === '') {
    return fallback ? [fallback] : [];
  }
  const trimmed = raw.trim();
  if (trimmed.startsWith('[')) {
    return JSON.parse(trimmed);
  }
  return trimmed.split(',').map((s) => s.trim()).filter(Boolean);
}

const SERVICE_TOKENS = parseTokenList(__ENV.TOKENS, __ENV.TOKEN || '');
const CUSTOMER_TOKENS = parseTokenList(__ENV.CUSTOMER_TOKENS, __ENV.CUSTOMER_TOKEN || '');

// Custom metrics: 503 search_budget_exceeded is a documented outcome on unproven
// carts and is tracked separately from unexpected errors.
export const budgetExceededCount = new Counter('budget_exceeded_count');
export const budgetExceededRate = new Rate('budget_exceeded_rate');
export const unexpectedErrorCount = new Counter('unexpected_error_count');
export const unexpectedErrorRate = new Rate('unexpected_error_rate');
export const rateLimitedCount = new Counter('rate_limited_count');
export const versionChanges = new Counter('quote_rule_version_seen');

export const quoteDuration = new Trend('quote_duration', true);
export const redeemDuration = new Trend('redeem_duration', true);
export const replayDuration = new Trend('replay_duration', true);
export const publishDuration = new Trend('publish_duration', true);

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 299 }, 409, 503));

function buildScenarios() {
  const scenarios = {};
  const preVUs = Number(__ENV.PRE_VUS || 50);
  const maxVUs = Number(__ENV.MAX_VUS || 300);

  if (WORKLOAD === 'representative' || WORKLOAD === 'both') {
    scenarios.representative = {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: preVUs,
      maxVUs: maxVUs,
      exec: 'runRepresentative',
    };
  }

  if (WORKLOAD === 'dense' || WORKLOAD === 'both') {
    scenarios.dense_overlap = {
      executor: 'constant-arrival-rate',
      rate: DENSE_RATE,
      timeUnit: '1s',
      duration: DENSE_DURATION,
      preAllocatedVUs: preVUs,
      maxVUs: maxVUs,
      startTime: WORKLOAD === 'both' ? DURATION : '0s',
      exec: 'runDense',
    };
  }

  if (PUBLISH_MID_LOAD) {
    scenarios.publish_mid_load = {
      executor: 'per-vu-iterations',
      vus: 1,
      iterations: 1,
      startTime: PUBLISH_AT,
      exec: 'runMidLoadPublish',
    };
  }

  return scenarios;
}

export const options = {
  scenarios: buildScenarios(),
  thresholds: {
    unexpected_error_rate: ['rate<0.01'],
  },
};

function pickServiceToken(iter) {
  if (SERVICE_TOKENS.length === 0) {
    throw new Error('TOKENS (or TOKEN) env var must provide at least one service token');
  }
  return SERVICE_TOKENS[iter % SERVICE_TOKENS.length];
}

function pickCustomerToken(iter) {
  if (CUSTOMER_TOKENS.length === 0) {
    return '';
  }
  return CUSTOMER_TOKENS[iter % CUSTOMER_TOKENS.length];
}

function makeCart(iter, dense) {
  // Representative 30-line cart over 6 categories (always including c00 drinks)
  // matching harness/generator/pricing.go SKUs (c00-s0 .. c39-s9).
  const cats = dense
    ? ['c00', 'c01', 'c02', 'c03', 'c04', 'c05']
    : [
        'c00',
        `c${String(1 + ((iter * 3) % 39)).padStart(2, '0')}`,
        `c${String(1 + ((iter * 7) % 39)).padStart(2, '0')}`,
        `c${String(1 + ((iter * 11) % 39)).padStart(2, '0')}`,
        `c${String(1 + ((iter * 13) % 39)).padStart(2, '0')}`,
        `c${String(1 + ((iter * 17) % 39)).padStart(2, '0')}`,
      ];
  const lines = [];
  for (let i = 0; i < 30; i++) {
    const cat = cats[i % cats.length];
    const skuIdx = dense ? (i % 3) : ((iter + i) % 10);
    const qty = 1 + ((iter + i) % 3);
    lines.push({ sku: `${cat}-s${skuIdx}`, qty });
  }
  return JSON.stringify({
    branch: 'B00',
    channel: 'app',
    lines,
  });
}

function isBudgetExceeded(res) {
  if (res.status !== 503) {
    return false;
  }
  try {
    const body = res.json();
    return body && body.error && body.error.code === 'search_budget_exceeded';
  } catch (_) {
    return false;
  }
}

function recordOutcome(res, allowedStatuses) {
  if (isBudgetExceeded(res)) {
    budgetExceededCount.add(1);
    budgetExceededRate.add(true);
    unexpectedErrorRate.add(false);
    return 'budget_exceeded';
  }
  budgetExceededRate.add(false);

  if (res.status === 429) {
    rateLimitedCount.add(1);
    unexpectedErrorCount.add(1);
    unexpectedErrorRate.add(true);
    return 'rate_limited';
  }

  if (allowedStatuses.includes(res.status)) {
    unexpectedErrorRate.add(false);
    return 'ok';
  }

  unexpectedErrorCount.add(1);
  unexpectedErrorRate.add(true);
  return 'error';
}

function executeIteration(dense) {
  const iter = __ITER + __VU * 1000000;
  const svcTok = pickServiceToken(iter);
  const custTok = pickCustomerToken(iter);

  const headers = {
    'Content-Type': 'application/json',
    Authorization: `Bearer ${svcTok}`,
    'Idempotency-Key': `k6-q-${__VU}-${__ITER}-${Date.now()}`,
  };
  if (custTok !== '') {
    headers['X-Customer-Token'] = custTok;
  }

  const qRes = http.post(`${GATEWAY_URL}/quotes`, makeCart(iter, dense), {
    headers,
    tags: { route: 'quotes', workload: dense ? 'dense' : 'representative' },
  });
  quoteDuration.add(qRes.timings.duration);

  const qOutcome = recordOutcome(qRes, [200, 201]);
  if (qOutcome !== 'ok') {
    return;
  }

  let quoteBody;
  try {
    quoteBody = qRes.json();
  } catch (_) {
    unexpectedErrorCount.add(1);
    return;
  }
  const quoteId = quoteBody && quoteBody.quote_id;
  if (!quoteId) {
    return;
  }
  if (quoteBody.rule_version !== undefined) {
    versionChanges.add(1, { rule_version: String(quoteBody.rule_version) });
  }

  const selector = (iter % 100) / 100;
  if (selector < REDEEM_SHARE) {
    const rHeaders = {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${svcTok}`,
      'Idempotency-Key': `k6-r-${__VU}-${__ITER}-${Date.now()}`,
    };
    if (custTok !== '') {
      rHeaders['X-Customer-Token'] = custTok;
    }
    const rRes = http.post(`${GATEWAY_URL}/quotes/${quoteId}/redeem`, '{}', {
      headers: rHeaders,
      tags: { route: 'redeem' },
    });
    redeemDuration.add(rRes.timings.duration);
    recordOutcome(rRes, [200, 409]);
  } else if (selector < REDEEM_SHARE + REPLAY_SHARE) {
    const repRes = http.get(`${GATEWAY_URL}/quotes/${quoteId}/replay`, {
      headers: { Authorization: `Bearer ${svcTok}` },
      tags: { route: 'replay' },
    });
    replayDuration.add(repRes.timings.duration);
    const repOutcome = recordOutcome(repRes, [200]);
    if (repOutcome === 'ok') {
      check(repRes, {
        'replay match=true': (r) => r.json('match') === true,
      });
    }
  }
}

export function runRepresentative() {
  executeIteration(false);
}

export function runDense() {
  executeIteration(true);
}

export function runMidLoadPublish() {
  const editorTok = __ENV.EDITOR_TOKEN || '';
  const pubTok = __ENV.PUBLISHER_TOKEN || '';
  if (!editorTok || !pubTok) {
    throw new Error('PUBLISH_MID_LOAD requires EDITOR_TOKEN and PUBLISHER_TOKEN');
  }

  const draftPayload = JSON.stringify({
    kind: 'rules',
    document: {
      schema_version: 1,
      rules: [
        {
          id: `K6_PUB_${Date.now()}`,
          name: 'k6 mid-load publish',
          availability: { branches: ['B00'] },
          pattern: [
            { slot: 'item', select: { category: { in: ['c00'] } }, qty: 1, role: 'target', pick: 'any' },
          ],
          benefit: { type: 'percent_off', slot: 'item', basis_points: 500 },
          policy: { priority: 1 },
        },
      ],
    },
  });

  const createRes = http.post(`${GATEWAY_URL}/control/drafts`, draftPayload, {
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${editorTok}`,
    },
    tags: { route: 'draft_create' },
  });
  check(createRes, { 'draft created': (r) => r.status >= 200 && r.status < 300 });
  const draftId = createRes.json('draft_id') || createRes.json('id');
  if (!draftId) {
    unexpectedErrorCount.add(1);
    return;
  }

  const simRes = http.post(`${GATEWAY_URL}/control/drafts/${draftId}/simulate`, '{}', {
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${editorTok}`,
    },
    tags: { route: 'draft_simulate' },
  });
  check(simRes, { 'draft simulated': (r) => r.status >= 200 && r.status < 300 });

  sleep(0.5);

  const pubRes = http.post(`${GATEWAY_URL}/control/drafts/${draftId}/publish`, '{}', {
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${pubTok}`,
      'Idempotency-Key': `k6-pub-${draftId}`,
    },
    tags: { route: 'draft_publish' },
  });
  publishDuration.add(pubRes.timings.duration);
  check(pubRes, { 'draft published': (r) => r.status >= 200 && r.status < 300 });
}

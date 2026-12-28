// The load of failure test F7 (blueprint §10, R62): point lookups at a steady
// 100 req/s for 2 minutes, while scripts/fail/F7.sh crashes the server with
// /admin/crash.
//
// The summary records the errors, when the first one came back, and when the
// first success came back among requests sent after that error: the difference
// is the recovery time. A request already answered when the server died, and
// still on its way, does not count as recovery.
import http from 'k6/http';
import { Trend } from 'k6/metrics';
import { randomSeed } from 'k6';
import { BASE, countStatus, meta, randomIP, randomT, startRun, summarise } from './lib.js';

randomSeed(42 + __VU);

const BUCKET_MS = 100;
const RUN_S = 120;
const TIMEOUT_S = 10;
// Requests are sent for RUN_S; a few buckets more for a late start.
const BUCKETS = ((RUN_S + TIMEOUT_S) * 1000) / BUCKET_MS;

const errorAt = new Trend('f7_error_at_ms'); // when a failure came back
// When a success came back, filed under the bucket it was sent in.
const okDone = new Trend('f7_ok_done_ms');

export const options = {
  discardResponseBodies: true,
  summaryTrendStats: ['count', 'min', 'avg', 'med', 'p(95)', 'p(99)', 'max'],
  setupTimeout: '120s',
  // None of these can fail; they make k6 keep a sub-metric per bucket.
  thresholds: Object.fromEntries(
    Array.from({ length: BUCKETS }, (_, b) => [`f7_ok_done_ms{sent:${b}}`, ['max>=0']]),
  ),
  scenarios: {
    load: {
      executor: 'constant-arrival-rate',
      rate: 100,
      timeUnit: '1s',
      duration: `${RUN_S}s`,
      preAllocatedVUs: 100,
      maxVUs: 1200, // requests wait while the server restarts
    },
  },
};

export function setup() {
  const run = startRun();
  meta(); // wake the service before the clock of the load starts
  run.loadStartMs = Date.now();
  return run;
}

export default function (data) {
  const sent = Date.now() - data.loadStartMs;
  const res = http.get(`${BASE}/v1/lookup?ip=${randomIP()}&t=${randomT()}`, {
    tags: { name: '/v1/lookup' },
    timeout: `${TIMEOUT_S}s`,
  });
  const done = Date.now() - data.loadStartMs;
  countStatus(res);
  if (res.status === 200) okDone.add(done, { sent: String(Math.floor(sent / BUCKET_MS)) });
  else errorAt.add(done);
}

function outage(data) {
  const base = data.setup_data ? data.setup_data.loadStartMs : 0;
  const at = (ms) => (ms === null ? null : new Date(base + ms).toISOString());
  const errors = data.metrics.f7_error_at_ms;
  const count = errors ? errors.values.count : 0;
  const first = count ? errors.values.min : null;
  let recovered = null;
  for (const name of Object.keys(data.metrics)) {
    const m = name.match(/^f7_ok_done_ms\{sent:(\d+)\}$/);
    if (!m) continue;
    const v = data.metrics[name].values;
    delete data.metrics[name];
    if (first === null || !v.count || Number(m[1]) * BUCKET_MS < first) continue;
    if (recovered === null || v.min < recovered) recovered = v.min;
  }
  return {
    f7: {
      bucket_ms: BUCKET_MS,
      errors: count,
      load_start: at(0),
      first_error: at(first),
      last_error: at(count ? errors.values.max : null),
      first_success_after_first_error: at(recovered),
      recovery_seconds: recovered === null ? null : (recovered - first) / 1000,
    },
  };
}

export function handleSummary(data) {
  return summarise('f7', data, outage(data), true);
}

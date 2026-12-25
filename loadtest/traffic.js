// The traffic of smoke.js and mixed.js: point and bulk queries, forced swaps
// and /metrics scrapes. Every response is counted by status, and by the
// generation that answered in each 5-second bucket (R73).
import http from 'k6/http';
import { Counter, Trend } from 'k6/metrics';
import { BASE, auth, countStatus, meta, randomIP, randomT, startRun } from './lib.js';

const byGeneration = new Counter('responses_by_generation');
const goroutines = new Trend('server_goroutines');
const heapBytes = new Trend('server_heap_bytes');
const gcPause = new Trend('server_gc_pause_p99_ms');
const swapOK = new Counter('swap_ok');
const swapConflict = new Counter('swap_conflict'); // 409: a poll was running
const swapFailed = new Counter('swap_failed');
const swapTime = new Trend('swap_duration_ms');
const scrapeFailed = new Counter('scrape_failed');

const BUCKET_MS = 5000;
// gen_offset is a response's generation relative to the one served at the
// start. Thresholds select tags that are fixed before the test starts, and the
// generation itself is not known then.
const OFFSETS = ['-1', '0', '1', '2', 'other', 'none'];

export function setup() {
  const run = startRun();
  run.baseGen = meta().generation;
  // Zeroes, so that these appear in the summary when nothing adds to them.
  for (const c of [swapOK, swapConflict, swapFailed, scrapeFailed]) c.add(0);
  return run;
}

// thresholds makes k6 keep a sub-metric for every bucket of a run of seconds,
// and for each scenario's latency. None of them can fail.
export function thresholds(seconds, scenarios) {
  const t = {};
  for (const s of scenarios) t[`http_req_duration{scenario:${s}}`] = ['max>=0'];
  for (let b = 0; b * BUCKET_MS < seconds * 1000; b++) {
    for (const o of OFFSETS) t[`responses_by_generation{gen_offset:${o},bucket:${b}}`] = ['count>=0'];
  }
  return t;
}

export const summaryTrendStats = ['count', 'min', 'avg', 'med', 'p(95)', 'p(99)', 'max'];

function count(res, data) {
  countStatus(res);
  const gen = res.headers['X-Generation'] || 'none';
  let offset = 'none';
  if (gen !== 'none') {
    const d = Number(gen) - data.baseGen;
    offset = d >= -1 && d <= 2 ? String(d) : 'other';
  }
  byGeneration.add(1, {
    gen,
    gen_offset: offset,
    bucket: String(Math.floor((Date.now() - data.startMs) / BUCKET_MS)),
  });
}

export function point(data) {
  const res = http.get(`${BASE}/v1/lookup?ip=${randomIP()}&t=${randomT()}`, {
    tags: { name: '/v1/lookup' },
    timeout: '10s',
  });
  count(res, data);
}

export function enrich(data, body) {
  const res = http.post(`${BASE}/v1/enrich`, body, {
    headers: { 'Content-Type': 'application/json' },
    tags: { name: '/v1/enrich' },
    timeout: '20s',
  });
  count(res, data);
}

export function swap() {
  const res = http.post(`${BASE}/admin/swap`, null, { headers: auth(), tags: { name: '/admin/swap' }, timeout: '30s' });
  swapTime.add(res.timings.duration);
  if (res.status === 200) swapOK.add(1);
  else if (res.status === 409) swapConflict.add(1);
  else {
    swapFailed.add(1);
    console.warn(`/admin/swap answered ${res.status}`);
  }
}

export function scrape() {
  const res = http.get(`${BASE}/metrics`, {
    headers: auth(),
    responseType: 'text',
    tags: { name: '/metrics' },
    timeout: '10s',
  });
  if (res.status !== 200) {
    scrapeFailed.add(1);
    return;
  }
  const r = res.json('runtime');
  goroutines.add(r.goroutines);
  heapBytes.add(r.heap_bytes);
  gcPause.add(r.gc_pause_p99_ms);
}

// generationTable folds the responses_by_generation sub-metrics into one row a
// bucket, with real generation numbers, and drops them from data.metrics.
export function generationTable(data) {
  const base = data.setup_data ? data.setup_data.baseGen : 0;
  const rows = {};
  for (const name of Object.keys(data.metrics)) {
    const m = name.match(/^responses_by_generation\{gen_offset:([^,]+),bucket:(\d+)\}$/);
    if (!m) continue;
    const n = data.metrics[name].values.count;
    delete data.metrics[name];
    if (!n) continue;
    const gen = m[1] === 'none' || m[1] === 'other' ? m[1] : String(base + Number(m[1]));
    const t = (Number(m[2]) * BUCKET_MS) / 1000;
    rows[t] = rows[t] || { t_s: t, counts: {} };
    rows[t].counts[gen] = n;
  }
  return {
    base_generation: base || null,
    generation_by_bucket: Object.values(rows).sort((a, b) => a.t_s - b.t_s),
  };
}

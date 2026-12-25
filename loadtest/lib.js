// Shared by smoke.js, mixed.js and cold.js (blueprint §10).
//
// Runs as the Cloud Run job k6-load in us-central1. Environment:
//   RR_URL            the service URL
//   RR_CLIENT_REGION  us-central1; checked against the metadata server
//   RR_ADMIN_TOKEN    from Secret Manager; never logged or put in a summary
//   BUCKET            summaries go to gs://$BUCKET/results/load/
//   RR_LOCAL=1        a run outside Google Cloud (script development only):
//                     no region check, no upload, labelled "local"
import exec from 'k6/execution';
import http from 'k6/http';
import { Counter } from 'k6/metrics';

export const BASE = String(__ENV.RR_URL || '').replace(/\/+$/, '');
export const LOCAL = __ENV.RR_LOCAL === '1';
const REGION = String(__ENV.RR_CLIENT_REGION || '');
const CLIENT = 'Cloud Run job k6-load';
const METADATA = 'http://metadata.google.internal/computeMetadata/v1/instance';

// Query responses by status. Every response adds to all five, so that each
// appears in the summary even when its count is zero.
const status2xx = new Counter('status_2xx');
const status429 = new Counter('status_429');
const status4xx = new Counter('status_4xx_other');
const status5xx = new Counter('status_5xx');
const statusNone = new Counter('status_0'); // no response: timeout, reset

export function countStatus(res) {
  const s = res.status;
  status2xx.add(s >= 200 && s < 300 ? 1 : 0);
  status429.add(s === 429 ? 1 : 0);
  status4xx.add(s >= 400 && s < 500 && s !== 429 ? 1 : 0);
  status5xx.add(s >= 500 ? 1 : 0);
  statusNone.add(s === 0 ? 1 : 0);
}

export function auth() {
  return { Authorization: `Bearer ${__ENV.RR_ADMIN_TOKEN}` };
}

function metadata(path) {
  return http.get(`${METADATA}/${path}`, {
    headers: { 'Metadata-Flavor': 'Google' },
    responseType: 'text',
    timeout: '10s',
    tags: { name: 'metadata' },
  });
}

// startRun is the first thing every setup() does. It refuses to run from
// anywhere but RR_CLIENT_REGION: latency measured from elsewhere would not
// describe the server (G8).
export function startRun() {
  if (!BASE) exec.test.abort('RR_URL is not set');
  if (LOCAL) return { startMs: Date.now(), regionMeasured: 'local' };
  const res = metadata('region'); // projects/<number>/regions/<region>
  const measured = res.status === 200 ? String(res.body).trim().split('/').pop() : '';
  if (REGION !== 'us-central1' || measured !== REGION) {
    exec.test.abort(`client region: RR_CLIENT_REGION="${REGION}", metadata server says "${measured}"`);
  }
  return { startMs: Date.now(), regionMeasured: measured };
}

// meta is GET /v1/meta. It wakes the service, so cold.js must not call it.
export function meta() {
  const res = http.get(`${BASE}/v1/meta`, { responseType: 'text', timeout: '60s', tags: { name: 'meta' } });
  if (res.status !== 200) exec.test.abort(`/v1/meta answered ${res.status}`);
  return res.json();
}

const DAY = 86400;

// randomT is a time inside the served 28-day window, worked out from the clock
// (init code cannot ask the server): 1 to 21 days ago.
export function randomT() {
  return Math.floor(Date.now() / 1000) - DAY - Math.floor(Math.random() * 20 * DAY);
}

// randomIP is a random public-looking IPv4 address. Some are in no announced
// prefix, as real queries are.
export function randomIP() {
  const octet = (n) => Math.floor(Math.random() * n);
  let a = 1 + octet(223);
  while (a === 10 || a === 127) a = 1 + octet(223);
  return `${a}.${octet(256)}.${octet(256)}.${octet(256)}`;
}

function serverMetrics() {
  if (!__ENV.RR_ADMIN_TOKEN) return null;
  const res = http.get(`${BASE}/metrics`, { headers: auth(), responseType: 'text', timeout: '30s' });
  if (res.status !== 200) return { error: `GET /metrics answered ${res.status}` };
  return res.json();
}

function upload(name, body) {
  const tok = metadata('service-accounts/default/token');
  if (tok.status !== 200) return `the metadata server answered ${tok.status} for a token`;
  const url =
    `https://storage.googleapis.com/upload/storage/v1/b/${encodeURIComponent(__ENV.BUCKET)}/o` +
    `?uploadType=media&ifGenerationMatch=0&name=${encodeURIComponent(name)}`;
  const res = http.post(url, body, {
    headers: { Authorization: `Bearer ${tok.json('access_token')}`, 'Content-Type': 'application/json' },
    responseType: 'text',
    timeout: '30s',
  });
  return res.status === 200 ? '' : `the upload answered ${res.status}: ${res.body}`;
}

// summarise is the body of handleSummary: it builds the summary of a run of
// kind, adds extra to it, and uploads it to
// gs://$BUCKET/results/load/<start>-<kind>-cloud.json. A summary that cannot be
// uploaded is printed whole, so that it survives in the job's log.
export function summarise(kind, data, extra, withServerMetrics) {
  const setup = data.setup_data || {};
  const startMs = setup.startMs || Date.now() - data.state.testRunDurationMs;
  const start = new Date(startMs);
  const summary = {
    kind,
    label: LOCAL ? 'local' : 'cloud · server us-central1 · client Cloud Run job us-central1',
    region: REGION,
    region_measured: setup.regionMeasured || null,
    client: CLIENT,
    server_url: BASE,
    start: start.toISOString(),
    end: new Date().toISOString(),
    ...extra,
    // Counts since the instance started, from the one instance that answers.
    server_metrics: withServerMetrics ? serverMetrics() : null,
    metrics: data.metrics,
  };
  const body = JSON.stringify(summary, null, 1);

  const stamp = start.toISOString().replace(/[-:]/g, '').replace(/\.\d+Z$/, 'Z');
  const name = `results/load/${stamp}-${kind}-${LOCAL ? 'local' : 'cloud'}.json`;
  const failed = LOCAL ? 'RR_LOCAL=1' : upload(name, body);
  const count = (m) => (data.metrics[m] ? data.metrics[m].values.count : 0);
  const line =
    `status 2xx=${count('status_2xx')} 429=${count('status_429')} 4xx=${count('status_4xx_other')}` +
    ` 5xx=${count('status_5xx')} none=${count('status_0')} dropped_iterations=${count('dropped_iterations')}`;
  if (failed) return { stdout: `${line}\nSUMMARY NOT UPLOADED (${failed})\n${body}\n` };
  return { stdout: `${line}\nsummary: gs://${__ENV.BUCKET}/${name}\n` };
}

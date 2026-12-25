// One cold start (R34, R55): a single GET /v1/lookup to a service that has no
// instance. scripts/coldstart.sh waits for that and runs this. Nothing else may
// call the service first, so there is no /v1/meta and no /metrics here.
import http from 'k6/http';
import { BASE, countStatus, startRun, summarise } from './lib.js';

export const options = {
  setupTimeout: '120s',
  scenarios: { cold: { executor: 'shared-iterations', vus: 1, iterations: 1 } },
};

// The request is made in setup, whose result reaches handleSummary whole.
export function setup() {
  const run = startRun();
  const t = Math.floor(Date.now() / 1000) - 86400;
  const sent = Date.now();
  const res = http.get(`${BASE}/v1/lookup?ip=8.8.8.8&t=${t}`, { timeout: '90s', responseType: 'text' });
  const done = Date.now();
  countStatus(res);
  const x = res.timings;
  run.cold = {
    sent_at: new Date(sent).toISOString(),
    status: res.status,
    // Time to first byte: from the request written to the first byte back, the
    // wait for the instance included. DNS, TCP and TLS are apart.
    ttfb_ms: x.waiting,
    // From the call to the whole answer, connection set-up included.
    total_ms: done - sent,
    blocked_ms: x.blocked,
    connecting_ms: x.connecting,
    tls_ms: x.tls_handshaking,
    request_id: res.headers['X-Request-Id'] || null,
    generation: Number(res.headers['X-Generation']) || null,
  };
  console.log(JSON.stringify({ event: 'cold_request', ...run.cold }));
  return run;
}

export default function () {}

export function handleSummary(data) {
  const cold = data.setup_data ? data.setup_data.cold : null;
  return summarise('cold', data, { cold }, false);
}

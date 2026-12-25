// The mixed load test (blueprint §10, R54): 60 s of warm-up at 10 req/s, then
// point lookups ramping 10 -> 200 req/s over 5 min and holding 2 min, 5 bulk
// requests of 10,000 pairs a second beside them, a forced swap every 60 s and a
// /metrics scrape every 5 s. 8 minutes in all.
import { randomSeed } from 'k6';
import { SharedArray } from 'k6/data';
import { randomIP, randomT, summarise } from './lib.js';
import { enrich, generationTable, summaryTrendStats, thresholds } from './traffic.js';

export { point, scrape, setup, swap } from './traffic.js';

randomSeed(42 + __VU);

const PAIRS = 10000;
const BODIES = 4;

// Built once and shared by every VU.
const bodies = new SharedArray('enrich bodies', () =>
  Array.from({ length: BODIES }, () =>
    JSON.stringify({
      dataset: 'current',
      pairs: Array.from({ length: PAIRS }, () => ({ ip: randomIP(), t: randomT() })),
    }),
  ),
);

export function bulk(data) {
  enrich(data, bodies[Math.floor(Math.random() * BODIES)]);
}

export const options = {
  discardResponseBodies: true,
  summaryTrendStats,
  setupTimeout: '120s',
  // 8 min, plus 30 s for requests still running when a scenario ends.
  thresholds: thresholds(510, ['warmup', 'point', 'bulk']),
  scenarios: {
    warmup: {
      executor: 'constant-arrival-rate',
      exec: 'point',
      rate: 10,
      timeUnit: '1s',
      duration: '60s',
      preAllocatedVUs: 10,
      maxVUs: 50,
    },
    point: {
      executor: 'ramping-arrival-rate',
      exec: 'point',
      startTime: '60s',
      startRate: 10,
      timeUnit: '1s',
      stages: [
        { target: 200, duration: '5m' },
        { target: 200, duration: '2m' },
      ],
      preAllocatedVUs: 50,
      maxVUs: 300,
    },
    bulk: {
      executor: 'constant-arrival-rate',
      exec: 'bulk',
      startTime: '60s',
      rate: 5,
      timeUnit: '1s',
      duration: '7m',
      preAllocatedVUs: 10,
      maxVUs: 50,
    },
    swapper: {
      executor: 'constant-arrival-rate',
      exec: 'swap',
      startTime: '90s',
      rate: 1,
      timeUnit: '60s',
      duration: '6m30s',
      preAllocatedVUs: 1,
      maxVUs: 2,
    },
    scraper: {
      executor: 'constant-arrival-rate',
      exec: 'scrape',
      rate: 1,
      timeUnit: '5s',
      duration: '8m',
      preAllocatedVUs: 1,
      maxVUs: 2,
    },
  },
};

export function handleSummary(data) {
  return summarise('mixed', data, generationTable(data), true);
}

// Smoke test of the load-test path (30 s at 5 req/s), with one forced swap and
// a few /metrics scrapes so that the token, the swap and the upload are all
// exercised before a full run.
import { randomSeed } from 'k6';
import { summarise } from './lib.js';
import { generationTable, summaryTrendStats, thresholds } from './traffic.js';

export { point, scrape, setup, swap } from './traffic.js';

randomSeed(42 + __VU);

export const options = {
  discardResponseBodies: true,
  summaryTrendStats,
  thresholds: thresholds(45, ['point']),
  scenarios: {
    point: {
      executor: 'constant-arrival-rate',
      exec: 'point',
      rate: 5,
      timeUnit: '1s',
      duration: '30s',
      preAllocatedVUs: 5,
      maxVUs: 20,
    },
    swapper: { executor: 'shared-iterations', exec: 'swap', vus: 1, iterations: 1, startTime: '10s' },
    scraper: {
      executor: 'constant-arrival-rate',
      exec: 'scrape',
      rate: 1,
      timeUnit: '5s',
      duration: '30s',
      preAllocatedVUs: 1,
      maxVUs: 2,
    },
  },
};

export function handleSummary(data) {
  return summarise('smoke', data, generationTable(data), true);
}

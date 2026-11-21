// Golden-fixture generator for the Go port of kernel/src/cache-report.ts.
//
// Run with TZ=UTC so the rendered clock times are timezone-stable; the Go test
// pins time.Local to UTC while replaying the fixture.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src TZ=UTC node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/cache_report.mts \
//     > <relay-aggregator>/internal/acp/testdata/cache_report.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const cache = (await import(pathToFileURL(join(root, "cache-report.ts")).href)) as any;

const {
  decomposeSample,
  computeFoldEconomics,
  summarizeFoldEconomics,
  buildCacheReport,
  formatCacheReport,
} = cache;

const NOW = 1700000000000;
const realNow = Date.now;
Date.now = () => NOW;

const clone = <T,>(value: T): T => JSON.parse(JSON.stringify(value)) as T;

const BASE = 1699999000000;

// --- decomposeSample ------------------------------------------------------
const decomposeCases = [
  {
    name: "first sample has no growth",
    prev: null,
    cur: { at: BASE, input: 10000, cached: 0 },
    folds: [],
  },
  {
    name: "growth clamps the fresh append",
    prev: { at: BASE, input: 10000, cached: 0 },
    cur: { at: BASE + 1000, input: 13000, cached: 10000 },
    folds: [],
  },
  {
    name: "full cache hit",
    prev: { at: BASE, input: 10000, cached: 10000 },
    cur: { at: BASE + 1000, input: 10000, cached: 10000 },
    folds: [],
  },
  {
    name: "fold repays the stable prefix",
    prev: { at: BASE, input: 50000, cached: 49000 },
    cur: { at: BASE + 1000, input: 40000, cached: 1000 },
    folds: [{ at: BASE + 500, tokensCompressed: 20000, firstFoldStartTokens: 2000 }],
  },
  {
    name: "fold falls back to viewAfter",
    prev: { at: BASE, input: 50000, cached: 49000 },
    cur: { at: BASE + 1000, input: 42000, cached: 1000 },
    folds: [{ at: BASE + 500, tokensCompressed: 18000, viewAfter: 3000 }],
  },
  {
    name: "earliest divergence point owns the miss",
    prev: { at: BASE, input: 50000, cached: 49000 },
    cur: { at: BASE + 1000, input: 44000, cached: 1000 },
    folds: [
      { at: BASE + 400, tokensCompressed: 5000, firstFoldStartTokens: 8000 },
      { at: BASE + 500, tokensCompressed: 12000, firstFoldStartTokens: 3000 },
      { at: BASE + 600, tokensCompressed: 9000, firstFoldStartTokens: 6000 },
    ],
  },
  {
    name: "cached exceeds input (clamped)",
    prev: { at: BASE, input: 1000, cached: 900 },
    cur: { at: BASE + 1000, input: 500, cached: 900 },
    folds: [],
  },
  {
    name: "folds without divergence hint start at zero",
    prev: { at: BASE, input: 10000, cached: 9000 },
    cur: { at: BASE + 1000, input: 12000, cached: 9000 },
    folds: [{ at: BASE + 500, tokensCompressed: 500 }],
  },
];

const decompose = decomposeCases.map((testCase) => ({
  name: testCase.name,
  prev: clone(testCase.prev),
  cur: clone(testCase.cur),
  folds: clone(testCase.folds),
  expected: clone(decomposeSample(testCase.prev, testCase.cur, testCase.folds)),
}));

// --- computeFoldEconomics -------------------------------------------------
const foldInputs = [
  {
    name: "paid back fold",
    input: { seq: 1, at: BASE, S: 20000, sigma: 2000, Vprime: 30000, hPct: 92.5, T: 15000, requestsAfter: 5, turnsToNextFold: 4 },
  },
  {
    name: "not paid back yet",
    input: { seq: 2, at: BASE + 1000, S: 8000, sigma: 1500, Vprime: null, hPct: null, T: 6000, requestsAfter: 1, turnsToNextFold: 1 },
  },
  {
    name: "unobservable when S <= sigma",
    input: { seq: 3, at: BASE + 2000, S: 1000, sigma: 1000, Vprime: 12000, hPct: 40, T: 500, requestsAfter: 3, turnsToNextFold: null },
  },
  {
    name: "negative one-time cost when repayment beats savings",
    input: { seq: 4, at: BASE + 3000, S: 30000, sigma: 100, Vprime: 10000, hPct: 70, T: 1000, requestsAfter: 2, turnsToNextFold: 2 },
  },
];
const foldEconomics = foldInputs.map((testCase) => ({
  name: testCase.name,
  input: clone(testCase.input),
  price: null,
  expected: clone(computeFoldEconomics(testCase.input)),
}));

for (const price of [
  { w: 1.25, r: 0.25, q: 2 },
  { w: 0, r: 0, q: 0 },
  { w: 2, r: 1.5, q: 0.5 },
]) {
  for (const testCase of foldInputs) {
    foldEconomics.push({
      name: `${testCase.name} @ w=${price.w} r=${price.r} q=${price.q}`,
      input: clone(testCase.input),
      price,
      expected: clone(computeFoldEconomics(testCase.input, price)),
    });
  }
}

const economicsSummary = [
  {
    name: "mixed verdicts",
    folds: foldInputs.map((testCase) => computeFoldEconomics(testCase.input)),
  },
].map((entry) => ({ name: entry.name, folds: clone(entry.folds), expected: clone(summarizeFoldEconomics(entry.folds)) }));

// --- buildCacheReport / formatCacheReport --------------------------------
function sample(at: number, input: number, cached: number, output?: number) {
  return output === undefined ? { at, input, cached } : { at, input, cached, output };
}

const quietSamples = [
  sample(BASE, 12000, 0),
  sample(BASE + 60_000, 16000, 12000),
  sample(BASE + 120_000, 18000, 16000, 700),
  sample(BASE + 240_000, 19000, 18000),
];

const noisySamples = Array.from({ length: 26 }, (_, i) => {
  const at = BASE + i * 30_000;
  if (i === 0) return sample(at, 20000, 0);
  const input = 20000 + i * 400;
  const cached = i === 7 ? 5000 : i === 15 ? 1000 : input - 300;
  return sample(at, input, cached, 200 + i);
});

const foldSamples = Array.from({ length: 14 }, (_, i) => {
  const at = BASE + i * 45_000;
  if (i === 0) return sample(at, 60000, 0);
  const afterFold = i > 2;
  return sample(at, afterFold ? 44000 + i * 200 : 60000 + i * 1000, afterFold ? 2000 : 55000);
});

const foldEvents = [
  { at: BASE + 100_000, tokensCompressed: 18000, summaryTokens: 1800, firstFoldStartTokens: 3000, viewBefore: 62000, viewAfter: 46000 },
  { at: BASE + 250_000, tokensCompressed: 22000, summaryTokens: 2200, viewAfter: 40000 },
  { at: BASE + 400_000, tokensCompressed: 9000, summaryTokens: 900, firstFoldStartTokens: 12000, viewBefore: 44000, viewAfter: 36000 },
  { at: BASE + 520_000, tokensCompressed: 400, summaryTokens: 500, viewAfter: 35000 },
];

const manyFoldEvents = Array.from({ length: 9 }, (_, i) => ({
  at: BASE + 20_000 + i * 30_000,
  tokensCompressed: 5000 + i * 1200,
  summaryTokens: 500 + i * 50,
  firstFoldStartTokens: 1000 + i * 400,
  viewAfter: 50000 - i * 2000,
}));

const manyFoldSamples = Array.from({ length: 12 }, (_, i) => {
  const at = BASE + i * 30_000;
  return sample(at, 50000 + i * 300, i > 2 ? 1500 + i * 100 : 48000);
});

const idleSamples = [
  sample(BASE, 30000, 0),
  sample(BASE + 300, 30000, 0),
  sample(BASE + 120_300, 32000, 1000, 10),
  sample(BASE + 120_300 + 4 * 3_600_000, 33000, 1000),
  sample(BASE + 120_300 + 4 * 3_600_000 + 40 * 3_600_000, 34000, 1000),
];

const buildCases = [
  {
    name: "empty",
    samples: [],
    folds: [],
    opts: {},
  },
  {
    name: "quiet growth only",
    samples: quietSamples,
    folds: [],
    opts: {},
  },
  {
    name: "noisy with ttl anomalies",
    samples: noisySamples,
    folds: [],
    opts: {},
  },
  {
    name: "four folds",
    samples: foldSamples,
    folds: foldEvents,
    opts: {},
  },
  {
    name: "custom price profile",
    samples: foldSamples,
    folds: foldEvents,
    opts: { priceProfile: { w: 1.25, r: 0.2, q: 3 } },
  },
  {
    name: "maxLines truncation",
    samples: noisySamples,
    folds: [],
    opts: { maxLines: 3 },
  },
  {
    name: "maxLines zero falls back to default",
    samples: noisySamples,
    folds: [],
    opts: { maxLines: 0 },
  },
  {
    name: "idle gap units",
    samples: idleSamples,
    folds: [],
    opts: {},
  },
  {
    name: "many folds",
    samples: manyFoldSamples,
    folds: manyFoldEvents,
    opts: {},
  },
  {
    name: "folds without samples",
    samples: [],
    folds: foldEvents,
    opts: {},
  },
];

const build = buildCases.map((testCase) => {
  const report = buildCacheReport(clone(testCase.samples), clone(testCase.folds), clone(testCase.opts));
  return {
    name: testCase.name,
    samples: clone(testCase.samples),
    folds: clone(testCase.folds),
    opts: clone(testCase.opts),
    expectedReport: clone(report),
    summaryText: formatCacheReport(clone(report)),
    fullText: formatCacheReport(clone(report), undefined, { detail: "full" }),
  };
});

const formatCases = build.map((entry) => ({
  name: entry.name,
  report: entry.expectedReport,
  sessionLabel: null,
  detail: "summary",
  expected: entry.summaryText,
}));
for (const entry of build) {
  formatCases.push({
    name: entry.name + " / full",
    report: entry.expectedReport,
    sessionLabel: null,
    detail: "full",
    expected: entry.fullText,
  });
}
formatCases.push(
  {
    name: "session label / summary",
    report: build[3].expectedReport,
    sessionLabel: "session-42",
    detail: "summary",
    expected: formatCacheReport(build[3].expectedReport, "session-42"),
  },
  {
    name: "session label omitted when empty",
    report: build[3].expectedReport,
    sessionLabel: "",
    detail: "summary",
    expected: formatCacheReport(build[3].expectedReport, ""),
  },
);

Date.now = realNow;

process.stdout.write(
  JSON.stringify(
    {
      nowMillis: NOW,
      decompose,
      foldEconomics,
      economicsSummary,
      build,
      format: formatCases,
    },
    null,
    2,
  ) + "\n",
);

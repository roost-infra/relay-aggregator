// Golden-fixture generator for the Go port of kernel/src/search/tokenizer.ts,
// kernel/src/search/stemmer.ts and kernel/src/search/doc-cache.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/search_tokenize.mts \
//     > <relay-aggregator>/internal/acp/testdata/search_tokenize.json
//
// CJK cases are limited to single-character queries and BMP bigrams: multi-word
// CJK segmentation needs Intl.Segmenter's CLDR dictionary, which is a documented
// parity gap (a bigram fallback is what the Go port uses).

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const tokenizer = (await import(pathToFileURL(join(root, "search/tokenizer.ts")).href)) as any;
const stemmer = (await import(pathToFileURL(join(root, "search/stemmer.ts")).href)) as any;
const docCache = (await import(pathToFileURL(join(root, "search/doc-cache.ts")).href)) as any;

const texts = [
  "Implement JWT refresh endpoints",
  "ab_1 foo__bar _x 1a a1",
  "café über naïve",
  "a b c dd",
  "",
  "...",
  "one2three_four5",
  "UPPER lower MiXeD",
  "验",
];
const tokenCases: any[] = [];
for (const text of texts) {
  for (const stem of [false, true]) {
    tokenCases.push({ text, stem, tokens: tokenizer.tokenize(text, { stem }) });
  }
}

const stemWords = [
  "token",
  "tokens",
  "running",
  "compressed",
  "compression",
  "authentication",
  "handling",
  "subagents",
  "boxes",
  "churches",
  "wishes",
  "flies",
  "cases",
  "changes",
  "studied",
  "comfortably",
  "management",
  "happiness",
  "class",
  "is",
  "the",
  "cat",
  "action",
  "session",
  "station",
  "nation",
  "creation",
  "relation",
  "Running",
  "ends",
];
const stemCases = stemWords.map((word) => ({ word, stemmed: stemmer.stem(word) }));

const bigramTexts = [
  "auth token refresh",
  "a b",
  "身份验证",
  "a-b_c",
  "",
  "multiple   spaces",
];
const bigramCases = bigramTexts.map((text) => ({ text, grams: tokenizer.charBigrams(text) }));

function snapshotFeatures(text: string): any {
  const features = docCache.docFeatures(text);
  return {
    tf: [...features.tf.entries()].sort((left: any, right: any) => (left[0] < right[0] ? -1 : 1)),
    len: features.len,
    lower: features.lower,
    grams: [...features.grams].sort(),
  };
}

function runCase(name: string, steps: any[]): any {
  docCache.clearDocFeatures();
  docCache.setDocCacheCap(8 * 1024 * 1024);
  const recorded: any[] = [];
  for (const step of steps) {
    if (step.op === "clear") docCache.clearDocFeatures();
    else if (step.op === "cap") docCache.setDocCacheCap(step.value);
    else if (step.op === "features") {
      const features = snapshotFeatures(step.text);
      recorded.push({ op: "features", text: step.text, info: docCache.docCacheInfo(), features });
      continue;
    }
    recorded.push({ op: step.op, value: step.value ?? null, info: docCache.docCacheInfo() });
  }
  return { name, steps, expected: recorded };
}

const cacheCases = [
  runCase("insert, hit and LRU re-insert", [
    { op: "cap", value: 1000 },
    { op: "features", text: "alpha" },
    { op: "features", text: "beta" },
    { op: "features", text: "alpha" },
  ]),
  runCase("LRU eviction takes from the head", [
    { op: "cap", value: 4 },
    { op: "features", text: "aa" },
    { op: "features", text: "bb" },
    { op: "features", text: "cc" },
    { op: "features", text: "aa" },
    { op: "features", text: "dd" },
  ]),
  runCase("a doc larger than the cap is never cached", [
    { op: "cap", value: 2 },
    { op: "features", text: "abc" },
    { op: "features", text: "abc" },
  ]),
  runCase("lowering the cap evicts the oldest entries", [
    { op: "cap", value: 100 },
    { op: "features", text: "aaa" },
    { op: "features", text: "bbb" },
    { op: "cap", value: 3 },
    { op: "cap", value: 1 },
  ]),
  runCase("empty docs are not cached", [
    { op: "cap", value: 100 },
    { op: "features", text: "" },
  ]),
  runCase("clear drops everything", [
    { op: "cap", value: 100 },
    { op: "features", text: "keep" },
    { op: "clear" },
  ]),
  runCase("cap is clamped to at least one char", [
    { op: "cap", value: 0 },
    { op: "features", text: "xx" },
  ]),
];

process.stdout.write(
  JSON.stringify({ tokenCases, stemCases, bigramCases, cacheCases }, null, 2) + "\n",
);

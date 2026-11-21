// Golden-fixture generator for the Go port of kernel/src/block-ops.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/block_ops.mts \
//     > <relay-aggregator>/internal/acp/testdata/block_ops.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { retireBlocks, restoreBlocks, rewriteBlockSummary } = (await import(
  pathToFileURL(join(root, "block-ops.ts")).href
)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;

const NOW = 1700000000000;
const realNow = Date.now;
Date.now = () => NOW;

function block(overrides: Record<string, unknown>): Record<string, unknown> {
  return {
    blockId: "b1",
    runId: "r1",
    tier: 1,
    summary: "first summary",
    directMessageIds: [],
    effectiveMessageIds: [],
    directBlockIds: [],
    compressedTokens: 42,
    createdAt: 0,
    survivedCount: 0,
    generation: "young",
    active: true,
    ...overrides,
  };
}

function baseState(blocks: any[]): any {
  const state = createInitialState();
  state.blocks = blocks;
  return state;
}

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

const standard = () => [
  block({ blockId: "b1" }),
  block({ blockId: "b2", summary: "second summary", topic: "topic" }),
  block({ blockId: "b3", active: false }),
  block({ blockId: "b4", summary: "retired one", retired: true }),
];

const retireCases: any[] = [];
const restoreCases: any[] = [];
const rewriteCases: any[] = [];

function addRetire(name: string, ids: string[], blocks = standard(), extra: Record<string, unknown> = {}): void {
  const before = clone(baseState(clone(blocks)));
  const state = baseState(clone(blocks));
  const outcome = retireBlocks(state, ids);
  retireCases.push({ name, state: before, ids, expected: clone(outcome), stateAfter: clone(state), ...extra });
}

addRetire("retires an active block", ["b1"]);
addRetire("second retire is a noop", ["b1"], [block({ blockId: "b1", retired: true })]);
addRetire("unknown block fails", ["b99"]);
addRetire("malformed id fails", ["zz"]);
addRetire("inactive block is rejected", ["b3"]);
addRetire("numeric ref resolves", ["1"]);
addRetire("padded ref resolves", ["b001"]);
addRetire("surrounding whitespace is trimmed", ["  b2  "]);
addRetire("duplicate ids report apply then noop", ["b1", "b1"]);
addRetire("mixed batch reports apply, noop and failure", ["b1", "b4", "b99", "zz"]);
addRetire("retiring a retired block stays a noop", ["b4"]);

function addRestore(name: string, ids: string[], blocks = standard(), extra: Record<string, unknown> = {}): void {
  const before = clone(baseState(clone(blocks)));
  const state = baseState(clone(blocks));
  const outcome = restoreBlocks(state, ids);
  restoreCases.push({ name, state: before, ids, expected: clone(outcome), stateAfter: clone(state), ...extra });
}

addRestore("restores a retired block", ["b4"]);
addRestore("second restore is a noop", ["b4"], [block({ blockId: "b4" })]);
addRestore("restoring a never-retired block is a noop", ["b1"]);
addRestore("restore unknown fails", ["b99"]);
addRestore("restore malformed fails", ["zz"]);
addRestore("restore inactive fails", ["b3"]);
addRestore("mixed restore batch", ["b4", "b1", "b99"]);

function addRewrite(
  name: string,
  raw: string,
  newSummary: string,
  blocks = standard(),
  extra: Record<string, unknown> = {},
): void {
  const before = clone(baseState(clone(blocks)));
  const state = baseState(clone(blocks));
  const result = rewriteBlockSummary(state, raw, newSummary);
  rewriteCases.push({
    name,
    state: before,
    raw,
    newSummary,
    nowMillis: NOW,
    expected: clone(result),
    stateAfter: clone(state),
    ...extra,
  });
}

addRewrite("rewrites an active block and stamps the clock", "b1", "replacement summary text");
addRewrite("trims the supplied summary", "b1", "   padded replacement   ");
addRewrite("numeric ref resolves", "1", "numeric ref replacement");
addRewrite("blank summary is rejected", "b1", "   ");
addRewrite("identical summary is rejected", "b1", "first summary");
addRewrite("whitespace-only difference is rejected", "b1", "  first summary  ");
addRewrite("unknown block is rejected", "b99", "x");
addRewrite("malformed id is rejected", "zz", "x");
addRewrite("inactive block is rejected", "b3", "x");
addRewrite("retired but active block still rewrites", "b4", "rewritten retired summary");
addRewrite("unicode summary reports utf16 char counts", "b2", "改写后的摘要内容");
addRewrite("a second rewrite keeps only one previous summary", "b2", "third replacement", [
  block({ blockId: "b1" }),
  block({
    blockId: "b2",
    summary: "second replacement",
    previousSummary: "first summary",
    rewrittenAt: 1,
  }),
  block({ blockId: "b3", active: false }),
  block({ blockId: "b4", summary: "retired one", retired: true }),
]);

Date.now = realNow;

process.stdout.write(JSON.stringify({ retireCases, restoreCases, rewriteCases }, null, 2) + "\n");

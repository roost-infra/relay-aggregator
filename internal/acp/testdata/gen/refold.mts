// Golden-fixture generator for the Go port of kernel/src/refold.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/refold.mts \
//     > <relay-aggregator>/internal/acp/testdata/refold.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { requestedRefoldSpan, evaluateRefold } = (await import(
  pathToFileURL(join(root, "refold.ts")).href
)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;
const { assignRefs } = (await import(pathToFileURL(join(root, "refs.ts")).href)) as any;

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

const MESSAGES = Array.from({ length: 10 }, (_, i) => ({
  id: `m${i + 1}`,
  role: i % 2 === 0 ? "user" : "assistant",
  contentType: "text",
  text: `message ${i + 1}`,
}));

function block(overrides: Record<string, unknown>) {
  return {
    blockId: "b1",
    runId: "r1",
    tier: 1,
    summary: "summary",
    directMessageIds: [],
    effectiveMessageIds: [],
    directBlockIds: [],
    compressedTokens: 100,
    createdAt: 0,
    survivedCount: 0,
    generation: "young",
    active: true,
    ...overrides,
  };
}

function baseState(blocks: any[]) {
  const state = createInitialState();
  state.messageRefs = assignRefs(MESSAGES, { existing: state.messageRefs, nextIndex: 1 }).map;
  state.blocks = blocks;
  return state;
}

const cases: any[] = [];
function addCase(name: string, blocks: any[], startRef: string, endRef: string) {
  const state = baseState(clone(blocks));
  const before = clone(state);
  const span = requestedRefoldSpan(state, { startRef, endRef });
  const decision = evaluateRefold(state, { startRef, endRef });
  cases.push({
    name,
    state: before,
    startRef,
    endRef,
    expectedSpan: clone(span),
    expected: clone(decision),
  });
}

addCase("no blocks", [], "m00001", "m00004");
addCase(
  "block inside span but not restored",
  [block({ blockId: "b1", effectiveMessageIds: ["m1", "m2"] })],
  "m00001",
  "m00004",
);
addCase(
  "block inside span restored inline",
  [block({ blockId: "b1", effectiveMessageIds: ["m1", "m2"], restoredInline: true })],
  "m00001",
  "m00004",
);
addCase(
  "partially covered block",
  [block({ blockId: "b1", effectiveMessageIds: ["m2", "m3"], restoredInline: true })],
  "m00003",
  "m00006",
);
addCase(
  "restored block outside the span is ignored",
  [block({ blockId: "b1", effectiveMessageIds: ["m8", "m9"], restoredInline: true })],
  "m00001",
  "m00004",
);
addCase(
  "inactive block is ignored",
  [block({ blockId: "b1", effectiveMessageIds: ["m1", "m2"], active: false, restoredInline: true })],
  "m00001",
  "m00004",
);
addCase(
  "active ancestor outside the span blocks the refold",
  [
    block({ blockId: "b1", tier: 3, effectiveMessageIds: ["m8", "m9"], directBlockIds: ["b2"] }),
    block({ blockId: "b2", tier: 1, effectiveMessageIds: ["m1", "m2"], restoredInline: true }),
  ],
  "m00001",
  "m00002",
);
addCase(
  "active restored ancestor outside the span allows the refold",
  [
    block({ blockId: "b1", tier: 3, effectiveMessageIds: ["m8", "m9"], directBlockIds: ["b2"], restoredInline: true }),
    block({ blockId: "b2", tier: 1, effectiveMessageIds: ["m1", "m2"], restoredInline: true }),
  ],
  "m00001",
  "m00002",
);
addCase(
  "two blocks inside the span",
  [
    block({ blockId: "b1", effectiveMessageIds: ["m1", "m2"], restoredInline: true }),
    block({ blockId: "b2", effectiveMessageIds: ["m3", "m4"], restoredInline: true }),
    block({ blockId: "b3", effectiveMessageIds: ["m3", "m4"] }),
  ],
  "m00001",
  "m00004",
);
addCase(
  "block refs expand through the block span",
  [
    block({ blockId: "b1", effectiveMessageIds: ["m1", "m2"], restoredInline: true }),
    block({ blockId: "b2", effectiveMessageIds: ["m3", "m4"], restoredInline: true }),
  ],
  "b1",
  "b2",
);
addCase(
  "unresolvable block span is partially covered",
  [block({ blockId: "b1", effectiveMessageIds: ["missing"] })],
  "m00001",
  "m00004",
);
addCase("invalid start ref", [block({ blockId: "b1" })], "zz", "m00004");
addCase("invalid end ref", [block({ blockId: "b1" })], "m00001", "zz");
addCase("unknown block ref", [block({ blockId: "b1" })], "b9", "b9");
addCase(
  "shared summaries dedupe reasons",
  [
    block({ blockId: "b1", effectiveMessageIds: ["m2", "m3"] }),
    block({ blockId: "b2", effectiveMessageIds: ["m2", "m3"] }),
  ],
  "m00002",
  "m00003",
);
addCase(
  "block span pointers resolve",
  [
    block({
      blockId: "b1",
      startRef: "m00001",
      endRef: "m00002",
      restoredInline: true,
    }),
  ],
  "m00001",
  "m00002",
);

process.stdout.write(JSON.stringify({ cases }, null, 2) + "\n");

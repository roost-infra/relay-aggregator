// Golden-fixture generator for the Go port of kernel/src/decompress.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/decompress.mts \
//     > <relay-aggregator>/internal/acp/testdata/decompress.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const decompress = (await import(pathToFileURL(join(root, "decompress.ts")).href)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function block(overrides: Record<string, unknown>): Record<string, unknown> {
  return {
    blockId: "b1",
    runId: "r1",
    tier: 1,
    summary: "summary",
    directMessageIds: [],
    effectiveMessageIds: [],
    directBlockIds: [],
    compressedTokens: 0,
    createdAt: 0,
    survivedCount: 0,
    generation: "young",
    active: true,
    ...overrides,
  };
}

function stateWith(blocks: any[], refs: Record<string, string> = {}): any {
  const state = createInitialState();
  state.blocks = blocks;
  for (const [rawId, ref] of Object.entries(refs)) {
    state.messageRefs.byRaw[rawId] = ref;
    state.messageRefs.byRef[ref] = rawId;
  }
  return state;
}

function message(id: string, overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return { id, role: "user", contentType: "text", text: id, ...overrides };
}

const parseBlockIdArgs = [
  "b3",
  "3",
  "b005",
  "5",
  "005",
  "b0",
  "0",
  "B12",
  "  b7  ",
  "b7x",
  "x7",
  "b-1",
  "",
  "garbage",
  "b0000005",
].map((arg) => ({ arg, result: decompress.parseBlockIdArg(arg) }));

const overlapCases = [
  {
    name: "matches an active block covering the message",
    state: stateWith([
      block({ blockId: "b1", effectiveMessageIds: ["m1", "m2"] }),
      block({ blockId: "b2", effectiveMessageIds: ["m3"] }),
      block({ blockId: "b3", effectiveMessageIds: ["m2"], active: false }),
    ]),
    messageIds: ["m2"],
  },
  {
    name: "empty id set matches nothing",
    state: stateWith([block({ blockId: "b1", effectiveMessageIds: ["m1"] })]),
    messageIds: [],
  },
  {
    name: "sorts by numeric block id",
    state: stateWith([
      block({ blockId: "b10", effectiveMessageIds: ["m1"] }),
      block({ blockId: "b2", effectiveMessageIds: ["m1"] }),
      block({ blockId: "b1", effectiveMessageIds: ["m1"] }),
    ]),
    messageIds: ["m1"],
  },
  {
    name: "no overlap",
    state: stateWith([block({ blockId: "b1", effectiveMessageIds: ["m1"] })]),
    messageIds: ["m9"],
  },
];
for (const entry of overlapCases) {
  entry.expected = decompress.findBlocksOverlappingMessages(entry.state, new Set(entry.messageIds)).map((b: any) => b.blockId);
}

const ancestorCases = [
  {
    name: "walks nested lineage to nearest active parent",
    state: stateWith([
      block({ blockId: "b1", active: true }),
      block({ blockId: "b2", directBlockIds: ["b1"], active: false }),
      block({ blockId: "b3", directBlockIds: ["b2"], active: true }),
    ]),
    blockId: "b3",
  },
  {
    name: "climbs from the middle of the lineage",
    state: stateWith([
      block({ blockId: "b1", active: true }),
      block({ blockId: "b2", directBlockIds: ["b1"], active: false }),
      block({ blockId: "b3", directBlockIds: ["b2"], active: true }),
    ]),
    blockId: "b2",
  },
  {
    name: "no active ancestor",
    state: stateWith([
      block({ blockId: "b1", active: false }),
      block({ blockId: "b2", directBlockIds: ["b1"], active: false }),
    ]),
    blockId: "b2",
  },
  {
    name: "unknown block",
    state: stateWith([block({ blockId: "b1" })]),
    blockId: "b99",
  },
];
for (const entry of ancestorCases) {
  entry.expected = decompress.findActiveAncestor(entry.state, entry.blockId);
}

const deactivateCases = [
  {
    name: "deactivates the target immutably",
    state: stateWith([
      block({ blockId: "b1" }),
      block({ blockId: "b2" }),
    ]),
    blockIds: ["b1"],
    deep: false,
  },
  {
    name: "already inactive targets are untouched",
    state: stateWith([block({ blockId: "b1", active: false })]),
    blockIds: ["b1"],
    deep: false,
  },
  {
    name: "deep cascades through nested lineage",
    state: stateWith([
      block({ blockId: "b1" }),
      block({ blockId: "b2", directBlockIds: ["b1"] }),
      block({ blockId: "b3", directBlockIds: ["b2"] }),
    ]),
    blockIds: ["b3"],
    deep: true,
  },
  {
    name: "deep climbs through an inactive intermediate",
    state: stateWith([
      block({ blockId: "b1" }),
      block({ blockId: "b2", directBlockIds: ["b1"], active: false }),
      block({ blockId: "b3", directBlockIds: ["b2"] }),
    ]),
    blockIds: ["b3"],
    deep: true,
  },
  {
    name: "unknown ids are ignored",
    state: stateWith([block({ blockId: "b1" })]),
    blockIds: ["b99"],
    deep: true,
  },
];
for (const entry of deactivateCases) {
  const before = clone(entry.state);
  const updated = decompress.deactivateBlock(entry.state, entry.blockIds, { deep: entry.deep });
  entry.expectedState = clone(updated);
  entry.inputUnchanged = JSON.stringify(entry.state) === JSON.stringify(before);
}

const previewMessages = [
  message("m1", { text: "hello world" }),
  message("m2", { role: "assistant", contentType: "tool-result", toolName: "bash", text: "output" }),
  message("m3", { text: "still covered" }),
  message("m4", { text: "x".repeat(250) }),
  message("m5", { role: "system", text: "" }),
];
const previewCases = [
  {
    name: "lists messages no longer covered",
    messages: previewMessages,
    beforeActiveMessageIds: ["m1", "m2", "m3"],
    state: stateWith([block({ blockId: "b1", effectiveMessageIds: ["m3"] })]),
  },
  {
    name: "long text is clamped per message",
    messages: [message("m1", { text: "y".repeat(500) })],
    beforeActiveMessageIds: ["m1"],
    state: stateWith([]),
  },
  {
    name: "preview stops once the total budget is exhausted",
    messages: Array.from({ length: 12 }, (_, index) =>
      message(`m${index}`, { text: "z".repeat(300) }),
    ),
    beforeActiveMessageIds: Array.from({ length: 12 }, (_, index) => `m${index}`),
    state: stateWith([]),
  },
  {
    name: "nothing restored",
    messages: [message("m1")],
    beforeActiveMessageIds: ["m2"],
    state: stateWith([]),
  },
];
for (const entry of previewCases) {
  entry.expected = decompress.buildRestoredContentPreview(
    entry.messages,
    new Set(entry.beforeActiveMessageIds),
    entry.state,
  );
}

const collectMessages = [
  message("m1", { text: "first" }),
  message("m2", { role: "assistant", text: "second" }),
  message("m3", { role: "tool", contentType: "tool-result", toolName: "bash", text: "third" }),
  message("m4", { text: "fourth" }),
];
const collectState = stateWith([
  block({
    blockId: "b1",
    topic: "head",
    summary: "outer summary",
    effectiveMessageIds: ["m1", "m2", "m3", "m4"],
    directBlockIds: ["b2"],
  }),
  block({
    blockId: "b2",
    summary: "nested summary",
    effectiveMessageIds: ["m1", "m2"],
    topic: "inner",
  }),
  block({ blockId: "b3", summary: "empty summary" }),
]);
const collectCases = [
  { name: "full=false renders nested summaries plus direct messages", state: collectState, blockId: "b1", messages: collectMessages, full: false },
  { name: "full=true reaches every original message", state: collectState, blockId: "b1", messages: collectMessages, full: true },
  { name: "nested child without a topic uses the bare block id", state: collectState, blockId: "b2", messages: collectMessages, full: false },
  { name: "empty block renders nothing", state: collectState, blockId: "b3", messages: [], full: false },
  { name: "full=true with no matching messages renders nothing", state: collectState, blockId: "b1", messages: [message("zzz")], full: true },
];
for (const entry of collectCases) {
  const target = entry.state.blocks.find((b: any) => b.blockId === entry.blockId);
  entry.expected = decompress.collectBlockContent(entry.state, target, entry.messages, { full: entry.full });
}

const inlineCases = [
  {
    name: "marks an existing block restored inline with its span",
    state: stateWith(
      [block({ blockId: "b1", effectiveMessageIds: ["m1", "m2"] })],
      { m1: "m00001", m2: "m00003" },
    ),
    blockId: "b1",
  },
  {
    name: "stored startRef/endRef win over effective ids",
    state: stateWith(
      [block({ blockId: "b1", effectiveMessageIds: ["m1"], startRef: "m00009", endRef: "m00002" })],
      { m1: "m00005" },
    ),
    blockId: "b1",
  },
  {
    name: "no resolvable span omits the refs",
    state: stateWith([block({ blockId: "b1" })]),
    blockId: "b1",
  },
  {
    name: "missing block returns the input state and a nil result",
    state: stateWith([block({ blockId: "b1" })]),
    blockId: "b99",
  },
];
for (const entry of inlineCases) {
  entry.expected = clone(decompress.markBlockRestoredInline(entry.state, entry.blockId));
}

const activeAncestorCases = [
  {
    name: "nearest active ancestors first",
    state: stateWith([
      block({ blockId: "b1" }),
      block({ blockId: "b2", directBlockIds: ["b1"] }),
      block({ blockId: "b3", directBlockIds: ["b2"], active: false }),
      block({ blockId: "b4", directBlockIds: ["b3"] }),
      block({ blockId: "b5", directBlockIds: ["b4"] }),
    ]),
    blockId: "b5",
  },
  {
    name: "no ancestors",
    state: stateWith([block({ blockId: "b1" })]),
    blockId: "b1",
  },
  {
    name: "inactive ancestors are visited but not reported",
    state: stateWith([
      block({ blockId: "b1", active: false }),
      block({ blockId: "b2", directBlockIds: ["b1"] }),
    ]),
    blockId: "b2",
  },
];
for (const entry of activeAncestorCases) {
  entry.expected = decompress.activeAncestorIds(entry.state, entry.blockId);
}

process.stdout.write(
  JSON.stringify(
    {
      parseBlockIdArgs,
      overlapCases,
      ancestorCases,
      deactivateCases,
      previewCases,
      collectCases,
      inlineCases,
      activeAncestorCases,
    },
    null,
    2,
  ) + "\n",
);

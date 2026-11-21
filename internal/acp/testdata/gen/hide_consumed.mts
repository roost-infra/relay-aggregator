// Golden-fixture generator for the Go port of kernel/src/hide-consumed.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/hide_consumed.mts \
//     > <relay-aggregator>/internal/acp/testdata/hide_consumed.json
//
// A case may supply compressToolNames to mirror a host-injected isCompressTool
// predicate (e.g. the MCP-prefixed name); omitting it keeps upstream's default
// bare-name predicate.

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { hideConsumedCompressCalls } = (await import(
  pathToFileURL(join(root, "hide-consumed.ts")).href
)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;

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

function stateWith(blocks: any[], refs: Record<string, string> = {}, extra: Record<string, unknown> = {}): any {
  const state = createInitialState();
  state.blocks = blocks;
  for (const [rawId, ref] of Object.entries(refs)) {
    state.messageRefs.byRaw[rawId] = ref;
    state.messageRefs.byRef[ref] = rawId;
  }
  return Object.assign(state, extra);
}

function callMessage(text: string, toolCallId: string | undefined, toolName = "compress", id = "mc1"): any {
  const message: any = { id, role: "assistant", contentType: "tool-call", toolName, text };
  if (toolCallId !== undefined) message.toolCallId = toolCallId;
  return message;
}

function resultMessage(toolCallId: string, id = "mr1"): any {
  return { id, role: "tool", contentType: "tool-result", toolCallId, text: "ok" };
}

function contentArgs(entries: any[], extra: Record<string, unknown> = {}): string {
  return JSON.stringify({ content: entries, ...extra });
}

const longSummary = (seed: string, length: number) => seed.repeat(length);

const cases: any[] = [];
function addCase(
  name: string,
  state: any,
  messages: any[],
  options: { compressToolNames?: string[] } = {},
): void {
  const predicate = options.compressToolNames ? (toolName: string) => options.compressToolNames!.includes(toolName) : undefined;
  const expected = hideConsumedCompressCalls(state, messages, predicate);
  cases.push({ name, state, messages, ...(options.compressToolNames ? { compressToolNames: options.compressToolNames } : {}), expected });
}

addCase(
  "inactive pair is hidden",
  stateWith([block({ blockId: "b1", compressCallId: "call1", active: false })]),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2", summary: "s" }]), "call1"), resultMessage("call1")],
);

addCase(
  "orphan pair stays visible on a quiet turn",
  stateWith([]),
  [callMessage(contentArgs([{ startId: "mX1", endId: "mX2", summary: "s" }]), "call1"), resultMessage("call1")],
);

addCase(
  "orphan at or after the fold marker is swept",
  stateWith([], { mc1: "m00007", mr1: "m00008" }, { pendingOrphanSweepMinRef: 5 }),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2", summary: "s" }]), "call1"), resultMessage("call1")],
);

addCase(
  "orphan before the fold marker stays visible",
  stateWith([], { mc1: "m00003", mr1: "m00004" }, { pendingOrphanSweepMinRef: 10 }),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2", summary: "s" }]), "call1"), resultMessage("call1")],
);

addCase(
  "persistently swept ids are hidden",
  stateWith([], { mc1: "m00011", mr1: "m00012" }, { sweptOrphanCallIds: ["call1"] }),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2", summary: "s" }]), "call1"), resultMessage("call1")],
);

addCase(
  "legacy hiddenOrphanRefs are honored",
  stateWith([], { mc1: "m00005" }, { hiddenOrphanRefs: ["m00005"] }),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2", summary: "s" }]), "call1"), resultMessage("call1")],
);

addCase(
  "orphan quoting an active range is a carrier and is not swept",
  stateWith(
    [block({ blockId: "b1", compressCallId: "plugin_live", startRef: "m00001", endRef: "m00002" })],
    { mc1: "m00003" },
    { pendingOrphanSweepMinRef: 1 },
  ),
  [callMessage(contentArgs([{ startId: "m00001", endId: "m00002", summary: "carry" }]), "tool_a")],
);

addCase(
  "live args get long summaries stubbed and keep every other field",
  stateWith([block({ blockId: "b1", compressCallId: "call1", startRef: "m00001", endRef: "m00050" })]),
  [
    callMessage(
      contentArgs([{ startId: "m00001", endId: "m00050", topic: "T", summary: longSummary("x", 5000) }], {
        tier: 1,
        ratio: 0.5,
        big: 1e21,
        small: 1e-7,
        neg: -0,
        flag: true,
        nothing: null,
        unicode: "héllo — 中文",
        escaped: 'a"b\\c\n\t\u0001',
      }),
      "call1",
    ),
  ],
);

addCase(
  "short summaries are left byte-identical",
  stateWith([block({ blockId: "b1", compressCallId: "call1", startRef: "m00001", endRef: "m00050" })]),
  [callMessage(contentArgs([{ startId: "m00001", endId: "m00050", summary: "short" }]), "call1")],
);

addCase(
  "summary at the stub threshold is untouched",
  stateWith([block({ blockId: "b1", compressCallId: "call1", startRef: "m00001", endRef: "m00050" })]),
  [callMessage(contentArgs([{ startId: "m00001", endId: "m00050", summary: longSummary("t", 200) }]), "call1")],
);

addCase(
  "summary one char over the stub threshold is compacted",
  stateWith([block({ blockId: "b1", compressCallId: "call1", startRef: "m00001", endRef: "m00050" })]),
  [callMessage(contentArgs([{ startId: "m00001", endId: "m00050", summary: longSummary("u", 201) }]), "call1")],
);

addCase(
  "kept orphan with a long summary is stubbed",
  stateWith([]),
  [callMessage(contentArgs([{ startId: "m00001", endId: "m00050", summary: longSummary("y", 4000) }]), "orphan")],
);

addCase(
  "an inactive sibling entry is dropped from a live batch",
  stateWith([
    block({ blockId: "b5", compressCallId: "call-batch", startRef: "m5", endRef: "m6" }),
    block({ blockId: "b8", compressCallId: "call-batch", active: false, startRef: "m8", endRef: "m9" }),
  ]),
  [
    callMessage(
      contentArgs([
        { startId: "m5", endId: "m6", summary: "live entry summary" },
        { startId: "m8", endId: "m9", summary: longSummary("c", 300) },
      ]),
      "call-batch",
    ),
  ],
);

addCase(
  "legacy live call without refs is only compacted",
  stateWith([block({ blockId: "b1", compressCallId: "call1" })]),
  [callMessage(contentArgs([{ startId: "m00001", endId: "m00050", summary: longSummary("z", 900) }]), "call1")],
);

addCase(
  "a stringified content array keeps its shape",
  stateWith([
    block({ blockId: "b1", compressCallId: "call-str", startRef: "m1", endRef: "m2" }),
    block({ blockId: "b2", compressCallId: "call-str", active: false, startRef: "m3", endRef: "m4" }),
  ]),
  [
    callMessage(
      JSON.stringify({
        content: JSON.stringify([
          { startId: "m1", endId: "m2", summary: longSummary("x", 300) },
          { startId: "m3", endId: "m4", summary: longSummary("y", 300) },
        ]),
      }),
      "call-str",
    ),
  ],
);

addCase(
  "a rendered tag prefix is preserved",
  stateWith(
    [block({ blockId: "b1", compressCallId: "call1", startRef: "m00001", endRef: "m00050" })],
    { mc1: "m00010" },
  ),
  [
    callMessage(
      "\x3cacp tokens=\"9\" type=\"tool-call\"\x3em00010\x3c/acp\x3e" +
        contentArgs([{ startId: "m00001", endId: "m00050", summary: longSummary("q", 800) }]),
      "call1",
    ),
  ],
);

addCase(
  "foreign-name carrier with an active range survives",
  stateWith(
    [block({ blockId: "b-live", compressCallId: "plugin_live", startRef: "m00001", endRef: "m00050" })],
    {},
    { pendingOrphanSweepMinRef: 1 },
  ),
  [
    callMessage("", "tool_a", "mcp__bili__compress"),
    resultMessage("tool_a", "result-tool_a"),
  ],
  { compressToolNames: ["compress", "mcp__bili__compress"] },
);
cases[cases.length - 1].messages[0].text = contentArgs([
  { startId: "m00001", endId: "m00050", summary: longSummary("w", 700) },
]);
cases[cases.length - 1].expected = hideConsumedCompressCalls(
  cases[cases.length - 1].state,
  cases[cases.length - 1].messages,
  (toolName: string) => ["compress", "mcp__bili__compress"].includes(toolName),
);

addCase(
  "foreign-name inactive carrier is hidden",
  stateWith([block({ blockId: "b-dead", compressCallId: "plugin_dead", active: false, startRef: "m00001", endRef: "m00050" })]),
  [callMessage(contentArgs([{ startId: "m00001", endId: "m00050" }]), "tool_dead", "mcp__bili__compress"), resultMessage("tool_dead")],
  { compressToolNames: ["compress", "mcp__bili__compress"] },
);

addCase(
  "default predicate leaves foreign names untouched",
  stateWith([block({ blockId: "b1", compressCallId: "tool1", active: false })]),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2" }]), "tool1", "mcp__bili__compress"), resultMessage("tool1")],
);

addCase(
  "a call without a toolCallId is hidden",
  stateWith([]),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2" }]), undefined)],
);

addCase(
  "an orphan with no ref cannot be swept",
  stateWith([], {}, { pendingOrphanSweepMinRef: 1 }),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2" }]), "call1"), resultMessage("call1")],
);

addCase(
  "a BLOCKED ref is never swept",
  stateWith([], { mc1: "BLOCKED" }, { pendingOrphanSweepMinRef: 1 }),
  [callMessage(contentArgs([{ startId: "m1", endId: "m2" }]), "call1"), resultMessage("call1")],
);

addCase(
  "mixed batch keeps order and counts",
  stateWith(
    [
      block({ blockId: "b1", compressCallId: "live", startRef: "m00001", endRef: "m00005" }),
      block({ blockId: "b2", compressCallId: "dead", active: false, startRef: "m00010", endRef: "m00012" }),
    ],
    { mo1: "m00020", mr2: "m00021" },
    { pendingOrphanSweepMinRef: 15 },
  ),
  [
    callMessage(contentArgs([{ startId: "m00001", endId: "m00005", summary: "live" }]), "live", "compress", "mc-live"),
    resultMessage("live", "mr-live"),
    callMessage(contentArgs([{ startId: "m00010", endId: "m00012" }]), "dead", "compress", "mc-dead"),
    resultMessage("dead", "mr-dead"),
    callMessage(contentArgs([{ startId: "mX1", endId: "mX2", summary: longSummary("v", 400) }]), "orphan", "compress", "mo1"),
    resultMessage("orphan", "mr2"),
  ],
);

addCase(
  "an explicit empty startId does not fall back to messageId",
  stateWith(
    [block({ blockId: "b1", compressCallId: "call1", startRef: "", endRef: "m2" })],
    { mc1: "m00005" },
    { pendingOrphanSweepMinRef: 1 },
  ),
  [callMessage(contentArgs([{ startId: "", messageId: "m1", endId: "m2", summary: "s" }]), "call1")],
);

addCase(
  "a flat startId/endId call still counts as an active carrier",
  stateWith(
    [block({ blockId: "b1", compressCallId: "plugin_live", startRef: "m00001", endRef: "m00002" })],
    { mc1: "m00003" },
    { pendingOrphanSweepMinRef: 1 },
  ),
  [callMessage(JSON.stringify({ startId: "m00001", endId: "m00002", summary: "flat" }), "tool_flat")],
);

addCase(
  "non-object content entries and missing braces stay untouched",
  stateWith([block({ blockId: "b1", compressCallId: "call1", startRef: "m1", endRef: "m2" })]),
  [
    callMessage(contentArgs(["plain", 7, null, { startId: "m1", endId: "m2" }]), "call1"),
    callMessage("no json here", "call2"),
    callMessage(contentArgs([]), "call3"),
  ],
);

process.stdout.write(JSON.stringify({ cases }, null, 2) + "\n");

// Golden-fixture generator for the Go port of kernel/src/sync.ts.
//
// Regenerate from the billion-context checkout:
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/sync.mts \
//     > <relay-aggregator>/internal/acp/testdata/sync.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { syncBlocks } = (await import(pathToFileURL(join(root, "sync.ts")).href)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;

function block(overrides: Record<string, unknown>): Record<string, unknown> {
  return {
    blockId: "b1",
    runId: "r1",
    tier: 1,
    summary: "s",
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

function msg(id: string, extra: Record<string, unknown> = {}): Record<string, unknown> {
  return { id, role: "user", contentType: "text", text: id, ...extra };
}

const cases: any[] = [];

function add(
  name: string,
  messages: any[],
  mutate: (state: any) => void,
  extraAssertions: Record<string, unknown> = {},
): void {
  const state = createInitialState();
  mutate(state);
  const before = JSON.stringify(state);
  const output = syncBlocks(messages, state);
  const inputUnchanged = JSON.stringify(state) === before;
  cases.push({ name, messages, state, expected: output, inputUnchanged, ...extraAssertions });
}

add("deactivates blocks whose messages are all gone", [msg("kept")], (state) => {
  state.blocks.push(
    block({ blockId: "b1", effectiveMessageIds: ["gone1", "gone2"] }),
    block({ blockId: "b2", effectiveMessageIds: ["kept", "also-gone"] }),
  );
});

add("leaves a block intact when at least one message remains", [msg("a")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["a", "b"] }));
});

add(
  "keeps an expanded (user-decompressed) block deactivated and unreported",
  [msg("a"), msg("b")],
  (state) => {
    state.blocks.push(
      block({ blockId: "b1", effectiveMessageIds: ["a", "b"], active: false, expanded: true }),
    );
  },
);

add("re-activates a deactivated non-expanded block when its messages return", [msg("a"), msg("b")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["a", "b"], active: false }));
});

add("keeps a block active when the view emits the base id for sub-id coverage", [msg("h_abc")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["h_abc#r0", "h_abc#call1"] }));
});

add("keeps a block active when the view emits sub-ids for base-id coverage", [msg("h_abc#r0")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["h_abc"] }));
});

add("deactivates when the base id is truly gone", [msg("h_other")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["h_abc#r0"] }));
});

add("deactivates a block consumed by a parent block", [msg("live")], (state) => {
  state.blocks.push(
    block({ blockId: "b1", effectiveMessageIds: ["gone"] }),
    block({ blockId: "b2", directBlockIds: ["b1"], active: true }),
  );
});

add("keeps a retired block active with no presence signal", [], (state) => {
  state.blocks.push(
    block({ blockId: "b1", effectiveMessageIds: ["h1", "h2"], retired: true }),
  );
});

add("treats the rendered summary id as a presence signal", [msg("acp_summary_b1")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["gone"] }));
});

add("treats a visible ledgerSeq inside the block interval as presence", [msg("fresh", { ledgerSeq: 5 })], (state) => {
  state.blocks.push(
    block({ blockId: "b1", effectiveMessageIds: ["gone"], startSeq: 4, endSeq: 6 }),
  );
});

add("the -1/-1 no-claim sentinel is not a positional claim", [msg("fresh", { ledgerSeq: 3 })], (state) => {
  state.blocks.push(
    block({ blockId: "b1", effectiveMessageIds: ["gone"], startSeq: -1, endSeq: -1 }),
  );
});

add("a [0,0] interval is a real claim over seq 0", [msg("fresh", { ledgerSeq: 0 })], (state) => {
  state.blocks.push(
    block({ blockId: "b1", effectiveMessageIds: ["gone"], startSeq: 0, endSeq: 0 }),
  );
});

add("prunes the token snapshot to currently-present refs", [msg("m1")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["m1"] }));
  state.messageRefs.byRaw["m1"] = "m00001";
  state.messageRefs.byRef["m00001"] = "m1";
  state.tokenSnapshot = { m00001: 10, m00009: 3 };
});

add("keeps the snapshot untouched when its size already matches", [msg("m1")], (state) => {
  state.blocks.push(block({ blockId: "b1", effectiveMessageIds: ["m1"] }));
  state.messageRefs.byRaw["m1"] = "m00001";
  state.messageRefs.byRef["m00001"] = "m1";
  state.tokenSnapshot = { m00009: 3 };
});

add("carries the whole optional state surface through the clone", [msg("keep")], (state) => {
  state.blocks.push(
    block({ blockId: "b1", effectiveMessageIds: ["keep"], tier: 2, topic: "topic", active: false }),
  );
  state.absorbed = [
    {
      toolCallId: "call1",
      callMessageId: "mc1",
      resultMessageId: "mr1",
      absorbCallId: "ac1",
      summary: "absorbed",
      tokensReclaimed: 12,
      createdAt: 5,
    },
  ];
  state.rules = [{ id: "rule1", text: "remember" }];
  state.nextRuleId = 2;
  state.terminalStreak = 3;
  state.deadRefs = ["m00007"];
  state.hiddenOrphanRefs = ["m00008"];
  state.sweptOrphanCallIds = ["call2"];
  state.pendingOrphanSweepMinRef = 4;
  state.emergencyTruncateLatch = [{ ref: "m00009", text: "clip" }];
  state.renderDeferredRefs = ["m00010"];
  state.viewLatches = { m00011: { text: "latched", hidden: false } };
  state.viewLatchConfigDigest = "digest";
  state.refLedgerAligned = true;
  state.timestampsHighWaterRefSeq = 9;
  state.suppressMintingOnce = true;
  state.tsStamps = { m00012: 1700000000000 };
  state.lastPassIds = ["pass1"];
  state.nudge.anchors = { m00013: 7 };
  state.nudge.lastShownByTier = { 1: 3 };
  state.stats = { tokensCompressed: 100, compressionCount: 2, absorbedTokens: 5, storedCount: 1, retrievalCount: 4 };
  state.nextBlockId = 4;
  state.nextRunId = 5;
});

process.stdout.write(JSON.stringify({ cases }, null, 2) + "\n");

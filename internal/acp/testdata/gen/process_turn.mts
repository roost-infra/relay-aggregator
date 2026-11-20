// Generates testdata/process_turn.json from the upstream TypeScript kernel.
// Run from the kernel checkout:
//   node --import tsx <this file>
// The kernel source path is fixed to the local uphill checkout; the fixture is
// committed, so this script is a provenance artifact, not a test dependency.
import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { createCore } from "../../../../../Documents/deepseek/billion-context/kernel/src/compress.ts";
import { defaultConfig } from "../../../../../Documents/deepseek/billion-context/kernel/src/config.ts";
import { createInitialState } from "../../../../../Documents/deepseek/billion-context/kernel/src/state.ts";
import { renderNudgeText } from "../../../../../Documents/deepseek/billion-context/kernel/src/nudge-text.ts";
import { defaultPrompts, resolvePrompts } from "../../../../../Documents/deepseek/billion-context/kernel/src/prompts.ts";

const fixedNow = 1700000000000;
Date.now = () => fixedNow;

function config(overrides = {}) {
  return defaultConfig(overrides.modelContextLimit ?? 100_000, overrides);
}

function user(id, text) {
  return { id, role: "user", contentType: "text", text };
}
function assistant(id, text) {
  return { id, role: "assistant", contentType: "text", text };
}
function toolCall(id, callId, name, text) {
  return { id, role: "assistant", contentType: "tool-call", toolName: name, toolCallId: callId, text };
}
function toolResult(id, callId, name, text) {
  return { id, role: "tool", contentType: "tool-result", toolName: name, toolCallId: callId, text };
}
function reasoning(id, text) {
  return { id, role: "assistant", contentType: "reasoning", text };
}

const long = (label, n) => `${label} ` + "lorem ipsum dolor sit amet ".repeat(Math.ceil(n / 27)).slice(0, n);

function scenario(name, cfg, steps) {
  return { name, config: cfg, steps };
}

function processStep(overrides) {
  return { kind: "processTurn", ...overrides };
}
function applyStep(ranges, overrides) {
  return { kind: "applyCompression", ranges, ...overrides };
}

const scenarios = [];

// 1. Single turn, below every nudge band.
scenarios.push(
  scenario("single-turn", config({}), [
    processStep({
      messages: [user("u1", "hello there"), assistant("a1", "hi, how can I help?")],
      tokenCount: 1000,
    }),
  ]),
);

// 2. Multi-turn growth: nudge fires (T1), then an accepted fold, then a quiet
//    turn that sees the folded state.
{
  const messages = [
    user("u1", long("question one", 400)),
    assistant("a1", long("answer one", 700)),
    user("u2", long("question two", 400)),
    assistant("a2", long("answer two", 700)),
    user("u3", long("question three", 400)),
    assistant("a3", long("answer three", 700)),
    user("u4", "latest ask"),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 1,
    preserveRecentTokens: 50,
    nudge: { growthFloor: 100, growthCap: 100, minGrowthFloor: 20, minGrowthRatio: 0.1 },
    compress: { minCompressRange: 100, minSummaryLength: 10, maxSummaryLength: 20000 },
  });
  const first = processStep({ messages, tokenCount: 50_000, tokenCountSource: "usage" });
  const second = applyStep(
    [
      {
        startRef: "m00001",
        endRef: "m00006",
        summary: "Summarised the first three exchanges about lorem ipsum.",
      },
    ],
    { expectNudgeFromPrevious: true },
  );
  const third = processStep({ tokenCount: 400, tokenCountSource: "usage" });
  scenarios.push(scenario("multi-turn-accept", cfg, [first, second, third]));
}

// 3. Protected tail: last user message and recent window never fold.
{
  const messages = [
    user("u1", long("early question", 500)),
    assistant("a1", long("early answer", 900)),
    toolCall("c1", "call-1", "read", '{"path":"/tmp/a"}'),
    toolResult("r1", "call-1", "read", long("file body", 1200)),
    user("u2", long("follow up", 300)),
    assistant("a2", long("follow up answer", 1200)),
    user("u3", "protected latest question"),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 2,
    preserveRecentTokens: 100,
    protectedTools: ["read"],
    nudge: { growthFloor: 100, growthCap: 100, minGrowthFloor: 20, minGrowthRatio: 0.1 },
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("protected-tail", cfg, [
      processStep({ messages, tokenCount: 50_000 }),
      applyStep([
        { startRef: "m00001", endRef: "m00002", summary: "Fold the early exchange." },
        { startRef: "m00003", endRef: "m00004", summary: "Fold the protected tool exchange." },
      ]),
      processStep({ tokenCount: 45_000 }),
    ]),
  );
}

// 4. Rejection: range entirely inside the protected zone + unknown refs.
{
  const messages = [
    user("u1", long("first", 400)),
    assistant("a1", long("second", 400)),
    user("u2", long("third", 400)),
    assistant("a2", long("fourth", 400)),
    user("u3", "tail"),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 2,
    preserveRecentTokens: 100,
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("reject-paths", cfg, [
      processStep({ messages, tokenCount: 10_000 }),
      applyStep([{ startRef: "m00004", endRef: "m00005", summary: "too late tail" }]),
      applyStep([{ startRef: "m09999", endRef: "m10000", summary: "unknown refs" }]),
      applyStep([{ startRef: "m00001", endRef: "m00002", summary: "" }]),
    ]),
  );
}

// 5. Tier 2 distill: prebuilt tier-1 blocks reach the count trigger.
{
  const messages = [user("u1", long("start", 300)), assistant("a1", long("reply", 300))];
  const cfg = config({
    modelContextLimit: 100_000,
    tiers: { enabled: true, tier2Trigger: 2, tier3Trigger: 2 },
    nudge: { growthFloor: 100, growthCap: 100, minGrowthFloor: 20, minGrowthRatio: 0.1 },
    compress: { minCompressRange: 100, minSummaryLength: 10 },
    preserveRecentMessages: 1,
  });
  scenarios.push(
    scenario("tier2-count", cfg, [
      processStep({ messages, tokenCount: 50_000 }),
      {
        kind: "mutate",
        addBlocks: [
          {
            blockId: "b1",
            runId: "r1",
            tier: 1,
            summary: "tier one block alpha",
            directMessageIds: ["x1"],
            effectiveMessageIds: ["x1"],
            directBlockIds: [],
            compressedTokens: 500,
            createdAt: fixedNow,
            survivedCount: 1,
            generation: "young",
            active: true,
          },
          {
            blockId: "b2",
            runId: "r2",
            tier: 1,
            summary: "tier one block beta",
            directMessageIds: ["x2"],
            effectiveMessageIds: ["x2"],
            directBlockIds: [],
            compressedTokens: 500,
            createdAt: fixedNow,
            survivedCount: 1,
            generation: "young",
            active: true,
          },
        ],
      },
      processStep({ tokenCount: 50_000 }),
    ]),
  );
}

// 6. Pressure band with no viable content: everything is recent.
{
  const messages = [user("u1", long("only", 300)), assistant("a1", long("reply", 300))];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 5,
    preserveRecentTokens: 10_000,
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("no-viable-pressure", cfg, [processStep({ messages, tokenCount: 82_000, tokenCountSource: "usage" })]),
  );
}

// 7. Estimate-grade pressure hold (failed-open) + refold after restore.
{
  const messages = [
    user("u1", long("alpha", 800)),
    assistant("a1", long("beta", 800)),
    user("u2", long("gamma", 800)),
    assistant("a2", long("delta", 800)),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 0,
    preserveRecentTokens: 0,
    nudge: {
      growthFloor: 100,
      growthCap: 100,
      minGrowthFloor: 20,
      minGrowthRatio: 0.1,
      requireUsageSampleForPressure: true,
      maxEstimateHoldRounds: 2,
    },
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("estimate-hold", cfg, [
      processStep({ messages, tokenCount: 90_000, tokenCountSource: "estimate" }),
      processStep({ messages, tokenCount: 90_000, tokenCountSource: "estimate" }),
      processStep({ messages, tokenCount: 90_000, tokenCountSource: "estimate" }),
      processStep({ messages, tokenCount: 90_000, tokenCountSource: "estimate" }),
    ]),
  );
}

// 8. Overlap + reversed refs + block-boundary distill.
{
  const messages = [
    user("u1", long("one", 400)),
    assistant("a1", long("two", 400)),
    user("u2", long("three", 400)),
    assistant("a2", long("four", 400)),
    user("u3", long("five", 400)),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 0,
    preserveRecentTokens: 0,
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("overlap-reversed", cfg, [
      processStep({ messages, tokenCount: 10_000 }),
      applyStep([
        { startRef: "m00002", endRef: "m00001", summary: "reversed span summary" },
        { startRef: "m00001", endRef: "m00003", summary: "overlapping span summary" },
      ]),
      applyStep([{ startRef: "b1", endRef: "b1", summary: "block boundary distill summary" }]),
    ]),
  );
}

// 9. Tier 3 condense: two tier-2 blocks hit the count trigger.
{
  const messages = [user("u1", long("start", 300)), assistant("a1", long("reply", 300))];
  const cfg = config({
    modelContextLimit: 100_000,
    tiers: { enabled: true, tier2Trigger: 60, tier3Trigger: 2 },
    nudge: { growthFloor: 100, growthCap: 100, minGrowthFloor: 20, minGrowthRatio: 0.1 },
    compress: { minCompressRange: 100, minSummaryLength: 10 },
    preserveRecentMessages: 1,
  });
  scenarios.push(
    scenario("tier3-count", cfg, [
      processStep({ messages, tokenCount: 50_000 }),
      {
        kind: "mutate",
        addBlocks: [
          {
            blockId: "b1", runId: "r1", tier: 2, summary: "tier two alpha",
            directMessageIds: ["y1"], effectiveMessageIds: ["y1"], directBlockIds: [],
            compressedTokens: 500, createdAt: fixedNow, survivedCount: 1, generation: "young", active: true,
          },
          {
            blockId: "b2", runId: "r2", tier: 2, summary: "tier two beta",
            directMessageIds: ["y2"], effectiveMessageIds: ["y2"], directBlockIds: [],
            compressedTokens: 500, createdAt: fixedNow, survivedCount: 1, generation: "young", active: true,
          },
        ],
      },
      processStep({ tokenCount: 50_000 }),
    ]),
  );
}

// 10. Merge two active blocks (block-boundary distill) after a real fold.
{
  const messages = [
    user("u1", long("merge one", 600)),
    assistant("a1", long("merge two", 600)),
    user("u2", long("merge three", 600)),
    assistant("a2", long("merge four", 600)),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 0,
    preserveRecentTokens: 0,
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("merge-blocks", cfg, [
      processStep({ messages, tokenCount: 10_000 }),
      applyStep([
        { startRef: "m00001", endRef: "m00002", summary: "first folded block summary" },
        { startRef: "m00003", endRef: "m00004", summary: "second folded block summary" },
      ]),
      processStep({ tokenCount: 5_000 }),
      applyStep([{ startRef: "b1", endRef: "b2", summary: "merged tier two summary" }]),
      processStep({ tokenCount: 2_000 }),
    ]),
  );
}

// 11. Batch rejection: a valid fold plus an invalid summary.
{
  const messages = [
    user("u1", long("batch one", 400)),
    assistant("a1", long("batch two", 400)),
    user("u2", long("batch three", 400)),
    assistant("a2", long("batch four", 400)),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 0,
    preserveRecentTokens: 0,
    compress: { minCompressRange: 100, minSummaryLength: 20 },
  });
  scenarios.push(
    scenario("batch-reject", cfg, [
      processStep({ messages, tokenCount: 10_000 }),
      applyStep([
        { startRef: "m00001", endRef: "m00002", summary: "a valid summary for the first half." },
        { startRef: "m00003", endRef: "m00004", summary: "short" },
      ]),
      applyStep([
        { startRef: "m00001", endRef: "m00002", summary: "a valid summary for the first half." },
      ]),
      applyStep([
        { startRef: "m00001", endRef: "m00002", summary: "x".repeat(30) },
      ]),
    ]),
  );
}

// 12. Media refs: ref-recoverable media rides the folded summary.
{
  const messages = [
    {
      id: "u1", role: "user", contentType: "text", text: long("see image", 400),
      rawOpenaiContent: { type: "image_url", image_url: { url: "https://example.com/a.png" } },
    },
    assistant("a1", long("image answer", 400)),
    user("u2", long("next", 400)),
    assistant("a2", long("next answer", 400)),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 0,
    preserveRecentTokens: 0,
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("media-refs", cfg, [
      processStep({ messages, tokenCount: 10_000 }),
      applyStep([{ startRef: "m00001", endRef: "m00002", summary: "image exchange summary" }]),
    ]),
  );
}

// 13. Reasoning/tool integrity + render strategies.
{
  const messages = [
    reasoning("rs1", "thinking about the call"),
    toolCall("c1", "call-9", "read", '{"path":"/tmp/x"}'),
    toolResult("r1", "call-9", "read", long("tool output", 900)),
    user("u1", long("follow up", 400)),
    assistant("a1", long("answer", 400)),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 0,
    preserveRecentTokens: 0,
    compress: { minCompressRange: 50, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("reasoning-pairs", cfg, [
      processStep({ messages, tokenCount: 10_000, renderTags: "text-only" }),
      applyStep([{ startRef: "m00001", endRef: "m00004", summary: "turn with reasoning and tool output." }]),
      processStep({ tokenCount: 5_000, renderTags: "none" }),
    ]),
  );
}

// 14. Thinking tokens + estimate source below the band.
{
  const messages = [
    { id: "u1", role: "user", contentType: "text", text: long("thinking", 300), thinkingTokens: 250 },
    assistant("a1", long("reply", 300)),
  ];
  const cfg = config({ modelContextLimit: 100_000, preserveRecentMessages: 0, preserveRecentTokens: 0 });
  scenarios.push(
    scenario("thinking-tokens", cfg, [
      processStep({ messages, tokenCount: 500, tokenCountSource: "estimate" }),
    ]),
  );
}

// 15. Absorb enabled: forced prompt append + view latch/digest write.
{
  const messages = [
    user("u1", long("absorb start", 200)),
    assistant("a1", long("absorb reply", 200)),
    toolCall("c1", "call-a", "read", '{"path":"/tmp/a"}'),
    toolResult("r1", "call-a", "read", long("big tool body", 3000)),
    user("u2", "carry on"),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 1,
    preserveRecentTokens: 100,
    absorb: { enabled: true, toolName: "absorb", minToolTokens: 50, contextThresholdPct: 0, excludeTools: [] },
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("absorb-enabled", cfg, [
      processStep({ messages, tokenCount: 10_000 }),
      processStep({ messages, tokenCount: 10_500 }),
    ]),
  );
}

// 16. CCR enabled: stored placeholders + content store threading + latch.
{
  const messages = [
    user("u1", long("ccr start", 200)),
    toolCall("c1", "call-c", "read", '{"path":"/tmp/c"}'),
    toolResult("r1", "call-c", "read", long("ccr large tool body", 4000)),
    user("u2", "continue"),
  ];
  const cfg = config({
    modelContextLimit: 100_000,
    preserveRecentMessages: 1,
    preserveRecentTokens: 100,
    ccr: { enabled: true, toolName: "acp_retrieve", minToolTokens: 50, excludeTools: [], maxHeadChars: 96 },
    compress: { minCompressRange: 100, minSummaryLength: 10 },
  });
  scenarios.push(
    scenario("ccr-enabled", cfg, [
      processStep({ messages, tokenCount: 10_000 }),
      processStep({ messages, tokenCount: 10_500 }),
    ]),
  );
}

// Execute the scenarios.
const output = [];
for (const entry of scenarios) {
  const core = createCore();
  let state = createInitialState();
  let messages = [];
  let contentStore;
  const steps = [];
  for (const step of entry.steps) {
    if (step.kind === "mutate") {
      for (const block of step.addBlocks ?? []) {
        state = { ...state, blocks: [...state.blocks, structuredClone(block)] };
      }
      steps.push({ kind: "mutate", addBlocks: step.addBlocks ?? [] });
      continue;
    }
    if (step.kind === "processTurn") {
      const input = {
        messages: step.messages ?? messages,
        state,
        config: entry.config,
        tokenCount: step.tokenCount,
        tokenCountSource: step.tokenCountSource,
        renderTags: step.renderTags,
        contentStore,
      };
      const result = core.processTurn(input);
      messages = result.messages;
      state = result.state;
      contentStore = result.contentStore;
      steps.push({
        kind: "processTurn",
        messages: step.messages ?? null,
        tokenCount: step.tokenCount,
        tokenCountSource: step.tokenCountSource ?? null,
        renderTags: step.renderTags ?? null,
        expected: {
          messages: result.messages,
          state: result.state,
          nudge: result.nudge ?? null,
          renderedNudge: result.nudge
            ? {
                plain: renderNudgeText(result.nudge),
                anthropic: renderNudgeText(result.nudge, defaultPrompts, {}, "anthropic"),
                emergencyVoice: renderNudgeText(result.nudge, defaultPrompts, {
                  efficiencyNote: null,
                  emergencyHeader: null,
                  t2Guidance: null,
                  t3Guidance: null,
                }).voice,
              }
            : null,
          terminalEscape: result.terminalEscape ?? null,
          truncationSkipped: result.truncationSkipped ?? null,
        },
      });
      continue;
    }
    const result = core.applyCompression({
      ranges: step.ranges,
      messages,
      state,
      config: entry.config,
    });
    state = result.state;
    steps.push({
      kind: "applyCompression",
      ranges: step.ranges,
      expected: result,
    });
  }
  output.push({ name: entry.name, config: entry.config, steps });
}

const target = fileURLToPath(new URL("../process_turn.json", import.meta.url));
const promptsFixture = {
  defaults: defaultPrompts,
  languagePreserved: resolvePrompts(undefined, { languagePreservation: true }),
};
writeFileSync(target, JSON.stringify({ now: fixedNow, prompts: promptsFixture, scenarios: output }, null, 2) + "\n");
console.log(`wrote ${output.length} scenarios to ${target}`);

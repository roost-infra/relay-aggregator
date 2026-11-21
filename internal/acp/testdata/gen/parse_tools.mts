// Generates testdata/parse_tools.json from the upstream TypeScript kernel.
// Run from the kernel checkout:
//   node --import tsx <this file>
import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { parseCompressArgs } from "../../../../../Documents/deepseek/billion-context/kernel/src/parse-compress-input.ts";
import {
  parseCompressInput,
  buildCompressSystemPrompt,
  buildCompressTextSystemPrompt,
  buildCompressHybridSystemPrompt,
  buildBlockOpsSystemPrompt,
  COMPRESS_PARAMETERS,
  COMPRESS_TOOL,
} from "../../../../../Documents/deepseek/billion-context/kernel/src/compress-tools.ts";
import { defaultPrompts } from "../../../../../Documents/deepseek/billion-context/kernel/src/prompts.ts";
import { renderNudgeText } from "../../../../../Documents/deepseek/billion-context/kernel/src/nudge-text.ts";
import {
  classifyTurn,
  renderSteeringBlock,
  applySteeringToPrompt,
  clampEffortToFloor,
  resolveVerbosityLevel,
  resolveOutputSteeringConfig,
  decideOutputSteering,
} from "../../../../../Documents/deepseek/billion-context/kernel/src/output-steering.ts";

const parseCases = [
  { name: "object array", input: { content: [{ startRef: "m1", endRef: "m2", summary: "hello" }] } },
  { name: "canonical string", input: '{"content":[{"startRef":"m1","endRef":"m2","summary":"hi"}]}' },
  { name: "fenced", input: '```json\n{"content":[{"startRef":"m1","endRef":"m2","summary":"hi"}]}\n```' },
  { name: "trailing comma", input: '{"content":[{"startRef":"m1","endRef":"m2","summary":"hi"},]}' },
  { name: "raw newline", input: '{"content":[{"startRef":"m1","endRef":"m2","summary":"line one\nline two"}]}' },
  { name: "single quotes", input: "{'content':[{'startRef':'m1','endRef':'m2','summary':'hi'}]}" },
  {
    name: "truncated",
    input: '{"content":[{"startRef":"m1","endRef":"m2","summary":"complete"},{"startRef":"m3","endRef":"m4","summ',
  },
  { name: "line form", input: '{"content":["m00150–m00220 topic\\nsummary body","m00300–m00310\\nsecond body"]}' },
  { name: "flat summary", input: { content: "the actual summary text", startId: "m10", endId: "m20", topic: "flat" } },
  { name: "stringified array", input: { content: '[{"startRef":"m1","endRef":"m2","summary":"hi"}]' } },
  { name: "single object content", input: { content: { startRef: "m1", endRef: "m2", summary: "hi" } } },
  { name: "nested ranges", input: { content: { ranges: [{ startRef: "m1", endRef: "m2", summary: "hi" }] } } },
  { name: "missing content", input: { startRef: "m1", endRef: "m2", summary: "hi" } },
  { name: "missing content only keys", input: { ranges: [] } },
  { name: "non object", input: 42 },
  { name: "bare array", input: [1, 2] },
  { name: "empty string", input: "" },
  { name: "garbage", input: "not json at all" },
  { name: "bad entries", input: { content: [{ startRef: "m1" }, { startRef: "m1", endRef: "m2", summary: "ok" }] } },
  { name: "top topic", input: { content: [{ startRef: "m1", endRef: "m2", summary: "hi" }], topic: "top", summaryMaxChars: 500 } },
  { name: "call id", input: { content: [{ startId: "m1", endId: "m2", summary: "hi" }] }, callId: "call-7" },
  { name: "header only sibling", input: { content: ["m00150–m00220 topic", "## TASK\nbody text"] } },
  { name: "unrecognized separator", input: { content: ["m00150 -> m00220 topic\nbody"] } },
  { name: "stringified entry", input: { content: '{"startRef":"m1","endRef":"m2","summary":"hi"}' } },
  { name: "double stringified", input: JSON.stringify('{"content":[{"startRef":"m1","endRef":"m2","summary":"hi"}]}') },
];

const parseResults = parseCases.map((entry) => ({
  name: entry.name,
  input: entry.input,
  callId: entry.callId ?? null,
  result: parseCompressArgs(entry.input, entry.callId ? { callId: entry.callId } : undefined),
}));

const legacyCases = [
  { name: "legacy array", input: { content: [{ startRef: "m1", endRef: "m2", summary: "hi" }] } },
  { name: "legacy startId", input: { content: [{ startId: "m1", endId: "m2", summary: "hi", topic: "t" }] } },
  { name: "legacy single", input: { startRef: "m1", endRef: "m2", summary: "hi" } },
  { name: "legacy string content", input: { content: [{ startRef: "m1", endRef: "m2", summary: "hi" }] } },
  { name: "legacy string bad", input: { content: "not json" } },
  { name: "legacy not object", input: "text" },
  { name: "legacy empty", input: {} },
];
const legacyResults = legacyCases.map((entry) => {
  const warnings = [];
  const result = parseCompressInput(entry.input, entry.callId ?? undefined, (m) => warnings.push(m));
  return { name: entry.name, input: entry.input, callId: entry.callId ?? null, warnings, result };
});

const overrideSections = { tools: "CUSTOM TOOLS", summariesInContext: null, textTools: "CUSTOM TEXT TOOLS" };
const prompts = {
  function: buildCompressSystemPrompt(defaultPrompts),
  text: buildCompressTextSystemPrompt(defaultPrompts),
  hybrid: buildCompressHybridSystemPrompt(defaultPrompts),
  overridden: buildCompressSystemPrompt(defaultPrompts, overrideSections),
  blockOpsFunction: buildBlockOpsSystemPrompt("function"),
  blockOpsHybrid: buildBlockOpsSystemPrompt("hybrid"),
};

const steeringCases = {
  classify: [
    { messages: [], expected: classifyTurn([]) },
    { messages: [{ role: "user", text: "hello" }], expected: classifyTurn([{ role: "user", text: "hello" }]) },
    { messages: [{ role: "user", text: "  " }], expected: classifyTurn([{ role: "user", text: "  " }]) },
    {
      messages: [{ role: "user", blocks: [{ kind: "tool_result" }] }],
      expected: classifyTurn([{ role: "user", blocks: [{ kind: "tool_result" }] }]),
    },
    {
      messages: [{ role: "user", blocks: [{ kind: "tool_result", isError: true }] }],
      expected: classifyTurn([{ role: "user", blocks: [{ kind: "tool_result", isError: true }] }]),
    },
    {
      messages: [{ role: "user", blocks: [{ kind: "tool_result" }, { kind: "image" }] }],
      expected: classifyTurn([{ role: "user", blocks: [{ kind: "tool_result" }, { kind: "image" }] }]),
    },
    {
      messages: [{ role: "assistant", text: "no" }, { role: "user", blocks: [{ kind: "document" }] }],
      expected: classifyTurn([{ role: "assistant", text: "no" }, { role: "user", blocks: [{ kind: "document" }] }]),
    },
  ],
  steering: [
    { level: 0, expected: renderSteeringBlock(0) },
    { level: 1, expected: renderSteeringBlock(1) },
    { level: 4, expected: renderSteeringBlock(4) },
    { level: 9, expected: renderSteeringBlock(9) },
  ],
  placements: [
    { existing: "", block: "<acp_output_steering>\nX\n</acp_output_steering>" },
    { existing: "head prompt", block: "<acp_output_steering>\nX\n</acp_output_steering>" },
    {
      existing: "head\n\n<acp_output_steering>\nOLD\n</acp_output_steering>\n\ntail",
      block: "<acp_output_steering>\nNEW\n</acp_output_steering>",
    },
    {
      existing: "head\n\n<acp_output_steering>\nOLD\n</acp_output_steering>",
      block: "<acp_output_steering>\nNEW\n</acp_output_steering>",
    },
    {
      existing: "head\n\n<acp_output_steering>\nOLD unclosed",
      block: "<acp_output_steering>\nNEW\n</acp_output_steering>",
    },
  ],
  effort: [
    { current: "high", floor: "low" },
    { current: "low", floor: "low" },
    { current: "weird", floor: "low" },
    { current: 5, floor: "low" },
  ],
  verbosity: [
    { value: 2 },
    { value: 0 },
    { value: 7 },
    { value: "3" },
    { value: undefined },
  ],
  configs: [
    { value: { enabled: true, verbosityLevel: 3 } },
    { value: { enabled: true, verbosityLevel: 9, effortRouting: false } },
    { value: "nope" },
  ],
  decisions: [
    {
      config: { enabled: true, verbosityLevel: 3, effortRouting: true },
      messages: [{ role: "user", blocks: [{ kind: "tool_result" }] }],
    },
    {
      config: { enabled: true, verbosityLevel: 3, effortRouting: true },
      messages: [{ role: "user", text: "question" }],
    },
    {
      config: { enabled: false, verbosityLevel: 3, effortRouting: true },
      messages: [{ role: "user", blocks: [{ kind: "tool_result" }] }],
    },
  ],
};

const steeringResults = {
  classify: steeringCases.classify,
  steering: steeringCases.steering,
  placements: steeringCases.placements.map((entry) => ({
    existing: entry.existing,
    block: entry.block,
    result: applySteeringToPrompt(entry.existing, entry.block),
  })),
  effort: steeringCases.effort.map((entry) => ({
    current: entry.current,
    floor: entry.floor,
    result: clampEffortToFloor(entry.current, entry.floor),
  })),
  verbosity: steeringCases.verbosity.map((entry) => ({
    present: entry.value !== undefined,
    value: entry.value,
    result: resolveVerbosityLevel(entry.value),
  })),
  configs: steeringCases.configs.map((entry) => ({
    value: entry.value,
    result: resolveOutputSteeringConfig(entry.value),
  })),
  decisions: steeringCases.decisions.map((entry) => ({
    config: entry.config,
    messages: entry.messages,
    result: decideOutputSteering(entry.messages, entry.config),
  })),
};

const baseBreakdown = {
  usage: 0.6,
  growth: 12000,
  growthReference: 48000,
  effectiveThreshold: 25000,
  nudgeGrowthTokens: 50000,
  growthFloor: 22500,
  hasPendingNudge: 0,
  overLimit: 0,
  emergencyOverride: 0,
  pendingT1: 30000,
  pendingT2: 9000,
  pendingT3: 1000,
  maxPending: 30000,
  pressureDeferredNoSample: 0,
  estimateHoldStreak: 0,
  minPressureBenefit: 5000,
};
const ranges = [
  { startRef: "m00150", endRef: "m00160", startIndex: 10, endIndex: 20, count: 11, tokens: 20000, chars: 80000, toolPct: 40, textPct: 60, userMsgs: 2 },
  { startRef: "m00162", endRef: "m00170", startIndex: 22, endIndex: 30, count: 9, tokens: 10000, chars: 40000, toolPct: 100, textPct: 0, userMsgs: 0 },
];
const protectedRanges = [
  { startRef: "m00171", endRef: "m00172", count: 2, tokens: 4000, tools: ["read"], startIndex: 31, endIndex: 32 },
];
const blockSpans = [
  { blockId: "b1", tier: 1, startRef: "m00010", endRef: "m00030" },
  { blockId: "b2", tier: 2, startRef: "m00040", endRef: "m00080" },
];
const tier1Blocks = [
  { blockId: "b3", runId: "r3", tier: 1, summary: "alpha", directMessageIds: ["a"], effectiveMessageIds: ["a"], directBlockIds: [], compressedTokens: 12000, createdAt: 1, survivedCount: 2, generation: "young", active: true },
  { blockId: "b4", runId: "r4", tier: 1, summary: "beta", directMessageIds: ["b"], effectiveMessageIds: ["b"], directBlockIds: [], compressedTokens: 8000, createdAt: 1, survivedCount: 2, generation: "young", active: true },
];
const tier2Blocks = [
  { blockId: "b5", runId: "r5", tier: 2, summary: "gamma", directMessageIds: ["c"], effectiveMessageIds: ["c"], directBlockIds: [], compressedTokens: 5000, createdAt: 1, survivedCount: 2, generation: "young", active: true },
];
const decisions = {
  gentle: {
    shouldInject: true,
    reason: "T1 effective 30000 >= 50000",
    compressibleRanges: ranges,
    protectedRanges,
    activeBlockSpans: blockSpans,
    tierTargetBlocks: [],
    contextUsage: 0.6,
    tier: 1,
    breakdown: baseBreakdown,
    contextBreakdown: { system: 1000, tool: 20000, summaries: 3000, code: 500, text: 10000, total: 60000, growth: 12000 },
  },
  emergency: {
    shouldInject: true,
    reason: "EMERGENCY T1",
    compressibleRanges: ranges,
    protectedRanges: [],
    activeBlockSpans: blockSpans,
    tierTargetBlocks: [],
    contextUsage: 0.97,
    tier: 1,
    breakdown: { ...baseBreakdown, usage: 0.97, overLimit: 1, emergencyOverride: 1 },
    contextBreakdown: { system: 0, tool: 5000, summaries: 0, code: 0, text: 0, total: 60000, growth: 0 },
  },
  tier2: {
    shouldInject: true,
    reason: "T2 distill ready",
    compressibleRanges: [],
    protectedRanges: [],
    activeBlockSpans: blockSpans,
    tierTargetBlocks: tier1Blocks,
    contextUsage: 0.6,
    tier: 2,
    breakdown: { ...baseBreakdown, pendingT1: 0, pendingT2: 9000 },
    contextBreakdown: { system: 0, tool: 0, summaries: 3000, code: 0, text: 0, total: 60000, growth: 1000 },
  },
  tier2Emergency: {
    shouldInject: true,
    reason: "EMERGENCY T2",
    compressibleRanges: [],
    protectedRanges: [],
    activeBlockSpans: blockSpans,
    tierTargetBlocks: tier1Blocks,
    contextUsage: 0.97,
    tier: 2,
    breakdown: { ...baseBreakdown, usage: 0.97, overLimit: 1, emergencyOverride: 1 },
    contextBreakdown: { system: 0, tool: 0, summaries: 3000, code: 0, text: 0, total: 60000, growth: 1000 },
  },
  tier3: {
    shouldInject: true,
    reason: "T3 condense ready",
    compressibleRanges: [],
    protectedRanges: [],
    activeBlockSpans: [],
    tierTargetBlocks: tier2Blocks,
    contextUsage: 0.6,
    tier: 3,
    breakdown: { ...baseBreakdown, pendingT1: 0, pendingT2: 0, pendingT3: 1000 },
    contextBreakdown: { system: 0, tool: 0, summaries: 3000, code: 0, text: 0, total: 60000, growth: 1000 },
  },
  none: {
    shouldInject: false,
    reason: "growth 100 < floor 22500",
    compressibleRanges: [],
    protectedRanges: [],
    activeBlockSpans: [],
    tierTargetBlocks: [],
    contextUsage: 0.2,
    tier: null,
    breakdown: baseBreakdown,
    contextBreakdown: { system: 0, tool: 0, summaries: 0, code: 0, text: 0, total: 1000, growth: 0 },
  },
};
const customSections = {
  efficiencyNote: "EFFICIENCY HEAD",
  emergencyHeader: "EMERGENCY HEAD",
  t2Guidance: "G2 GUIDANCE",
  t3Guidance: "G3 GUIDANCE",
};
const renderCases = [];
for (const [name, decision] of Object.entries(decisions)) {
  renderCases.push({
    name,
    decision,
    variants: [
      { label: "plain", result: renderNudgeText(decision) },
      { label: "anthropic", result: renderNudgeText(decision, defaultPrompts, {}, "anthropic") },
      { label: "customSections", result: renderNudgeText(decision, defaultPrompts, customSections) },
    ],
  });
}

const target = fileURLToPath(new URL("../parse_tools.json", import.meta.url));
writeFileSync(
  target,
  JSON.stringify(
    {
      parse: parseResults,
      legacy: legacyResults,
      prompts,
      toolSchemas: { parameters: COMPRESS_PARAMETERS, tool: COMPRESS_TOOL },
      steering: steeringResults,
      nudgeText: renderCases,
    },
    null,
    2,
  ) + "\n",
);
console.log(`wrote parse_tools.json`);

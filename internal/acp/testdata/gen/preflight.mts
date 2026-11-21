// Golden-fixture generator for the Go port of the proxy preflight slice.
//
// Regenerate from the billion-context checkout:
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/preflight.mts \
//     > <relay-aggregator>/internal/acp/testdata/preflight.json
//
// The checkout needs its proxy source's runtime deps; when node_modules is not
// installed, the Go testdata/gen/README.md documents the stubs used to import
// the modules (undici/jsonc-parser/node-forge/fzstd/ws/semver/tar) and the
// global-fetch dispatcher shim (preload-undici-shim.mjs).
//
// Determinism: BILI_REPLAY_RETRY_BASE_MS=1 keeps the preflight replay backoff
// sub-millisecond; the summary-candidate retry seam
// (_setSummaryRetryDelayForTest(0)) removes its 1s sleeps. Fixtures record the
// exact request bytes plus the scheduled retry delays, never wall-clock.

import { pathToFileURL } from "node:url";
import { join } from "node:path";

process.env.BILI_REPLAY_RETRY_BASE_MS = "1";
delete process.env.BILI_MESSAGE_TIMESTAMPS;
const kernelRoot = process.env.KERNEL_SRC;
if (!kernelRoot) throw new Error("set KERNEL_SRC to the kernel/src directory");
const proxyRoot = process.env.PROXY_SRC ?? join(kernelRoot, "..", "..", "src");
const load = async (base: string, name: string): Promise<any> =>
  await import(pathToFileURL(join(base, name)).href);
const loadKernel = async (name: string) => await load(kernelRoot, name);
const loadProxy = async (name: string) => await load(proxyRoot, name);

const kernel = await loadKernel("index.ts");
const pre = await loadProxy("preflight.ts");
const ext = await loadProxy("external-summary.ts");
const settings = await loadProxy("external-summary-settings.ts");
const httpModule = await loadProxy("external-summary-http.ts");

const json = (value: unknown): any => (value === undefined ? null : JSON.parse(JSON.stringify(value)));

// ---------------------------------------------------------------------------
// pure: payloads / split / estimates / digest / extraction
// ---------------------------------------------------------------------------

const payloadCases: any[] = [];
const addPayload = (name: string, args: any[]) => {
  payloadCases.push({ name, args: json(args), outputText: JSON.stringify(pre.summaryPayload(...args)) });
};
for (const protocol of ["anthropic", "openai", "responses", "google"]) {
  addPayload(`${protocol} plain`, [protocol, "test-model-preflight", "SYSTEM", "CONTENT", false, true]);
  addPayload(`${protocol} stream+window`, [protocol, "test-model-preflight", "SYSTEM", "CONTENT", true, true, "summary.invalid", 12000]);
  addPayload(`${protocol} no-max-output`, [protocol, "test-model-preflight", "SYSTEM", "CONTENT", false, false]);
}
addPayload("anthropic billing block", ["anthropic", "m", "SYSTEM", "C", false, true, undefined, undefined, { type: "text", text: "x-anthropic-billing-header: abc" }]);
addPayload("responses codex client", ["responses", "m", "SYSTEM", "C", false, true, undefined, undefined, undefined, true]);
addPayload("google ignores window clamp", ["google", "m", "S", "C", true, true, "h", 100]);

const splitCases = [
  "abcdefghij",
  "a".repeat(100),
  "x".repeat(40) + "😀".repeat(10) + "y".repeat(40),
  "汉字".repeat(50),
];
const splitFixture = splitCases.map((content, index) => ({
  name: `split-${index}`,
  content,
  budget: index === 0 ? 4 : 50,
  chunks: pre.splitSummaryContent(content, index === 0 ? 4 : 50, (text: string) => text.length),
}));

const estimateMessages = [
  { id: "h_0123456789abcdef", role: "user", contentType: "text", text: "hello 世界" },
  { id: "h_0123456789abcdef_2", role: "assistant", contentType: "text", text: "x".repeat(400), thinkingTokens: 50 },
  { id: "m00001", role: "user", contentType: "text", text: "not-memoized" },
  { id: "h_aaaaaaaaaaaaaaaa", role: "tool-call", contentType: "tool-call", text: "{\"a\":1}", toolName: "bash" },
];
const estimateFixture = {
  core: { tokens: pre.estimateCoreMessages(estimateMessages) },
  upper: pre.estimateCoreMessagesUpper(estimateMessages),
  upperBytes: pre.estimateCoreMessagesUpperBytes(estimateMessages),
  rawBody: (() => {
    const body = { messages: [{ text: "a".repeat(100) }], tools: [{ description: "b".repeat(50) }], system: "c".repeat(30), image_url: "data:image/png;base64," + "z".repeat(1000), data: "ignored" };
    return { tokens: pre.estimateRawBodyTokens(body), breakdown: pre.estimateRawBodyBreakdown(body) };
  })(),
  duplication: pre.measureCoreTextDuplication([
    { id: "a", role: "user", contentType: "text", text: "same" },
    { id: "b", role: "assistant", contentType: "text", text: "same" },
    { id: "c", role: "user", contentType: "text", text: "other" },
    { id: "d", role: "user", contentType: "text", text: "<acp tokens=\"1\" type=\"text\">m00001</acp>same" },
  ]),
};

const digestCases = [
  {
    name: "digest basic",
    entries: [
      { ref: "m00001", label: "user", text: "hello world" },
      { ref: "m00002", label: "assistant tool-call bash", text: "ls -la\nsome output" },
      { ref: "m00003", label: "tool result bash", text: "file1 file2" },
    ],
    startRef: "m00001",
    endRef: "m00003",
    opts: { minSummaryLength: 50, shrinkBound: 100000, maxSummary: 20000 },
  },
  {
    name: "digest tight budget",
    entries: [
      { ref: "m00001", label: "user", text: "x".repeat(200) },
      { ref: "m00002", label: "user", text: "y".repeat(200) },
    ],
    startRef: "m00001",
    endRef: "m00002",
    opts: { minSummaryLength: 50, shrinkBound: 400, maxSummary: 120 },
  },
  {
    name: "digest empty entries",
    entries: [],
    startRef: "m1",
    endRef: "m2",
    opts: { minSummaryLength: 50, shrinkBound: 1000, maxSummary: 0 },
  },
].map((item) => ({ ...item, output: pre.deterministicDigest(item.entries, item.startRef, item.endRef, { ...item.opts, countText: (text: string) => text.length }) }));

const sseCases = [
  {
    name: "anthropic sse",
    protocol: "anthropic",
    text: "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello \"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"world\"}}\n\n",
  },
  {
    name: "openai sse crlf",
    protocol: "openai",
    text: "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\" there\"}}]}\r\n\r\n",
  },
  {
    name: "responses sse completed",
    protocol: "responses",
    text: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"part\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"final text\"}]}]}}\n\n",
  },
  {
    name: "responses sse failed invalidates",
    protocol: "responses",
    text: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"lost\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"boom\"}}}\n\n",
  },
  {
    name: "anthropic sse truncated no terminator",
    protocol: "anthropic",
    text: "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}",
  },
  {
    name: "google sse thought skipped",
    protocol: "google",
    text: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"think\",\"thought\":true},{\"text\":\"answer\"}]}}]}\n\n",
  },
];
const sseFixture = sseCases.map((item) => ({ ...item, output: pre.extractSummaryFromSse(item.protocol, item.text) }));

const jsonCases = [
  { name: "anthropic json", protocol: "anthropic", value: { content: [{ type: "text", text: "a" }, { type: "thinking", thinking: "no" }, { type: "text", text: "b" }] } },
  { name: "openai json", protocol: "openai", value: { choices: [{ message: { content: "hi" } }] } },
  { name: "openai parts", protocol: "openai", value: { choices: [{ message: { content: [{ text: "a" }, { type: "x" }, { text: "b" }] } }] } },
  { name: "google array", protocol: "google", value: [{ candidates: [{ content: { parts: [{ text: "a" }] } }] }, { candidates: [{ content: { parts: [{ text: "b", thought: true }, { text: "c" }] } }] }] },
  { name: "responses output_text", protocol: "responses", value: { output_text: "flat" } },
  { name: "responses message", protocol: "responses", value: { status: "completed", output: [{ type: "message", content: [{ type: "output_text", text: "ok" }, { type: "reasoning_text", text: "no" }] }, { type: "reasoning", content: [{ type: "reasoning_text", text: "no" }] }] } },
  { name: "responses incomplete", protocol: "responses", value: { status: "incomplete", output: [{ type: "message", content: [{ type: "output_text", text: "partial" }] }], incomplete_details: { reason: "max_output_tokens" } } },
];
const jsonFixture = jsonCases.map((item) => ({
  ...item,
  output: pre.extractSummaryText(item.protocol, item.value),
  diagnosis: pre.diagnoseEmptySummary("", item.value),
  sizeDriven: pre.emptySummaryIsSizeDriven(pre.diagnoseEmptySummary("", item.value)),
  deterministic: pre.isDeterministicEmptyCompletion(item.protocol, item.value),
}));

const diagnosisCases = [
  { name: "empty body", text: "", value: null },
  { name: "truncated data lines", text: "data: {\"a\"\ndata: {\"b\"\n", value: null },
  { name: "sse with events", text: "data: {\"choices\":[{\"delta\":{}}]}\n\n", value: null },
  { name: "plain json empty openai", text: "{\"choices\":[{\"finish_reason\":\"length\",\"message\":{\"content\":\"\"}}],\"model\":\"m1\"}", value: { choices: [{ finish_reason: "length", message: { content: "" } }], model: "m1" } },
  { name: "anthropic normal stop empty", text: "{\"stop_reason\":\"end_turn\",\"content\":[]}", value: { stop_reason: "end_turn", content: [] } },
  { name: "non-sse body", text: "upstream said no", value: null },
  { name: "in-stream error", text: "data: {\"type\":\"error\",\"error\":{\"message\":\"bad\"}}\n\n", value: null },
];
const diagnosisFixture = diagnosisCases.map((item) => ({
  ...item,
  output: pre.diagnoseEmptySummary(item.text, item.value),
  sizeDriven: pre.emptySummaryIsSizeDriven(pre.diagnoseEmptySummary(item.text, item.value)),
}));

const billingFixture = {
  extracted: json(pre.extractBillingAttributionBlock([{ type: "text", text: "  x-anthropic-billing-header: v=1" }, { type: "text", text: "other" }])),
  noneForString: pre.extractBillingAttributionBlock("x-anthropic-billing-header: v=1") ?? null,
  shapeRejection: pre.isCredentialShapeRejection(429, "{\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Error\"}}"),
  notShape: pre.isCredentialShapeRejection(429, "{\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Rate limited\"}}"),
};

const budgetClauseFixture = [
  [undefined, 50],
  [100, 50],
  [30, 50],
  [80, 50],
].map(([budget, min]) => ({ budget: budget ?? null, min, output: ext.summaryLengthBudgetClause(budget as any, min as number) }));

const describeFixture = [
  { status: "failed", reason: "invalid_plan", results: [] },
  { status: "finished", results: [{ status: "success", summary: "s", targetIndex: 0, attempts: [{ targetIndex: 0, outcome: "success" }] }, { status: "failed", reason: "exhausted", attempts: [{ targetIndex: 0, outcome: "error" }, { targetIndex: 1, outcome: "invalid_summary", detail: "summary 10 chars below floor 50" }] }] },
  { status: "deadline", results: [] },
].map((batch) => ({ batch: json(batch), output: ext.describeExternalSummaryFailure(batch as any) }));

// ---------------------------------------------------------------------------
// settings
// ---------------------------------------------------------------------------

const targetBase = (overrides: any = {}) => ({
  name: "primary", protocol: "anthropic", url: "https://api.example.com/v1/messages",
  model: "claude-test", apiKey: "sk-test", contextWindow: 128000, outputTokens: 8192, stream: false,
  ...overrides,
});
const settingsValid = [
  {
    name: "minimal enabled",
    raw: { enabled: true, targets: [targetBase()] },
  },
  {
    name: "budget + concurrency + autofold",
    raw: { enabled: true, targets: [targetBase(), targetBase({ name: "backup", protocol: "openai", url: "https://api.example.com/v1/chat/completions" })], budget: { totalTimeoutMs: 40000, targetTimeoutMs: 20000, maxSummaryBytes: 4096 }, concurrency: 8, autoFold: true, autoFoldTargetTokens: 100000 },
  },
  {
    name: "google endpoint",
    raw: { enabled: true, targets: [targetBase({ name: "g", protocol: "google", url: "https://generativelanguage.googleapis.com/v1beta/models/gemini-test:generateContent", model: "gemini-test" })] },
  },
  {
    name: "loopback http allowed",
    raw: { enabled: true, targets: [targetBase({ name: "local", url: "http://127.0.0.1:8080/v1/messages" })] },
  },
  {
    name: "disabled ignores targets",
    raw: { enabled: false, targets: "not-an-array" },
  },
];
const settingsFixture = {
  valid: settingsValid.map((item) => {
    try {
      return { name: item.name, raw: item.raw, parsed: json(settings.parseExternalSummarySettings(item.raw, { inlineKeys: true })) };
    } catch (error) {
      return { name: item.name, raw: item.raw, error: String((error as Error).message) };
    }
  }),
  invalid: [
    { name: "unknown key", raw: { enabled: true, targets: [targetBase()], bogus: 1 } },
    { name: "enabled not boolean", raw: { enabled: "yes" } },
    { name: "no targets", raw: { enabled: true, targets: [] } },
    { name: "http public", raw: { enabled: true, targets: [targetBase({ url: "http://api.example.com/v1/messages" })] } },
    { name: "both credentials", raw: { enabled: true, targets: [targetBase({ credentialRef: "env:KEY" })] } },
    { name: "bad credential ref", raw: { enabled: true, targets: [targetBase({ credentialRef: "plain", apiKey: undefined })] } },
    { name: "google mismatch", raw: { enabled: true, targets: [targetBase({ protocol: "google", url: "https://g.example.com/v1beta/models/gemini-test:generateContent", model: "other" })] } },
    { name: "bad concurrency", raw: { enabled: true, targets: [targetBase()], concurrency: 0 } },
    { name: "bad budget", raw: { enabled: true, targets: [targetBase()], budget: { totalTimeoutMs: 10 } } },
  ].map((item) => {
    try {
      settings.parseExternalSummarySettings(item.raw, { inlineKeys: true });
      return { name: item.name, raw: item.raw, error: null };
    } catch (error) {
      return { name: item.name, raw: item.raw, error: String((error as Error).message) };
    }
  }),
};

// ---------------------------------------------------------------------------
// preflightCompress scenarios
// ---------------------------------------------------------------------------

const messageSet = (count: number, chars: number) => {
  const messages: any[] = [];
  for (let i = 0; i < count; i++) {
    messages.push({
      id: "h_" + String(i).padStart(16, "0"),
      role: i % 2 === 0 ? "user" : "assistant",
      contentType: "text",
      text: String.fromCharCode(97 + (i % 26)).repeat(chars),
    });
  }
  return messages;
};
const summaryText = "S".repeat(80);
const anthropicOK = (text = summaryText) => ({ status: 200, body: JSON.stringify({ content: [{ type: "text", text: text }], stop_reason: "end_turn" }) });
const openaiOK = (text = summaryText) => ({ status: 200, body: JSON.stringify({ choices: [{ message: { content: text }, finish_reason: "stop" }] }) });
const responsesOK = (text = summaryText) => ({ status: 200, body: JSON.stringify({ status: "completed", output: [{ type: "message", content: [{ type: "output_text", text: text }] }] }) });
const responsesSSE = (text = summaryText) => ({ status: 200, body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + text + "\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n" });
const googleOK = (text = summaryText) => ({ status: 200, body: JSON.stringify([{ candidates: [{ content: { parts: [{ text: text }] }, finishReason: "STOP" }] }]) });
const emptyOK = () => ({ status: 200, body: JSON.stringify({ content: [], stop_reason: "end_turn" }) });

const scenarioBase = (overrides: any) => {
  const messagesSpec = overrides.messagesSpec ?? { count: 20, chars: 1200 };
  return {
    window: 4000,
    compressionTarget: 2500,
    protocol: "anthropic",
    model: "test-model-preflight",
    url: "https://summary.invalid/v1/messages",
    headers: {},
    stats: { lastInputTokens: 8000, lastInputTokensSource: "usage", compressCreditTokens: 0 },
    overrides: { compress: { minCompressRange: 1000 }, preserveRecentTokens: 1000, preserveRecentMessages: 2 },
    messagesSpec,
    ...overrides,
  };
};

const scenarios = [
  scenarioBase({
    name: "anthropic basic fold",
    responses: [anthropicOK(), anthropicOK(), anthropicOK(), anthropicOK(), anthropicOK()],
  }),
  scenarioBase({
    name: "openai non-stream fold",
    protocol: "openai",
    url: "https://summary.invalid/v1/chat/completions",
    responses: [openaiOK(), openaiOK(), openaiOK(), openaiOK(), openaiOK()],
  }),
  scenarioBase({
    name: "responses sse fold",
    protocol: "responses",
    url: "https://summary.invalid/v1/responses",
    headers: { "user-agent": "codex_cli_rs/1.0" },
    responses: [responsesSSE(), responsesSSE(), responsesSSE(), responsesSSE(), responsesSSE()],
  }),
  scenarioBase({
    name: "google array fold",
    protocol: "google",
    url: "https://summary.invalid/v1beta/models/test:generateContent",
    responses: [googleOK(), googleOK(), googleOK(), googleOK(), googleOK()],
  }),
  scenarioBase({
    name: "400 stream probe then sse",
    responses: [
      { status: 400, body: JSON.stringify({ error: { type: "invalid_request_error", message: "Stream must be set to true" } }) },
      anthropicOK(), anthropicOK(), anthropicOK(), anthropicOK(), anthropicOK(),
    ],
  }),
  scenarioBase({
    name: "transient empty retry then success",
    responses: [emptyOK(), anthropicOK(), anthropicOK(), anthropicOK(), anthropicOK(), anthropicOK()],
  }),
  scenarioBase({
    name: "deterministic empty sticky",
    responses: [emptyOK(), emptyOK(), emptyOK(), emptyOK(), emptyOK(), emptyOK(), emptyOK(), emptyOK()],
  }),
  scenarioBase({
    name: "external summary batch",
    external: { summaries: [summaryText, summaryText, summaryText, summaryText, summaryText, summaryText, summaryText, summaryText] },
    responses: [],
  }),
  scenarioBase({
    name: "emergency digest",
    window: 1000,
    compressionTarget: 1000,
    stats: { lastInputTokens: 0, lastInputTokensSource: "estimate", compressCreditTokens: 0 },
    unknownBaseline: true,
    messagesSpec: { count: 50, chars: 1200 },
    responses: [],
  }),
];

async function runPreflight(scenario: any) {
  const core = kernel.createCore();
  const state = kernel.createInitialState();
  const session: any = {
    id: "session-1",
    state,
    metadata: json(scenario.metadata ?? {}),
    stats: { lastInputTokens: 0, lastInputTokensSource: "", compressCreditTokens: 0, ...scenario.stats },
    blockContents: new Map(),
    contentStore: kernel.createContentStore(),
  };
  const config = kernel.defaultConfig(scenario.window, scenario.overrides ?? {});
  const requests: any[] = [];
  const queue = [...(scenario.responses ?? [])];
  globalThis.fetch = async (url: any, opts: any = {}) => {
    const headers: any = {};
    const rawHeaders = opts.headers ?? {};
    if (rawHeaders && typeof rawHeaders.forEach === "function") {
      rawHeaders.forEach((value: string, key: string) => { headers[key] = value; });
    } else {
      for (const key of Object.keys(rawHeaders)) headers[key] = rawHeaders[key];
    }
    requests.push({ url: String(url), method: opts.method ?? "POST", headers, body: String(opts.body ?? "") });
    const next = queue.length > 0 ? queue.shift()! : { status: 500, body: "no scripted response" };
    return new Response(next.body, { status: next.status, headers: next.headers ?? { "content-type": "application/json" } });
  };
  const externalWork: any[] = [];
  let externalSummary: any;
  if (scenario.external) {
    const stats = { calls: 0, attempts: 0 };
    externalSummary = {
      stats,
      async summarize(work: any[]) {
        externalWork.push(json(work));
        stats.calls += 1;
        stats.attempts += work.length;
        const results = work.map((_w: any, index: number) => ({
          status: "success", summary: scenario.external.summaries[index] ?? summaryText,
          targetIndex: 0, attempts: [{ targetIndex: 0, outcome: "success" }],
        }));
        return { status: "finished", results };
      },
    };
  }
  const deps: any = {
    core, session, config,
    compressionTarget: scenario.compressionTarget,
    compressReason: scenario.compressReason,
    prompts: kernel.defaultPrompts,
    protocol: scenario.protocol,
    url: scenario.url,
    headers: scenario.headers ?? {},
    model: scenario.model,
    log: () => {},
    imageReserve: scenario.imageReserve,
    wireOverhead: scenario.wireOverhead,
    unknownBaseline: scenario.unknownBaseline,
    forceStreamSummary: scenario.forceStreamSummary,
    streamSummaryOff: scenario.streamSummaryOff,
    viewDeltaCorrection: scenario.viewDeltaCorrection,
    externalSummary,
  };
  let result: any;
  let error: string | null = null;
  try {
    result = await pre.preflightCompress(deps, messageSet(scenario.messagesSpec.count, scenario.messagesSpec.chars));
  } catch (caught) {
    error = String((caught as Error)?.message ?? caught);
  }
  return {
    ...json({ ...scenario, responses: scenario.responses ?? [] }),
    name: scenario.name,
    requests,
    externalWork,
    result: json(result),
    error,
    state: sanitizeState(session.state),
    statsAfter: {
      lastInputTokens: session.stats.lastInputTokens,
      lastInputTokensSource: session.stats.lastInputTokensSource,
      compressCreditTokens: session.stats.compressCreditTokens,
    },
    metadata: filterMetadata(session.metadata),
  };
}

function sanitizeState(state: any): any {
  const copy = json(state);
  for (const block of copy.blocks ?? []) {
    delete block.createdAt;
    delete block.compressCallId;
    delete block.rewrittenAt;
    delete block.durationMs;
    delete block.previousSummary;
  }
  return copy;
}

const METADATA_KEYS = ["preflightDeadRanges", "deterministicEmptyProbe", "preflightStreamSummary", "preflightNoMaxOutputTokens"];
function filterMetadata(metadata: any): any {
  const out: any = {};
  for (const key of METADATA_KEYS) if (metadata?.[key] !== undefined) out[key] = json(metadata[key]);
  return out;
}

const preflightResults: any[] = [];
for (const scenario of scenarios) preflightResults.push(await runPreflight(scenario));

// ---------------------------------------------------------------------------
// external-summary HTTP candidate
// ---------------------------------------------------------------------------

const candidateScenarios = [
  {
    name: "anthropic json request",
    target: { protocol: "anthropic", url: "https://ext.invalid/v1/messages", model: "ext-model", headers: { "x-api-key": "sk-x" }, stream: false, contextWindow: 128000, outputTokens: 4096, sessionId: "sess-1" },
    work: { content: "SOURCE", instructions: "INSTRUCTIONS", reference: "REF" },
    responses: [{ status: 200, body: JSON.stringify({ content: [{ type: "text", text: "summary text" }], stop_reason: "end_turn" }) }],
  },
  {
    name: "openai sse request",
    target: { protocol: "openai", url: "https://ext.invalid/v1/chat/completions", model: "ext-model", headers: { authorization: "Bearer sk-y" }, stream: true },
    work: { content: "SOURCE", instructions: "INSTRUCTIONS" },
    responses: [{ status: 200, body: "data: {\"choices\":[{\"delta\":{\"content\":\"sum\"},\"finish_reason\":\"stop\"}]}\n\n" }],
  },
  {
    name: "retry transient then success",
    target: { protocol: "responses", url: "https://ext.invalid/v1/responses", model: "ext-model", headers: { authorization: "Bearer sk-z" } },
    work: { content: "SOURCE", instructions: "INSTRUCTIONS" },
    responses: [
      { status: 500, body: JSON.stringify({ error: { message: "oops" } }), headers: { "retry-after": "1" } },
      { status: 200, body: JSON.stringify({ status: "completed", output: [{ type: "message", content: [{ type: "output_text", text: "final" }] }] }) },
    ],
  },
  {
    name: "invalid summary too short",
    target: { protocol: "openai", url: "https://ext.invalid/v1/chat/completions", model: "ext-model", headers: {} },
    work: { content: "SOURCE", instructions: "INSTRUCTIONS", minSummaryChars: 50 },
    responses: [{ status: 200, body: JSON.stringify({ choices: [{ message: { content: "short" }, finish_reason: "stop" }] }) }],
  },
  {
    name: "opencode go session header",
    target: { protocol: "openai", url: "https://opencode.ai/zen/go/v1/chat/completions", model: "ext-model", headers: { authorization: "Bearer k" }, sessionId: "sess-9" },
    work: { content: "SOURCE", instructions: "INSTRUCTIONS" },
    responses: [{ status: 200, body: JSON.stringify({ choices: [{ message: { content: "ok" }, finish_reason: "stop" }] }) }],
  },
];

async function runCandidate(scenario: any) {
  httpModule._setSummaryRetryDelayForTest(0);
  const requests: any[] = [];
  const queue = [...scenario.responses];
  globalThis.fetch = async (url: any, opts: any = {}) => {
    const headers: any = {};
    const raw = opts.headers ?? {};
    if (raw && typeof raw.forEach === "function") raw.forEach((value: string, key: string) => { headers[key] = value; });
    else for (const key of Object.keys(raw)) headers[key] = raw[key];
    requests.push({ url: String(url), method: opts.method ?? "POST", headers, body: String(opts.body ?? "") });
    const next = queue.shift() ?? { status: 500, body: "unscripted" };
    return new Response(next.body, { status: next.status, headers: next.headers ?? { "content-type": "application/json" } });
  };
  const work: any = { ...scenario.work };
  if (work.minSummaryChars === undefined) delete work.minSummaryChars;
  const candidate = httpModule.createSummaryHttpCandidate(scenario.target, 1 << 20, { targetTimeoutMs: 25000, totalTimeoutMs: 50000 });
  try {
    const summary = await candidate.summarize(work, new AbortController().signal);
    return { name: scenario.name, target: json(scenario.target), work, requests, summary, error: null, delays: json(httpModule._summaryRetryDelaysForTest()) };
  } catch (error) {
    return { name: scenario.name, target: json(scenario.target), work, requests, summary: null, error: String((error as Error)?.message ?? error), delays: json(httpModule._summaryRetryDelaysForTest()) };
  }
}
const candidateResults: any[] = [];
for (const scenario of candidateScenarios) candidateResults.push(await runCandidate(scenario));

// ---------------------------------------------------------------------------
// external-summary executor
// ---------------------------------------------------------------------------

const budget = { totalTimeoutMs: 5000, targetTimeoutMs: 2000, maxSummaryBytes: 65536 };
async function runExecutor(name: string, work: any[], candidates: any[]) {
  const executor = new ext.ExternalSummaryExecutor(2);
  const result = await executor.executeBatch(work, candidates, budget);
  return { name, work, result: json(result) };
}
const executorFixture = [
  await runExecutor("first success", [{ content: "C", instructions: "I" }], [{ summarize: async () => "one" }, { summarize: async () => "two" }]),
  await runExecutor("failover", [{ content: "C", instructions: "I" }], [{ summarize: async () => { throw new Error("no"); } }, { summarize: async () => "backup" }]),
  await runExecutor("invalid then valid", [{ content: "C", instructions: "I", minSummaryChars: 10 }], [{ summarize: async () => "short" }, { summarize: async () => "long enough summary" }]),
  await runExecutor("all fail", [{ content: "C", instructions: "I" }], [{ summarize: async () => { throw new Error("x"); } }]),
  await runExecutor("batch dense prefix", [{ content: "A", instructions: "I" }, { content: "B", instructions: "I" }], [{ summarize: async (item: any) => "S:" + item.content }]),
  { name: "invalid plan", work: [], result: await runExecutor("invalid plan", [], [{ summarize: async () => "x" }]).then((r) => r.result) },
];

// ---------------------------------------------------------------------------
// emit
// ---------------------------------------------------------------------------

const fixture = {
  meta: {
    source: "billion-context proxy src/preflight.ts + src/external-summary*.ts",
    generatedBy: "testdata/gen/preflight.mts",
    node: process.version,
  },
  payloads: payloadCases,
  split: json(splitFixture),
  estimates: json(estimateFixture),
  digests: json(digestCases),
  extraction: { sse: json(sseFixture), json: json(jsonFixture), diagnosis: json(diagnosisFixture) },
  billing: json(billingFixture),
  budgetClause: json(budgetClauseFixture),
  describeFailure: json(describeFixture),
  settings: json(settingsFixture),
  preflight: json(preflightResults),
  external: { candidates: json(candidateResults), executor: json(executorFixture) },
};
process.stdout.write(JSON.stringify(fixture, null, 1) + "\n");

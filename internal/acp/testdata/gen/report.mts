// Golden-fixture generator for the Go port of kernel/src/report.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/report.mts \
//     > <relay-aggregator>/internal/acp/testdata/report.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { buildStatusReport, buildRecap } = (await import(
  pathToFileURL(join(root, "report.ts")).href
)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;
const { assignRefs } = (await import(pathToFileURL(join(root, "refs.ts")).href)) as any;
const { defaultConfig } = (await import(pathToFileURL(join(root, "config.ts")).href)) as any;
const { defaultCountTokens } = (await import(pathToFileURL(join(root, "tokenize.ts")).href)) as any;

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function user(id: string, text: string) {
  return { id, role: "user", contentType: "text", text };
}
function assistant(id: string, text: string) {
  return { id, role: "assistant", contentType: "text", text };
}
function reasoning(id: string, text: string) {
  return { id, role: "assistant", contentType: "reasoning", text };
}
function toolCall(id: string, callId: string, name: string, text: string) {
  return { id, role: "assistant", contentType: "tool-call", toolName: name, toolCallId: callId, text };
}
function toolResult(id: string, callId: string, name: string, text: string) {
  return { id, role: "tool", contentType: "tool-result", toolName: name, toolCallId: callId, text };
}

function block(overrides: Record<string, unknown>) {
  return {
    blockId: "b1",
    runId: "r1",
    tier: 1,
    summary: "block summary text",
    directMessageIds: [],
    effectiveMessageIds: [],
    directBlockIds: [],
    compressedTokens: 1000,
    createdAt: 0,
    survivedCount: 0,
    generation: "young",
    active: true,
    ...overrides,
  };
}

const long = (label: string, n: number) => `${label} ` + "lorem ipsum dolor sit amet ".repeat(Math.ceil(n / 27)).slice(0, n);

function makeSession() {
  const messages = [
    user("u1", long("please refactor", 300)),
    assistant("a1", long("working on it", 600)),
    reasoning("r1", long("plan the refactor", 200)),
    toolCall("c1", "call1", "read", '{"path":"src/parser.ts"}'),
    toolResult("t1", "call1", "read", long("file contents", 1800)),
    toolCall("c2", "call2", "bash", '{"cmd":"npm test"}'),
    toolResult("t2", "call2", "bash", long("test output", 1200)),
    user("u2", "and add tests"),
    toolCall("c3", "call3", "grep", '{"q":"parse"}'),
    toolResult("t3", "call3", "grep", "src/parser.ts:12:export function parse"),
  ];
  const state = createInitialState();
  state.messageRefs = assignRefs(messages, { existing: state.messageRefs, nextIndex: 1 }).map;
  state.blocks = [
    block({ blockId: "b1", effectiveMessageIds: ["u1"], summary: "first block summary", topic: "setup", compressedTokens: 800 }),
    block({
      blockId: "b2",
      tier: 2,
      effectiveMessageIds: ["a1", "r1"],
      directBlockIds: ["b1"],
      summary: "second block summary that is rather long indeed",
      compressedTokens: 2200,
      survivedCount: 4,
      createdAt: 10,
    }),
    block({ blockId: "b3", active: false, summary: "inactive block summary", compressedTokens: 400 }),
    block({ blockId: "b4", retired: true, effectiveMessageIds: ["t3"], summary: "retired summary", passed: true }),
    block({ blockId: "b5", summary: "next block", topic: "api", compressedTokens: 1200, createdAt: 20 }),
  ];
  return { messages, state };
}

const { messages, state } = makeSession();
const noBlocksState = createInitialState();
noBlocksState.messageRefs = assignRefs(messages, { existing: noBlocksState.messageRefs, nextIndex: 1 }).map;

const statusCases: any[] = [];
function addStatus(
  name: string,
  overrides: Record<string, unknown> = {},
  fixture: { messages?: any[]; state?: any } = {},
) {
  const useMessages = fixture.messages ?? messages;
  const useState = fixture.state ?? state;
  const options = { ...overrides };
  const withConfig = options.withConfig === true;
  if (withConfig) delete options.withConfig;
  const config = withConfig
    ? defaultConfig(100000, {
        compress: { minCompressRange: 0, maxSummaryLength: 20000, minSummaryLength: 0 },
      })
    : undefined;
  const callOptions = {
    ...options,
    ...(withConfig ? { config, originalMessages: useMessages } : {}),
  };
  statusCases.push({
    name,
    state: clone(useState),
    messages: clone(useMessages),
    options,
    withConfig,
    config: config ? clone(config) : null,
    originalMessages: withConfig ? clone(useMessages) : null,
    expected: buildStatusReport(clone(useState), clone(useMessages), defaultCountTokens, callOptions),
  });
}

addStatus("overview default");
addStatus("overview with meta surface", {
  meta: { pack: "lean", packVersion: "1.0.0", host: "test-host" },
});
addStatus("overview with meta pack only", { meta: { pack: "team" } });
addStatus("overview with meta host only", { meta: { host: "pi" } });
addStatus("overview empty session", {}, { messages: [], state: createInitialState() });
addStatus("overview no blocks", {}, { state: noBlocksState });
addStatus("overview limit truncates blocks", { limit: 1 });
addStatus("overview limit zero", { limit: 0 });
addStatus("overview negative limit", { limit: -2 });
addStatus("overview meta with empty strings", {
  meta: { pack: "", packVersion: "", host: "" },
});

const retiredHeavyState = createInitialState();
retiredHeavyState.messageRefs = assignRefs(messages, { existing: retiredHeavyState.messageRefs, nextIndex: 1 }).map;
retiredHeavyState.blocks = [
  block({ blockId: "b1", effectiveMessageIds: ["u1"], summary: "retired one", retired: true, topic: "one" }),
  block({ blockId: "b2", effectiveMessageIds: ["a1"], summary: "retired two", retired: true }),
  block({ blockId: "b3", effectiveMessageIds: ["r1"], summary: "retired three", retired: true }),
  block({ blockId: "b4", effectiveMessageIds: ["c1"], summary: "resident four", compressedTokens: 900 }),
];
addStatus("overview many retired blocks limit", { limit: 1 }, { state: retiredHeavyState });

const tierThreeState = createInitialState();
tierThreeState.messageRefs = assignRefs(messages, { existing: tierThreeState.messageRefs, nextIndex: 1 }).map;
tierThreeState.blocks = [
  block({ blockId: "b1", tier: 1, summary: "tier one block", compressedTokens: 1500 }),
  block({ blockId: "b2", tier: 2, summary: "tier two block", compressedTokens: 1200, createdAt: 1 }),
  block({ blockId: "b3", tier: 3, summary: "tier three block", compressedTokens: 1000, createdAt: 2 }),
];
addStatus("overview tier three breakdown", {}, { state: tierThreeState });
addStatus("compressed drilldown tier three", { scope: "compressed" }, { state: tierThreeState });

addStatus("compressed drilldown default", { scope: "compressed" });
addStatus("compressed drilldown by time", { scope: "compressed", sort: "time" });
addStatus("compressed drilldown by age", { scope: "compressed", sort: "age" });
addStatus("compressed drilldown with meta", {
  scope: "compressed",
  meta: { pack: "lean", packVersion: "0.9", host: "h" },
});
addStatus("compressed drilldown limit", { scope: "compressed", limit: 1 });
addStatus("compressed drilldown negative limit", { scope: "compressed", limit: -1 });
addStatus("compressed drilldown no blocks", { scope: "compressed" }, { state: noBlocksState });

addStatus("uncompressed ranges default", { scope: "uncompressed" });
addStatus("uncompressed ranges by time", { scope: "uncompressed", sort: "time" });
addStatus("uncompressed ranges limit", { scope: "uncompressed", limit: 2 });
addStatus("uncompressed ranges no blocks empty", { scope: "uncompressed" }, { messages: [], state: createInitialState() });
addStatus("uncompressed ranges with projection flags", { scope: "uncompressed", withConfig: true });
addStatus("uncompressed ranges with projection and time", { scope: "uncompressed", sort: "time", withConfig: true });

addStatus("uncompressed messages default", { scope: "uncompressed", view: "messages" });
addStatus("uncompressed messages by time", { scope: "uncompressed", view: "messages", sort: "time" });
addStatus("uncompressed messages by tool", { scope: "uncompressed", view: "messages", sort: "tool" });
addStatus("uncompressed messages tool filter", { scope: "uncompressed", view: "messages", tool: "bash" });
addStatus("uncompressed messages tool filter no match", { scope: "uncompressed", view: "messages", tool: "nothing" });
addStatus("uncompressed messages limit", { scope: "uncompressed", view: "messages", limit: 2 });
addStatus("uncompressed messages negative limit", { scope: "uncompressed", view: "messages", limit: -2 });
addStatus("uncompressed messages empty", { scope: "uncompressed", view: "messages" }, { messages: [], state: createInitialState() });

const recapCases: any[] = [];
function addRecap(name: string, blockId: string | undefined, fixture: { state?: any } = {}) {
  const useState = fixture.state ?? state;
  recapCases.push({
    name,
    state: clone(useState),
    blockId: blockId ?? null,
    expected: buildRecap(clone(useState), blockId),
  });
}

addRecap("recap list", undefined);
addRecap("recap no active blocks", undefined, { state: noBlocksState });
addRecap("recap specific block", "b1");
addRecap("recap tier2 block", "b2");
addRecap("recap retired active block", "b4");
addRecap("recap inactive block", "b3");
addRecap("recap unknown block", "b99");
addRecap("recap empty block id", "");

const longSummaryState = createInitialState();
longSummaryState.blocks = [
  block({ blockId: "b1", summary: "s".repeat(250), effectiveMessageIds: ["x1", "x2"] }),
  block({ blockId: "b2", summary: "short summary", topic: "topic", effectiveMessageIds: [] }),
];
recapCases.push({
  name: "recap long summary truncation",
  state: clone(longSummaryState),
  blockId: null,
  expected: buildRecap(clone(longSummaryState), undefined),
});

const unicodeState = createInitialState();
unicodeState.blocks = [
  block({ blockId: "b1", summary: "改写后的摘要内容" + "尾".repeat(205), effectiveMessageIds: ["x1"] }),
];
recapCases.push({
  name: "recap unicode summary length counts UTF-16",
  state: clone(unicodeState),
  blockId: null,
  expected: buildRecap(clone(unicodeState), undefined),
});

process.stdout.write(
  JSON.stringify(
    {
      countTokens: "defaultCountTokens",
      status: statusCases,
      recap: recapCases,
    },
    null,
    2,
  ) + "\n",
);

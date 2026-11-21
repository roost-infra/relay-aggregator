// Golden-fixture generator for the Go port of kernel/src/rebuild.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/rebuild.mts \
//     > <relay-aggregator>/internal/acp/testdata/rebuild.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { rebuildCompressionState } = (await import(
  pathToFileURL(join(root, "rebuild.ts")).href
)) as any;
const { defaultConfig } = (await import(pathToFileURL(join(root, "config.ts")).href)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;
const { assignRefs } = (await import(pathToFileURL(join(root, "refs.ts")).href)) as any;

const NOW = 1700000000000;
const realNow = Date.now;
Date.now = () => NOW;

const countTokens = (text: string) => Math.ceil(text.length / 4);

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function user(id: string, text: string) {
  return { id, role: "user", contentType: "text", text };
}
function assistant(id: string, text: string) {
  return { id, role: "assistant", contentType: "text", text };
}
function compressCall(id: string, callId: string, text: string) {
  return { id, role: "assistant", contentType: "tool-call", toolName: "compress", toolCallId: callId, text };
}
function toolResult(id: string, callId: string, name: string, text: string) {
  return { id, role: "tool", contentType: "tool-result", toolName: name, toolCallId: callId, text };
}

const long = (label: string, n: number) => `${label} ` + "lorem ipsum dolor sit amet ".repeat(Math.ceil(n / 27)).slice(0, n);

function baseConfig(overrides: Record<string, unknown> = {}) {
  return defaultConfig(200000, {
    compress: { minCompressRange: 0, maxSummaryLength: 20000, minSummaryLength: 0 },
    preserveRecentMessages: 0,
    preserveRecentTokens: 0,
    ...overrides,
  });
}

const cases: any[] = [];

function addCase(
  name: string,
  messages: any[],
  options: { state?: any; config?: any; existingRefs?: boolean } = {},
) {
  let state = options.state ? clone(options.state) : createInitialState();
  if (options.existingRefs) {
    state.messageRefs = assignRefs(messages, {
      existing: state.messageRefs,
      nextIndex: 1,
    }).map;
  }
  const before = clone(state);
  const result = rebuildCompressionState(state, messages, options.config ?? baseConfig(), { countTokens });
  cases.push({
    name,
    messages: clone(messages),
    state: before,
    config: clone(options.config ?? baseConfig()),
    expected: clone({ state: result.state, blocksRebuilt: result.blocksRebuilt }),
  });
}

{
  const messages = [
    user("u1", long("question one", 400)),
    assistant("a1", long("answer one", 700)),
    user("u2", long("question two", 400)),
    assistant("a2", long("answer two", 700)),
    compressCall("cc1", "call-c1", JSON.stringify({ content: [{ startRef: "m00001", endRef: "m00002", summary: "first fold summary with exact paths and decisions" }] })),
    toolResult("tr1", "call-c1", "compress", "compressed m00001–m00002"),
    user("u3", "next request"),
    assistant("a3", long("answer three", 700)),
    compressCall("cc2", "call-c2", JSON.stringify({ content: [{ startRef: "m00005", endRef: "m00006", summary: "second fold summary with exact paths and decisions" }] })),
    toolResult("tr2", "call-c2", "compress", "compressed m00005–m00006"),
  ];
  addCase("replays two compress calls", messages);
  addCase("state with existing refs", messages, { existingRefs: true });
  addCase("stringified compress args", [
    ...messages,
    compressCall(
      "cc3",
      "call-c3",
      JSON.stringify([{ startRef: "m00003", endRef: "m00004", summary: "stringified fold summary for the range" }]),
    ),
  ]);
  addCase("invalid args are skipped", [
    ...messages,
    compressCall("cc4", "call-c4", '{"content": [{"startRef": "m00003", "endRef": "m00004", "summary": "truncated'),
    compressCall("cc5", "call-c5", "garbage arguments"),
  ]);
  addCase("non-compress tool calls are ignored", [
    ...messages,
    { id: "tc1", role: "assistant", contentType: "tool-call", toolName: "read", toolCallId: "call-x", text: JSON.stringify({ content: [{ startRef: "m00001", endRef: "m00002", summary: "not a compress call" }] }) },
    toolResult("tr3", "call-x", "read", "x"),
  ]);
  addCase("retrieved messages are skipped by refs", [
    { id: "acp_retrieved_m00001", role: "assistant", contentType: "text", text: long("retrieved", 300) },
    ...messages,
  ]);
  addCase("no compress calls", [user("u1", "hi"), assistant("a1", "hello")]);
  addCase("empty messages", []);
}
{
  // Existing blocks/refs carried in state: refs continue after the highest.
  const messages = [
    user("u1", long("q", 300)),
    assistant("a1", long("a", 400)),
    compressCall("cc1", "call-c1", JSON.stringify({ content: [{ startRef: "m00002", endRef: "m00003", summary: "summary for the second range with details" }] })),
  ];
  const state = createInitialState();
  state.messageRefs = assignRefs(messages, { existing: state.messageRefs, nextIndex: 1 }).map;
  addCase("state already has refs", messages, { state });
}

Date.now = realNow;

process.stdout.write(
  JSON.stringify(
    {
      nowMillis: NOW,
      countTokens: "ceil(length/4)",
      cases,
    },
    null,
    2,
  ) + "\n",
);

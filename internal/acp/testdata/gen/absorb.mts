// Golden-fixture generator for the host lane of kernel/src/absorb.ts
// (applyAbsorb / parseAbsorbInput).
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/absorb.mts \
//     > <relay-aggregator>/internal/acp/testdata/absorb.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { applyAbsorb, parseAbsorbInput } = (await import(
  pathToFileURL(join(root, "absorb.ts")).href
)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;
const { assignRefs, refForRaw } = (await import(pathToFileURL(join(root, "refs.ts")).href)) as any;
const { defaultConfig } = (await import(pathToFileURL(join(root, "config.ts")).href)) as any;

const NOW = 1700000000000;
const realNow = Date.now;
Date.now = () => NOW;

const countTokens = (text: string) => Math.ceil(text.length / 4);

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function toolCall(id: string, callId: string, toolName = "read", text = `args-${callId}`) {
  return { id, role: "assistant", contentType: "tool-call", toolName, toolCallId: callId, text };
}
function bigResult(id: string, callId: string, toolName = "read") {
  return { id, role: "tool", contentType: "tool-result", toolName, toolCallId: callId, text: "x".repeat(4800) };
}
function smallResult(id: string, callId: string, toolName = "read") {
  return { id, role: "tool", contentType: "tool-result", toolName, toolCallId: callId, text: "ok" };
}
function mediaResult(id: string, callId: string, toolName = "screenshot") {
  return Object.assign(smallResult(id, callId, toolName), {
    imageBase64: "iVBORw0KGgoAAAANSUhEUg==",
  });
}

function stateWithRefs(messages: any[]): any {
  const state = createInitialState();
  state.messageRefs = assignRefs(messages, { existing: state.messageRefs, nextIndex: 1 }).map;
  return state;
}

function absorbConfig(overrides: Record<string, unknown> = {}) {
  return {
    enabled: true,
    toolName: "absorb",
    minToolTokens: 1000,
    excludeTools: [],
    ...overrides,
  };
}

function session(): any[] {
  return [
    { id: "u1", role: "user", contentType: "text", text: "run the build" },
    toolCall("c1", "call1"),
    bigResult("r1", "call1"),
    toolCall("c2", "call2", "bash"),
    smallResult("r2", "call2", "bash"),
  ];
}

const applyCases: any[] = [];

function addApply(name: string, messages: any[], config: any, input: Record<string, unknown>) {
  const before = clone(stateWithRefs(messages));
  const state = stateWithRefs(messages);
  const outcome = applyAbsorb({
    messages,
    state,
    config,
    countTokens,
    ...input,
  });
  applyCases.push({
    name,
    messages: clone(messages),
    state: before,
    config: clone(config),
    input: { ...input, nowMillis: NOW },
    expected: clone({ state: outcome.state, ok: outcome.ok, resultText: outcome.resultText }),
  });
}

{
  const messages = session();
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig() });
  addApply("happy path records the pair", messages, config, {
    ref: refForRaw(state.messageRefs, "r1"),
    summary: "build ok, 45 tests",
    absorbCallId: "abs-call-1",
  });
}
{
  const messages = session();
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig() });
  addApply("empty summary rejected", messages, config, {
    ref: refForRaw(state.messageRefs, "r1"),
    summary: "   ",
  });
  addApply("unknown ref rejected", messages, config, { ref: "m99999", summary: "s" });
  addApply("non-tool-result rejected", messages, config, {
    ref: refForRaw(state.messageRefs, "u1"),
    summary: "s",
  });
  addApply("no tool-call id rejected", messages, config, {
    ref: refForRaw(state.messageRefs, "u1"),
    summary: "s",
  });
}
{
  const messages: any[] = [
    { id: "u1", role: "user", contentType: "text", text: "hi" },
    toolCall("c1", "call1", "read"),
    bigResult("r1", "call1", "read"),
    toolCall("c2", "call2", "search_context"),
    bigResult("r2", "call2", "search_context"),
    toolCall("c3", "call3", "todo"),
    bigResult("r3", "call3", "todo"),
  ];
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig(), protectedTools: ["todo"] });
  addApply("ACP tool rejected", messages, config, {
    ref: refForRaw(state.messageRefs, "r2"),
    summary: "s",
  });
  addApply("protected tool rejected", messages, config, {
    ref: refForRaw(state.messageRefs, "r3"),
    summary: "s",
  });
}
{
  // Idempotency: the state is the result of a prior absorb.
  const messages = session();
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig() });
  const ref = refForRaw(state.messageRefs, "r1");
  const first = applyAbsorb({ ref, summary: "s1", messages, state, config, countTokens });
  const before = clone(first.state);
  const second = applyAbsorb({
    ref,
    summary: "s2",
    messages,
    state: first.state,
    config,
    countTokens,
  });
  applyCases.push({
    name: "second absorb is idempotent",
    messages: clone(messages),
    state: before,
    config: clone(config),
    input: { ref, summary: "s2", nowMillis: NOW },
    expected: clone({ state: second.state, ok: second.ok, resultText: second.resultText }),
  });
}
{
  const messages = session();
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig() });
  addApply("bloat warning when summary is not smaller", messages, config, {
    ref: refForRaw(state.messageRefs, "r1"),
    summary: "y".repeat(messages[2].text.length),
  });
  addApply("summary is trimmed", messages, config, {
    ref: refForRaw(state.messageRefs, "r1"),
    summary: "  padded summary  ",
  });
  addApply("ref is trimmed", messages, config, {
    ref: "  " + refForRaw(state.messageRefs, "r1") + "  ",
    summary: "s",
  });
  addApply("empty absorbCallId is omitted", messages, config, {
    ref: refForRaw(state.messageRefs, "r1"),
    summary: "s",
    absorbCallId: "",
  });
}
{
  // Tool result visible with no matching call message.
  const messages: any[] = [bigResult("r9", "call9", "read")];
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig() });
  addApply("missing call message records empty callMessageId", messages, config, {
    ref: refForRaw(state.messageRefs, "r9"),
    summary: "s",
  });
}
{
  const messages: any[] = [
    toolCall("c1", "call1", "read"),
    bigResult("r1", "call1", "read"),
    toolCall("c2", "call2", "screenshot"),
    mediaResult("r2", "call2", "screenshot"),
  ];
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig({ mediaOnly: true }) });
  addApply("mediaOnly rejects a text target", messages, config, {
    ref: refForRaw(state.messageRefs, "r1"),
    summary: "s",
  });
  addApply("mediaOnly accepts a media target", messages, config, {
    ref: refForRaw(state.messageRefs, "r2"),
    summary: "s",
  });
}
{
  // An absorb tool result is an ACP-managed tool.
  const messages: any[] = [toolCall("c1", "call1", "absorb"), smallResult("r1", "call1", "absorb")];
  const state = stateWithRefs(messages);
  const config = defaultConfig(200000, { absorb: absorbConfig() });
  addApply("absorb tool result rejected", messages, config, {
    ref: refForRaw(state.messageRefs, "r1"),
    summary: "s",
  });
}

// --- parseAbsorbInput -----------------------------------------------------
const parseCases: any[] = [];
function addParse(name: string, input: unknown, callId?: string) {
  const warns: string[] = [];
  const parsed = parseAbsorbInput(input, callId, (w: string) => warns.push(w));
  parseCases.push({
    name,
    inputType: typeof input,
    inputJson: JSON.stringify(input) ?? null,
    callId: callId ?? null,
    expected: parsed === null ? null : clone(parsed),
    warns,
  });
}

addParse("plain object", { ref: "m00003", summary: "s" }, "call9");
addParse("aliases", { of: "m00004", content: "s2" });
addParse("messageId alias", { messageId: "m00005", summary: "s3" });
addParse("JSON string payload", '{"messageId":"m00005","summary":"s3"}');
addParse("JSON string array is rejected", "[1,2]");
addParse("non-JSON string", "not json");
addParse("non-string ref is rejected", { ref: 1, summary: "s" });
addParse("non-string summary is rejected", { ref: "m1", summary: 2 });
addParse("missing keys are rejected", { other: true });
addParse("ref is trimmed", { ref: "  m00007  ", summary: "keep  spacing " });
addParse("empty callId is omitted", { ref: "m1", summary: "s" }, "");
addParse("array input is rejected", [1, 2]);
addParse("number input is rejected", 42);
addParse("null input is rejected", null);

Date.now = realNow;

process.stdout.write(
  JSON.stringify(
    {
      nowMillis: NOW,
      countTokens: "ceil(length/4)",
      apply: applyCases,
      parse: parseCases,
    },
    null,
    2,
  ) + "\n",
);

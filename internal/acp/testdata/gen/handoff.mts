// Golden-fixture generator for the Go port of kernel/src/handoff.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/handoff.mts \
//     > <relay-aggregator>/internal/acp/testdata/handoff.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { renderMessage, renderHandoff, matchSession } = (await import(
  pathToFileURL(join(root, "handoff.ts")).href
)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;
const { assignRefs } = (await import(pathToFileURL(join(root, "refs.ts")).href)) as any;

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function user(id: string, text: string) {
  return { id, role: "user", contentType: "text", text };
}
function assistant(id: string, text: string) {
  return { id, role: "assistant", contentType: "text", text };
}
function toolCall(id: string, callId: string, name: string, text: string) {
  return { id, role: "assistant", contentType: "tool-call", toolName: name, toolCallId: callId, text };
}
function toolResult(id: string, callId: string, name: string, text: string) {
  return { id, role: "tool", contentType: "tool-result", toolName: name, toolCallId: callId, text };
}
function reasoning(id: string, text: string) {
  return { id, role: "assistant", contentType: "reasoning", text };
}

function block(overrides: Record<string, unknown>) {
  return {
    blockId: "b1",
    runId: "r1",
    tier: 1,
    summary: "block summary",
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

function stateWith(messages: any[], blocks: any[]) {
  const state = createInitialState();
  state.messageRefs = assignRefs(messages, { existing: state.messageRefs, nextIndex: 1 }).map;
  state.blocks = blocks;
  return state;
}

const messages = [
  user("u1", "please refactor the parser"),
  assistant("a1", "on it"),
  reasoning("r1", "need to inspect parser.ts first"),
  toolCall("c1", "call1", "read", '{"path":"src/parser.ts"}'),
  toolResult("t1", "call1", "read", "export function parse() {}"),
  user("u2", "also add tests"),
];

const baseState = stateWith(messages, [
  block({ blockId: "b1", effectiveMessageIds: ["u1", "a1"], summary: "folded intro summary", topic: "intro" }),
  block({ blockId: "b2", active: false, summary: "inactive summary" }),
  block({ blockId: "b3", summary: "another summary", directBlockIds: ["b1"], tier: 2, survivedCount: 3 }),
]);

const renderMessageCases = [
  { name: "text", message: user("m1", "hello") },
  { name: "empty text", message: user("m1", "") },
  { name: "whitespace text", message: user("m1", "   ") },
  { name: "tool call", message: toolCall("m1", "call1", "read", '{"path":"a.ts"}') },
  { name: "tool call without identity", message: { id: "m1", role: "assistant", contentType: "tool-call", text: "args" } },
  { name: "tool result", message: toolResult("m1", "call1", "read", "ok") },
  { name: "reasoning", message: reasoning("m1", "thinking about it") },
  { name: "multiline text is trimmed", message: user("m1", "\n  line one\nline two  \n") },
  { name: "unknown content type renders empty", message: { id: "m1", role: "user", contentType: "image", text: "ignored" } },
];

const handoffInputs: any[] = [];
function addHandoff(name: string, overrides: Record<string, unknown>) {
  const input = {
    coreMessages: messages,
    state: baseState,
    full: false,
    meta: { sessionId: "session-1" },
    ...overrides,
  };
  handoffInputs.push({ name, input, expected: renderHandoff(input) });
}

addHandoff("default folded view", {});
addHandoff("title, label, bullets and context tokens", {
  meta: {
    title: "Parser refactor",
    label: "refactor/parser",
    sessionId: "session-42",
    contextTokens: 12345,
    extraBullets: ["- branch: main", "- tags: refactor, parser"],
  },
});
addHandoff("zero context tokens is omitted", {
  meta: { title: "T", sessionId: "s", contextTokens: 0 },
});
addHandoff("empty title and label strings", {
  meta: { title: "", label: "", sessionId: "s" },
});
addHandoff("full conversation", { full: true });
addHandoff("folded persisted snapshot", { full: true, folded: true });
addHandoff("folded snapshot without full", { folded: true });
addHandoff("folded full with blocksFull", {
  full: true,
  folded: true,
  blocksFull: [
    { blockId: "b1", topic: "intro", count: 2, fullText: "  original message one\noriginal message two  \n" },
    { blockId: "b2", count: 1, fullText: "single\n" },
  ],
});
addHandoff("blocksFull ignored when not folded", {
  full: true,
  blocksFull: [{ blockId: "b1", count: 1, fullText: "ignored" }],
});
addHandoff("empty conversation", { coreMessages: [] });
addHandoff("empty conversation full", { coreMessages: [], full: true });
addHandoff("no blocks", { state: stateWith([], []) });

const matchCases = [
  {
    name: "exact id wins",
    sessions: [
      { id: "abc", label: "alpha" },
      { id: "abcd", label: "abc" },
    ],
    selector: "abc",
  },
  {
    name: "label exact",
    sessions: [
      { id: "s1", label: "feature/login" },
      { id: "s2", label: "feature/logo" },
    ],
    selector: "feature/login",
  },
  {
    name: "id prefix",
    sessions: [
      { id: "session-123", label: "x" },
      { id: "session-456", label: "y" },
    ],
    selector: "session-1",
  },
  {
    name: "label prefix",
    sessions: [
      { id: "s1", label: "feature/login" },
      { id: "s2", label: "feature/logo" },
    ],
    selector: "feature/",
  },
  {
    name: "no match",
    sessions: [{ id: "a", label: "alpha" }],
    selector: "zzz",
  },
  {
    name: "missing labels are skipped",
    sessions: [{ id: "a" }, { id: "b" }],
    selector: "b",
  },
  {
    name: "empty selector matches prefixes of everything",
    sessions: [{ id: "a", label: "x" }],
    selector: "",
  },
];

const matchFixture = matchCases.map((testCase) => {
  const labelOf = (session: any) => (session as any).label;
  return {
    name: testCase.name,
    sessions: clone(testCase.sessions),
    selector: testCase.selector,
    expectedIds: matchSession(clone(testCase.sessions), testCase.selector, labelOf).map((s: any) => s.id),
  };
});

process.stdout.write(
  JSON.stringify(
    {
      renderMessage: renderMessageCases.map((testCase) => ({
        name: testCase.name,
        message: clone(testCase.message),
        expected: renderMessage(clone(testCase.message)),
      })),
      renderHandoff: handoffInputs.map((entry) => ({
        name: entry.name,
        input: clone(entry.input),
        expected: entry.expected,
      })),
      matchSession: matchFixture,
    },
    null,
    2,
  ) + "\n",
);

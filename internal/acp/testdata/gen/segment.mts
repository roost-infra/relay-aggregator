// Golden-fixture generator for the Go port of kernel/src/segment.ts and
// kernel/src/message-kind.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/segment.mts \
//     > <relay-aggregator>/internal/acp/testdata/segment.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { segmentGroups } = (await import(pathToFileURL(join(root, "segment.ts")).href)) as any;
const { isToolMessage } = (await import(pathToFileURL(join(root, "message-kind.ts")).href)) as any;

function item(ref: string, isUser = false, gapBefore = false): any {
  return { ref, isUser, gapBefore };
}

const caseInputs: Array<{ name: string; items: any[] }> = [
  { name: "empty input yields no groups", items: [] },
  { name: "single item yields one group", items: [item("m00001")] },
  {
    name: "contiguous non-user items stay in one group",
    items: [item("m00001"), item("m00002"), item("m00003"), item("m00004")],
  },
  {
    name: "user message splits once the group holds three items",
    items: [item("m00001"), item("m00002"), item("m00003"), item("m00004", true)],
  },
  {
    name: "user message does not split a group of fewer than three",
    items: [item("m00001"), item("m00002"), item("m00003", true), item("m00004")],
  },
  {
    name: "gapBefore always starts a new group",
    items: [item("m00001"), item("m00005", false, true)],
  },
  {
    name: "consecutive gaps keep splitting",
    items: [item("m00001"), item("m00005", false, true), item("m00009", false, true)],
  },
  {
    name: "leading gapBefore has no predecessor group to split from",
    items: [item("m00001", false, true), item("m00002")],
  },
];
const cases = caseInputs.map((entry) => ({ ...entry, expected: segmentGroups(entry.items) }));

const extraItems = [
  { ref: "m00001", isUser: false, gapBefore: false, tokens: 7 },
  { ref: "m00002", isUser: false, gapBefore: false, tokens: 9 },
  { ref: "m00003", isUser: true, gapBefore: false, tokens: 11 },
  { ref: "m00004", isUser: false, gapBefore: true, tokens: 13 },
];
const extraCases = [{ name: "extra fields pass through untouched", items: extraItems, expected: segmentGroups(extraItems) }];

const messageKindCases = [
  { name: "text message is not a tool message", message: { id: "m1", role: "user", contentType: "text", text: "hi" }, expected: false },
  { name: "tool call is a tool message", message: { id: "m2", role: "assistant", contentType: "tool-call", toolName: "bash", text: "{}" }, expected: true },
  { name: "tool result is a tool message", message: { id: "m3", role: "tool", contentType: "tool-result", toolCallId: "c1", text: "ok" }, expected: true },
  { name: "reasoning is not a tool message", message: { id: "m4", role: "assistant", contentType: "reasoning", text: "hmm" }, expected: false },
  {
    name: "toolName presence alone never classifies (issue #390)",
    message: { id: "m5", role: "tool", contentType: "text", toolName: "bash", text: "output" },
    expected: false,
  },
];
for (const entry of messageKindCases) {
  entry.expected = isToolMessage(entry.message);
}

process.stdout.write(JSON.stringify({ cases, extraCases, messageKindCases }, null, 2) + "\n");

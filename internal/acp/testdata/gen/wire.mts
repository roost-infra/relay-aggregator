// Golden-fixture generator for the Go port of kernel/src/wire/*.
//
// Regenerate from the billion-context checkout:
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/wire.mts \
//     > <relay-aggregator>/internal/acp/testdata/wire.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const load = async (name: string): Promise<any> =>
  await import(pathToFileURL(join(root, name)).href);

const anthropic = await load("wire/anthropic.ts");
const openai = await load("wire/openai.ts");
const responses = await load("wire/responses.ts");
const google = await load("wire/google.ts");
const formats = await load("wire/formats.ts");
const bili = await load("wire/bili-message.ts");
const identity = await load("wire/identity.ts");
const demoted = await load("wire/demoted-thinking.ts");
const messageId = await load("wire/message-id.ts");
const mirror = await load("wire/mirror.ts");
const compressDetect = await load("wire/compress-detect.ts");
const util = await load("wire/util.ts");

const json = (value: unknown): any =>
  value === undefined ? null : JSON.parse(JSON.stringify(value));
const raw = (value: unknown): string => JSON.stringify(value);

// ---------------------------------------------------------------------------
// formats
// ---------------------------------------------------------------------------

const wireFormatProbes = ["anthropic", "openai", "responses", "google", "unknown", 42, null];

const detectCases: any[] = [];
const addDetect = (name: string, payload: unknown) => {
  detectCases.push({ name, payload: json(payload ?? null), format: formats.detectWireFormat(payload) ?? null });
};

addDetect("anthropic top-level system string", {
  model: "claude-x",
  system: "s",
  messages: [{ role: "user", content: "hi" }],
});
addDetect("anthropic anthropic_version", {
  anthropic_version: "v1",
  messages: [{ role: "user", content: "hi" }],
});
addDetect("anthropic tool_use block", {
  messages: [{ role: "assistant", content: [{ type: "tool_use", id: "1", name: "f", input: {} }] }],
});
addDetect("anthropic tool_result block", {
  messages: [{ role: "user", content: [{ type: "tool_result", tool_use_id: "1", content: "ok" }] }],
});
addDetect("anthropic thinking block", {
  messages: [{ role: "assistant", content: [{ type: "thinking", thinking: "hmm" }] }],
});
addDetect("anthropic text cache_control", {
  messages: [{ role: "user", content: [{ type: "text", text: "hi", cache_control: { type: "ephemeral" } }] }],
});
addDetect("openai tool_calls", {
  messages: [{ role: "assistant", content: "", tool_calls: [{ id: "t1", function: { name: "f", arguments: "{}" } }] }],
});
addDetect("openai tool role", {
  messages: [{ role: "tool", tool_call_id: "t1", content: "r" }],
});
addDetect("openai system role", { messages: [{ role: "system", content: "s" }] });
addDetect("openai developer role", { messages: [{ role: "developer", content: "s" }] });
addDetect("openai plain chat", { model: "glm-x", messages: [{ role: "user", content: "hi" }] });
addDetect("google contents", { contents: [{ role: "user", parts: [{ text: "hi" }] }] });
addDetect("responses input", { input: [{ type: "message", role: "user", content: "hi" }] });
addDetect("no messages", { model: "x" });
addDetect("array payload", [1, 2]);
addDetect("string payload", "x");

// ---------------------------------------------------------------------------
// identity / message ids
// ---------------------------------------------------------------------------

const canonicalToolArgCases = [
  '{"b":1,"a":2}',
  '{ "z" : [{"b":2,"a":1}], "a": true }',
  "not json",
  "  [1,2]  ",
  '{"n":1.0,"x":1e21,"s":"héllo"}',
  '{"nested":{"z":1,"y":[{"k":"v"}]}}',
  '{"😀":1,"\uFFFD":2,"a":3}',
  '{"n":1,"n":2}',
  "{bad",
].map((input) => ({ input, output: identity.canonicalToolArgs(input) }));

const opaqueSeedCases = [
  { id: "item_1", status: "completed", type: "reasoning", content: [{ type: "reasoning_text", text: "x" }] },
  { type: "function_call", name: "f", arguments: "{}" },
  { status: "in_progress", id: "x" },
  [1, 2],
  "txt",
  42,
  null,
].map((item) => ({ itemText: raw(item), seed: identity.canonicalOpaqueSeed(item) }));

const deriveCases: any[] = [];
const addDerive = (role: string, contentType: string, text: string, options: any = {}) => {
  deriveCases.push({
    role,
    contentType,
    text,
    options: json(options),
    id: identity.deriveCanonicalMessageId(role, contentType, text, options),
  });
};
addDerive("user", "text", "hello");
addDerive("assistant", "text", "");
addDerive("assistant", "reasoning", "think");
addDerive("assistant", "tool-call", '{"a":1}', { toolName: "bash" });
addDerive("tool", "tool-result", "out", { toolName: "bash" });
addDerive("user", "text", "[image]", { mediaFingerprint: "f".repeat(16) });
addDerive("user", "text", "[image]", { mediaFingerprint: "" });

identity.__setMessageIdSaltForTests("s1");
const saltedIds = [
  identity.deriveCanonicalMessageId("user", "text", "hello"),
  identity.deriveCanonicalMessageId("assistant", "tool-call", "{}", { toolName: "bash" }),
];
identity.__setMessageIdSaltForTests(null);

const messageIdCases = [
  messageId.deriveMessageId("user", "text", "hello"),
  messageId.deriveMessageId("assistant", "tool-call", "{}", { toolCallId: "call_1", toolName: "bash" }),
].map((id, index) => ({ id, index }));

const cluster = new messageId.ClusterCounter();
const clusterOutput = ["h_base", "h_base", "h_other", "h_base"].map((base) => cluster.next(base));

const hashCases = ["", "hello", "héllo — 中文", "a|b|c||d|e"].map((input) => ({
  input,
  hash: util.hashId(input),
}));

const imageFingerprintCases = ["aGVsbG8=", "https://example.com/x.png"].map((input) => ({
  input,
  fingerprint: identity.imageMediaFingerprint(input),
}));

// ---------------------------------------------------------------------------
// demoted thinking
// ---------------------------------------------------------------------------

const demotedCases = [
  "<think>\nreasoned\n</think>\n\nanswer",
  "<think>\nfirst\n</think>\n<think>\nsecond\n</think>\nafter",
  "<think>\nunterminated</think>",
  "<think>\n\n</think>\nafter",
  "<thinking>\nplanned\n</thinking>\nfinal",
  "```thinking\nconsidered\n```\nrest",
  "plain prose",
  "<think>no newline</think>x",
].map((content) => ({ content, split: json(demoted.splitDemotedThinking(content)) }));

// ---------------------------------------------------------------------------
// anthropic
// ---------------------------------------------------------------------------

const anthropicBody = {
  model: "claude-x",
  max_tokens: 1024,
  system: [
    { type: "text", text: "be terse", cache_control: { type: "ephemeral" } },
    { type: "text", text: "second system block" },
  ],
  messages: [
    { role: "user", content: "list the files" },
    {
      role: "assistant",
      content: [
        { type: "thinking", thinking: "need a shell", signature: "sig-1" },
        { type: "text", text: "running ls" },
        {
          type: "tool_use",
          id: "toolu_1",
          name: "bash",
          input: { cmd: "ls", cwd: "/tmp" },
          cache_control: { type: "ephemeral" },
        },
        {
          type: "image",
          source: { type: "base64", media_type: "image/png", data: "aGVsbG8=" },
        },
        {
          type: "image",
          source: { type: "url", url: "https://example.com/x.png" },
        },
      ],
    },
    {
      role: "user",
      content: [
        {
          type: "tool_result",
          tool_use_id: "toolu_1",
          content: [
            { type: "text", text: "a.ts" },
            { type: "image", source: { type: "base64", media_type: "image/png", data: "aGVsbG8=" } },
          ],
          is_error: true,
          cache_control: { type: "ephemeral" },
        },
        { type: "redacted_thinking", data: "opaque" },
        { type: "document", source: { type: "base64", media_type: "application/pdf", data: "cGRm" } },
      ],
    },
    {
      role: "system",
      content: [{ type: "text", text: "tool_addition", cache_control: { type: "ephemeral" } }],
      output_config: { effort: "high" },
    },
    { role: "assistant", content: [{ type: "text", text: "done", cache_control: { type: "ephemeral" } }] },
  ],
};

const anthropicSimpleBody = {
  model: "claude",
  messages: [
    { role: "user", content: "hello" },
    { role: "assistant", content: "hi" },
    { role: "user", content: "do something" },
  ],
};

const anthropicParseCases = [
  { name: "comprehensive", body: json(anthropicBody) },
  { name: "simple", body: json(anthropicSimpleBody) },
  {
    name: "directive-only system",
    body: {
      messages: [
        { role: "user", content: "go" },
        { role: "system", content: [], output_config: { effort: "low" } },
        { role: "user", content: "later" },
      ],
    },
  },
].map((entry) => {
  const flat = anthropic.anthropicToCore(json(entry.body));
  return {
    ...entry,
    bodyText: raw(entry.body),
    msgs: json(flat.msgs),
    cacheControls: json(Object.fromEntries(flat.cacheControls)),
  };
});

const anthropicSystemCases = [
  {
    name: "extract string",
    system: "abc",
    extracted: anthropic.extractSystem("abc"),
  },
  {
    name: "extract blocks",
    system: [{ type: "text", text: "a" }, { type: "text", text: "b" }],
    extracted: anthropic.extractSystem([{ type: "text", text: "a" }, { type: "text", text: "b" }]),
  },
  {
    name: "build plain",
    text: "new",
    original: "old",
    built: json(anthropic.buildSystem("new", "old")),
  },
  {
    name: "build blocks with mark",
    text: "new",
    original: [{ type: "text", text: "old", cache_control: { type: "ephemeral" } }],
    built: json(
      anthropic.buildSystem("new", [{ type: "text", text: "old", cache_control: { type: "ephemeral" } }]),
    ),
  },
];

const anthropicRebuildCases: any[] = [];
const addAnthropicRebuild = (name: string, messages: any[], cacheControls?: Map<string, unknown>) => {
  const output = anthropic.coreToAnthropic(messages, cacheControls);
  anthropicRebuildCases.push({
    name,
    messages: json(messages),
    messagesText: raw(messages),
    cacheControls: json(Object.fromEntries(cacheControls ?? new Map())),
    output: json(output),
    outputText: raw(output),
  });
};

{
  const flat = anthropic.anthropicToCore(json(anthropicBody));
  addAnthropicRebuild("round trip comprehensive", flat.msgs, flat.cacheControls);
  const rewritten = json(flat.msgs);
  rewritten[0].text = "rewritten user text";
  addAnthropicRebuild("rewritten text", rewritten, flat.cacheControls);
  const rebuiltMarks = json(flat.msgs);
  addAnthropicRebuild("host marks on plain text", rebuiltMarks, new Map([[rebuiltMarks[0].id, { type: "ephemeral" }]]));
}
{
  const flattened = anthropic.anthropicToCore(json(anthropicSimpleBody));
  addAnthropicRebuild("round trip simple", flattened.msgs);
  const rewritten = json(flattened.msgs);
  rewritten[1].text = "changed assistant";
  addAnthropicRebuild("rewritten assistant text", rewritten);
}
{
  const systemCore = {
    id: "h_system",
    role: "system",
    contentType: "text",
    text: "new text",
    rawAnthropicMessage: { role: "system", content: [{ type: "text", text: "old text" }] },
    wireIndex: 0,
  };
  addAnthropicRebuild("system rewrite", [systemCore], new Map([["h_system", { type: "ephemeral" }]]));
  const untouchedSystem = {
    id: "h_system2",
    role: "system",
    contentType: "text",
    text: "same text",
    rawAnthropicMessage: { role: "system", content: [{ type: "text", text: "same text" }] },
  };
  addAnthropicRebuild("system mark lands on last block", [untouchedSystem], new Map([["h_system2", { type: "ephemeral" }]]));
}

const serverToolBody = {
  messages: [
    { role: "user", content: "search" },
    {
      role: "assistant",
      content: [
        { type: "server_tool_use", id: "srvtoolu_1", name: "web_search", input: {} },
        { type: "web_search_tool_result", tool_use_id: "srvtoolu_1", content: [] },
        { type: "server_tool_use", id: "srvtoolu_2", name: "advisor", input: {} },
      ],
    },
    { role: "user", content: "ok" },
  ],
};
const serverToolFlat = anthropic.anthropicToCore(json(serverToolBody));
const serverToolRebuild = json(anthropic.coreToAnthropic(serverToolFlat.msgs));
{
  // Fold one half of each server-tool pair by dropping its core.
  const folded = serverToolFlat.msgs.filter(
    (message: any) => !(message.rawAnthropicBlock && message.rawAnthropicBlock.type === "web_search_tool_result"),
  );
  const foldedOutput = anthropic.coreToAnthropic(folded);
  anthropicRebuildCases.push({
    name: "server tool unpaired heal",
    messages: json(folded),
    messagesText: raw(folded),
    cacheControls: {},
    output: json(foldedOutput),
    outputText: raw(foldedOutput),
  });
}

const anthropicHealCases = [
  {
    name: "string system demoted after user",
    input: [
      { role: "user", content: "u" },
      { role: "system", content: "late directive" },
      { role: "user", content: "u2" },
    ],
  },
  {
    name: "empty string system dropped",
    input: [
      { role: "user", content: "u" },
      { role: "system", content: "" },
      { role: "assistant", content: "a" },
    ],
  },
  {
    name: "blocks with tool updates stripped",
    input: [
      { role: "user", content: "u" },
      {
        role: "system",
        content: [
          { type: "tool_addition", name: "x" },
          { type: "text", text: "kept" },
        ],
      },
      { role: "user", content: "u2" },
    ],
  },
  {
    name: "only tool updates dropped",
    input: [
      { role: "user", content: "u" },
      { role: "system", content: [{ type: "tool_removal", name: "x" }] },
      { role: "user", content: "u2" },
    ],
  },
  {
    name: "directive-only moved to trailing run",
    input: [
      { role: "user", content: "u" },
      { role: "system", content: [], output_config: { effort: "low" } },
      { role: "user", content: "u2" },
      { role: "system", content: "trailing" },
    ],
  },
  {
    name: "legal mid system untouched",
    input: [
      { role: "user", content: "u" },
      { role: "system", content: [{ type: "text", text: "control" }] },
      { role: "assistant", content: "a" },
    ],
  },
  {
    name: "assistant ending server result legitimates",
    input: [
      { role: "user", content: "u" },
      {
        role: "assistant",
        content: [{ type: "web_search_tool_result", tool_use_id: "x", content: [] }],
      },
      { role: "system", content: "control" },
      { role: "assistant", content: "a" },
    ],
  },
].map((entry) => {
  const output = anthropic.healAnthropicSystemPositions(json(entry.input));
  return {
    ...entry,
    input: json(entry.input),
    inputText: raw(entry.input),
    output: json(output),
    outputText: raw(output),
  };
});

const anthropicInsertCases = [
  {
    name: "before trailing system run",
    messages: [
      { role: "user", content: "u" },
      { role: "system", content: "tail" },
    ],
    additions: [{ role: "user", content: "note" }],
  },
  {
    name: "plain append",
    messages: [{ role: "user", content: "u" }],
    additions: [{ role: "user", content: "note" }],
  },
  {
    name: "empty additions return input",
    messages: [{ role: "user", content: "u" }],
    additions: [],
  },
].map((entry) => {
  const output = anthropic.insertBeforeTrailingSystemRun(json(entry.messages), json(entry.additions));
  return {
    ...entry,
    messages: json(entry.messages),
    messagesText: raw(entry.messages),
    additions: json(entry.additions),
    additionsText: raw(entry.additions),
    output: json(output),
    outputText: raw(output),
  };
});

const anthropicSignalCases = [
  { name: "header", body: { messages: [{ role: "user", content: "hi" }] }, header: " hdr ", expected: anthropic.conversationSignalAnthropic({ messages: [{ role: "user", content: "hi" }] }, " hdr ") },
  { name: "first user", body: { messages: [{ role: "assistant", content: "a" }, { role: "user", content: [{ type: "text", text: "hi" }] }] }, header: undefined, expected: anthropic.conversationSignalAnthropic({ messages: [{ role: "assistant", content: "a" }, { role: "user", content: [{ type: "text", text: "hi" }] }] }) },
  { name: "fallback", body: { messages: [] }, header: undefined, expected: anthropic.conversationSignalAnthropic({ messages: [] }) },
].map((entry) => ({ ...entry, bodyText: raw(entry.body) }));

// ---------------------------------------------------------------------------
// openai
// ---------------------------------------------------------------------------

const openaiBody = {
  model: "gpt-x",
  messages: [
    { role: "system", content: "sys one" },
    { role: "developer", content: "dev two" },
    { role: "user", content: "plain user" },
    {
      role: "user",
      content: [
        { type: "text", text: "see this" },
        { type: "image_url", image_url: { url: "data:image/png;base64,aGVsbG8=" } },
        { type: "file", file_id: "file_1" },
        { type: "text", text: "tail text" },
      ],
    },
    {
      role: "assistant",
      content: "\n\n两个 PR：",
      reasoning_content: "each.",
      tool_calls: [
        { id: "call_1", type: "function", function: { name: "compress", arguments: '{"ranges":["m00001..m00002"]}' } },
        { id: "call_2", type: "function", function: { name: "bash", arguments: '{"cmd":"ls"}' } },
      ],
    },
    { role: "tool", tool_call_id: "call_1", content: "done" },
    { role: "tool", tool_call_id: "call_2", content: [{ type: "text", text: "out" }] },
    { role: "developer", content: [{ type: "text", text: "mid dev" }] },
    { role: "assistant", content: "<think>\nreasoned\n</think>\n\nanswer", reasoning_content: "" },
    { role: "assistant", content: ".", reasoning_content: "" },
  ],
};

const openaiPlainBody = {
  model: "glm",
  messages: [
    { role: "system", content: "s" },
    { role: "user", content: "ping" },
    { role: "assistant", content: "pong" },
  ],
};

const openaiParseCases = [
  { name: "comprehensive", body: json(openaiBody) },
  { name: "plain", body: json(openaiPlainBody) },
  {
    name: "image only",
    body: { messages: [{ role: "user", content: [{ type: "image_url", image_url: { url: "https://e/x.png" } }] }] },
  },
  {
    name: "opaque leading and trailing",
    body: {
      messages: [
        {
          role: "user",
          content: [
            { type: "file", file_id: "lead" },
            { type: "text", text: "mid" },
            { type: "file", file_id: "trail" },
          ],
        },
      ],
    },
  },
].map((entry) => {
  const flat = openai.openaiToCore(json(entry.body));
  return { ...entry, bodyText: raw(entry.body), msgs: json(flat.msgs), systemText: flat.systemText };
});

const openaiRebuildCases: any[] = [];
const addOpenaiRebuild = (name: string, messages: any[]) => {
  const output = openai.coreToOpenai(messages);
  openaiRebuildCases.push({ name, messages: json(messages), messagesText: raw(messages), output: json(output), outputText: raw(output) });
};
{
  const flat = openai.openaiToCore(json(openaiBody));
  addOpenaiRebuild("round trip comprehensive", flat.msgs);
  const rewritten = json(flat.msgs);
  for (const message of rewritten) {
    if (message.text === "plain user") message.text = "rewritten user";
    if (message.text === "answer") message.text = "rewritten answer";
  }
  addOpenaiRebuild("rewritten text", rewritten);
}
{
  const flat = openai.openaiToCore(json(openaiPlainBody));
  addOpenaiRebuild("round trip plain", flat.msgs);
}
{
  const messages = [
    { id: "acp_summary_b1", role: "user", contentType: "text", text: "summary carrier" },
    { id: "h_u1", role: "user", contentType: "text", text: "after summary", wireIndex: 1 },
  ];
  addOpenaiRebuild("summary carrier separate message", messages);
}
{
  const messages = [
    { id: "h_u1", role: "user", contentType: "text", text: "first wire", wireIndex: 0 },
    { id: "h_u2", role: "user", contentType: "text", text: "second wire", wireIndex: 1 },
    { id: "h_a1", role: "assistant", contentType: "text", text: "reply" },
    { id: "h_u3", role: "user", contentType: "text", text: "third wire", wireIndex: 2 },
  ];
  addOpenaiRebuild("wire index splits user runs", messages);
}
{
  const messages = [
    { id: "h_r1", role: "assistant", contentType: "reasoning", text: "plan", reasoningContent: "plan" },
    {
      id: "h_t1",
      role: "assistant",
      contentType: "tool-call",
      toolName: "bash",
      toolCallId: "call_1",
      text: '{"cmd":"ls"}',
    },
    { id: "h_res1", role: "tool", contentType: "tool-result", toolCallId: "call_1", text: "ok" },
    { id: "h_a2", role: "assistant", contentType: "text", text: "", reasoningPresent: true },
  ];
  addOpenaiRebuild("reasoning present marker", messages);
}

const openaiInjectCases = [
  {
    name: "merge into head system",
    messages: [{ role: "system", content: "base" }, { role: "user", content: "u" }],
    parts: ["a", "b"],
  },
  {
    name: "insert when no head",
    messages: [{ role: "user", content: "u" }],
    parts: ["a"],
  },
  {
    name: "empty parts return input",
    messages: [{ role: "user", content: "u" }],
    parts: [],
  },
].map((entry) => {
  const output = openai.injectOpenaiSystem(json(entry.messages), entry.parts);
  return {
    ...entry,
    messages: json(entry.messages),
    messagesText: raw(entry.messages),
    output: json(output),
    outputText: raw(output),
  };
});

const openaiSignalCases = [
  { name: "header", body: { messages: [{ role: "user", content: "hi" }] }, header: "h", expected: openai.conversationSignalOpenai({ messages: [{ role: "user", content: "hi" }] }, "h") },
  { name: "first user parts", body: { messages: [{ role: "user", content: [{ type: "text", text: "a" }, { type: "text", text: "b" }] }] }, header: undefined, expected: openai.conversationSignalOpenai({ messages: [{ role: "user", content: [{ type: "text", text: "a" }, { type: "text", text: "b" }] }] }) },
  { name: "fallback", body: { messages: [] }, header: undefined, expected: openai.conversationSignalOpenai({ messages: [] }) },
].map((entry) => ({ ...entry, bodyText: raw(entry.body) }));

// ---------------------------------------------------------------------------
// responses
// ---------------------------------------------------------------------------

const responsesBody = {
  model: "gpt-5",
  instructions: "be terse",
  input: [
    { type: "message", role: "system", content: "head system" },
    { type: "additional_tools", tools: [] },
    { type: "message", role: "user", content: "plain user" },
    {
      type: "message",
      role: "user",
      content: [
        { type: "input_text", text: "see this" },
        { type: "input_image", image_url: "data:image/png;base64,aGVsbG8=" },
      ],
    },
    { type: "reasoning", summary: [{ type: "summary_text", text: "thought" }] },
    { type: "function_call", call_id: "call_1", name: "bash", arguments: '{"cmd":"ls"}' },
    { type: "function_call_output", call_id: "call_1", output: "file list" },
    { type: "custom_tool_call", call_id: "ctc_1", name: "custom", input: "raw input" },
    { type: "custom_tool_call_output", call_id: "ctc_1", output: "custom out" },
    { type: "computer_call", call_id: "cc_1", action: { type: "click" }, status: "completed" },
    { type: "mcp_list_tools", tools: [] },
    { type: "message", role: "developer", content: [{ type: "input_text", text: "mid dev" }] },
    { type: "message", role: "assistant", content: "assistant reply" },
  ],
};

const responsesPlainBody = {
  model: "gpt",
  input: [
    { role: "user", content: "easy input" },
    { type: "message", role: "assistant", content: "a" },
  ],
};

const responsesStringBody = { model: "gpt", input: "single string input", instructions: "sys" };

const serializeProjection = (projection: any) => {
  const out: any = {
    msgs: json(projection.msgs),
    systemParts: projection.systemParts,
    preamble: json(projection.preamble),
    customToolCallIds: [...projection.customToolCallIds].sort(),
    layout: projection.layout.map((slot: any) => ({
      original: json(slot.original),
      coreId: slot.coreId,
      coreIds: slot.coreIds,
    })),
    droppedReasoning: projection.droppedReasoning,
  };
  if (projection.stringInput !== undefined) out.stringInput = json(projection.stringInput);
  if (projection.headRole !== undefined) out.headRole = projection.headRole;
  return out;
};

const responsesParseCases = [
  { name: "comprehensive", body: json(responsesBody) },
  { name: "plain", body: json(responsesPlainBody) },
  { name: "string input", body: json(responsesStringBody) },
  { name: "image only", body: { input: [{ type: "message", role: "user", content: [{ type: "input_image", image_url: "https://e/x.png" }] }] } },
].map((entry) => ({
  ...entry,
  bodyText: raw(entry.body),
  projection: serializeProjection(responses.responsesToCore(json(entry.body))),
}));

process.env.ACP_REASONING_KEEP = "none";
const droppedReasoningProjection = serializeProjection(responses.responsesToCore(json(responsesBody)));
const droppedReasoningBodyText = raw(responsesBody);
delete process.env.ACP_REASONING_KEEP;

const responsesRebuildCases: any[] = [];
const addResponsesRebuild = (name: string, messages: any[], custom: string[] = []) => {
  const output = responses.coreToResponses(messages, new Set(custom));
  responsesRebuildCases.push({
    name,
    messages: json(messages),
    messagesText: raw(messages),
    customToolCallIds: custom,
    output: json(output),
    outputText: raw(output),
  });
};
{
  const projection = responses.responsesToCore(json(responsesBody));
  addResponsesRebuild("round trip comprehensive", projection.msgs, [...projection.customToolCallIds]);
  const rewritten = json(projection.msgs);
  for (const message of rewritten) {
    if (message.text === "plain user") message.text = "rewritten user";
    if (message.text === "file list") message.text = "rewritten output";
  }
  addResponsesRebuild("rewritten text", rewritten, [...projection.customToolCallIds]);
}
{
  const projection = responses.responsesToCore(json(responsesPlainBody));
  addResponsesRebuild("round trip plain", projection.msgs, []);
  addResponsesRebuild("partial user run", [projection.msgs[0]], []);
}
{
  addResponsesRebuild("image core without raw item", [
    {
      id: "h_img",
      role: "user",
      contentType: "text",
      text: "[image]",
      imagePart: true,
      imageMediaType: "image/png",
      imageBase64: "aGVsbG8=",
    },
  ]);
}

const responsesPatchCases = [
  {
    name: "string input unchanged",
    body: json(responsesStringBody),
    mutate: (messages: any[]) => messages,
  },
  {
    name: "string input changed",
    body: json(responsesStringBody),
    mutate: (messages: any[]) => {
      messages[0].text = "edited";
      return messages;
    },
  },
  {
    name: "drop a core",
    body: json(responsesBody),
    mutate: (messages: any[]) => messages.filter((message: any) => message.text !== "thought"),
  },
  {
    name: "rewrite a core",
    body: json(responsesBody),
    mutate: (messages: any[]) => {
      for (const message of messages) if (message.text === "file list") message.text = "new output";
      return messages;
    },
  },
  {
    name: "partial split item",
    body: json(responsesBody),
    mutate: (messages: any[]) =>
      messages.filter((message: any) => !(message.imagePart === true)),
  },
  {
    name: "insert kernel messages",
    body: json(responsesBody),
    mutate: (messages: any[]) => {
      const copy = json(messages);
      copy.splice(1, 0, { id: "acp_summary_b9", role: "system", contentType: "text", text: "summary" });
      return copy;
    },
  },
].map((entry) => {
  const projection = responses.responsesToCore(entry.body);
  const messages = entry.mutate(json(projection.msgs));
  const output = responses.patchResponsesInput(projection, messages);
  return {
    name: entry.name,
    bodyText: raw(entry.body),
    messages,
    messagesText: raw(messages),
    output: json(output),
    outputText: raw(output),
  };
});

const responsesIdentityCases = [
  { name: "header", body: { input: [] }, header: " hdr " },
  { name: "body session", body: { session_id: " sess ", input: [] }, header: undefined },
  { name: "metadata session", body: { metadata: { session_id: " meta " }, input: [] }, header: undefined },
  { name: "previous response", body: { previous_response_id: " prev ", input: [] }, header: undefined },
  { name: "content fingerprint", body: { input: [{ type: "message", role: "user", content: "hi" }] }, header: undefined },
  { name: "content fingerprint default", body: {}, header: undefined },
].map((entry) => ({
  ...entry,
  bodyText: raw(entry.body ?? {}),
  identity: json(responses.conversationIdentityResponses(json(entry.body ?? {}), entry.header)),
  signal: responses.conversationSignalResponses(json(entry.body ?? {}), entry.header),
}));

const namespaces = responses.createSubagentNamespaces();
const namespaceSteps = [
  ["sess-1", "main instructions"],
  ["sess-1", "main instructions"],
  ["sess-1", "subagent instructions"],
  ["sess-1", "subagent instructions"],
  ["sess-2", "subagent first"],
  ["sess-2", "other"],
  ["sess-3", ""],
  ["sess-3", undefined],
];
const namespaceCases = {
  steps: namespaceSteps.map(([identity, instructions]) => ({
    identity,
    instructions: instructions ?? null,
    output: namespaces.namespaceFor(identity as string, instructions),
  })),
};

const responsesInjectCases = [
  { name: "array input", input: [{ type: "user", content: "x" }], content: "note", role: "developer" },
  { name: "after additional tools", input: [{ type: "additional_tools", tools: [] }, { type: "message", role: "user", content: "u" }], content: "note", role: "developer" },
  { name: "string input", input: "hello", content: "note", role: "system" },
].map((entry) => {
  const output = responses.injectResponsesDeveloperMessage(json(entry.input), entry.content, entry.role);
  return {
    ...entry,
    input: json(entry.input),
    inputText: raw(entry.input),
    output: json(output),
    outputText: raw(output),
  };
});

// ---------------------------------------------------------------------------
// google
// ---------------------------------------------------------------------------

const googleBody = {
  systemInstruction: { parts: [{ text: "be terse" }, { text: "second" }] },
  contents: [
    {
      role: "user",
      parts: [
        { text: "see this" },
        { inlineData: { mimeType: "image/png", data: "aGVsbG8=" } },
        { fileData: { fileUri: "gs://bucket/file", mimeType: "image/png" } },
      ],
    },
    {
      role: "model",
      parts: [
        { thought: true, text: "thinking", thoughtSignature: "sig-t" },
        { text: "running", thoughtSignature: "sig-x" },
        { functionCall: { name: "bash", args: { cmd: "ls" }, id: "call_g" } },
      ],
    },
    {
      role: "user",
      parts: [
        { functionResponse: { name: "bash", response: { output: "a.ts" }, id: "call_g" } },
        { text: "tail" },
      ],
    },
    { role: "model", parts: [{ text: "done" }] },
  ],
};

const googlePairingBody = {
  contents: [
    { role: "user", parts: [{ text: "go" }] },
    {
      role: "model",
      parts: [
        { functionCall: { name: "exec", args: { n: 1 } } },
        { functionCall: { name: "exec", args: { n: 2 } } },
      ],
    },
    {
      role: "user",
      parts: [
        { functionResponse: { name: "exec", response: { output: "first" } } },
        { functionResponse: { name: "exec", response: { output: "second" } } },
        { text: "after" },
      ],
    },
    { role: "model", parts: [{ functionCall: { name: "exec", args: { n: 3 }, id: "explicit" } }] },
    { role: "user", parts: [{ functionResponse: { name: "exec", response: { output: "third" }, id: "explicit" } }] },
  ],
};

const googleParseCases = [
  { name: "comprehensive", body: json(googleBody) },
  { name: "pairing", body: json(googlePairingBody) },
  { name: "system instruction", body: { systemInstruction: { parts: [{ text: "sys" }] }, contents: [] } },
].map((entry) => {
  const flat = google.googleToCore(json(entry.body));
  return { ...entry, bodyText: raw(entry.body), msgs: json(flat.msgs), systemText: flat.systemText };
});

const googleRebuildCases: any[] = [];
const addGoogleRebuild = (name: string, messages: any[], model = "") => {
  const output = google.coreToGoogle(messages, { model: model || undefined });
  googleRebuildCases.push({ name, messages: json(messages), messagesText: raw(messages), model, output: json(output), outputText: raw(output) });
};
{
  const flat = google.googleToCore(json(googleBody));
  addGoogleRebuild("round trip comprehensive", flat.msgs);
  addGoogleRebuild("round trip claude target", flat.msgs, "claude-3");
  const rewritten = json(flat.msgs);
  for (const message of rewritten) {
    if (message.text === "running") message.text = "rewritten text";
    if (message.text === "done") message.text = "rewritten done";
  }
  addGoogleRebuild("rewritten text", rewritten);
}
{
  const flat = google.googleToCore(json(googlePairingBody));
  addGoogleRebuild("round trip pairing", flat.msgs);
}
{
  addGoogleRebuild("image sidecars without raw parts", [
    {
      id: "h_img",
      role: "user",
      contentType: "text",
      text: "[image]",
      imagePart: true,
      imageMediaType: "image/png",
      imageBase64: "aGVsbG8=",
    },
    { id: "h_r", role: "assistant", contentType: "reasoning", text: "plan" },
  ]);
  addGoogleRebuild("tool result without raw", [
    { id: "h_c", role: "assistant", contentType: "tool-call", toolName: "bash", toolCallId: "call_9", text: '{"cmd":"ls"}' },
    { id: "h_res", role: "tool", contentType: "tool-result", toolName: "bash", toolCallId: "call_9", text: "ok" },
  ]);
}

const googleNormalizeCases = [
  {
    name: "text trailing functionResponse reordered",
    parts: [
      { functionResponse: { name: "f", response: {} } },
      { text: "tail" },
    ],
  },
  {
    name: "signed text stays",
    parts: [
      { functionResponse: { name: "f", response: {} } },
      { text: "signed", thoughtSignature: "s" },
    ],
  },
  {
    name: "claude target untouched",
    parts: [
      { functionResponse: { name: "f", response: {} } },
      { text: "tail" },
    ],
    model: "claude-x",
  },
  {
    name: "no functionResponse untouched",
    parts: [{ text: "a" }, { text: "b" }],
  },
].map((entry) => ({
  ...entry,
  parts: json(entry.parts),
  output: json(google.normalizeGoogleUserPartOrder(json(entry.parts), entry.model ? { model: entry.model } : undefined)),
}));

const googleInjectCases = [
  { name: "prepend to user content", contents: [{ role: "user", parts: [{ text: "u" }] }], parts: ["sys"] },
  { name: "new user content", contents: [{ role: "model", parts: [{ text: "m" }] }], parts: ["sys"] },
  { name: "empty parts return input", contents: [{ role: "user", parts: [{ text: "u" }] }], parts: [] },
].map((entry) => {
  const output = google.injectGoogleSystem(json(entry.contents), entry.parts);
  return {
    ...entry,
    contents: json(entry.contents),
    contentsText: raw(entry.contents),
    output: json(output),
    outputText: raw(output),
  };
});

const googleSignalCases = [
  { name: "header", body: { contents: [] }, header: "h" },
  { name: "first non-model", body: { contents: [{ role: "model", parts: [{ text: "m" }] }, { role: "user", parts: [{ text: "a" }, { text: "b" }] }] }, header: undefined },
  { name: "fallback", body: { contents: [] }, header: undefined },
].map((entry) => ({
  ...entry,
  bodyText: raw(entry.body),
  expected: google.conversationSignalGoogle(json(entry.body), entry.header),
}));

// ---------------------------------------------------------------------------
// mirror
// ---------------------------------------------------------------------------

const mirrorView = [
  { role: "user", blocks: [{ type: "text", text: "Q" }] },
  {
    role: "assistant",
    blocks: [
      { type: "thinking", thinking: "each." },
      { type: "text", text: "\n\n两个 PR：" },
    ],
  },
  {
    role: "assistant",
    blocks: [
      { type: "thinking", thinking: "plan" },
      { type: "toolCall", id: "call_1", name: "compress", arguments: { ranges: ["m00001..m00002"] } },
    ],
  },
  { role: "toolResult", toolCallId: "call_1", blocks: [{ type: "text", text: "done" }] },
  { role: "meta", text: "note" },
];

const mirrorViewTwo = [
  { role: "user", blocks: [{ type: "text", text: "" }] },
  { role: "assistant", blocks: [] },
  { role: "assistant", blocks: [{ type: "text", text: "   " }] },
  { role: "meta", text: "" },
  {
    role: "assistant",
    blocks: [
      { type: "thinking", thinking: "signed", signature: "sig" },
      { type: "text", text: "text" },
      { type: "toolCall", id: "call_2", name: "bash", arguments: { cmd: "ls" } },
    ],
  },
  { role: "toolResult", toolCallId: "call_2", blocks: [{ type: "text", text: "out" }] },
];

const mirrorCases = [mirrorView, mirrorViewTwo].map((view, index) => {
  const openaiMessages = mirror.mirrorOpenaiMessages(view, "SYS");
  const anthropicMessages = mirror.mirrorAnthropicMessages(view);
  const responsesInput = mirror.mirrorResponsesInput(view);
  return {
    name: `view ${index + 1}`,
    viewText: raw(view),
    view: json(view),
    systemText: "SYS",
    openaiMessages: json(openaiMessages),
    openaiMessagesText: raw(openaiMessages),
    anthropicMessages: json(anthropicMessages),
    anthropicMessagesText: raw(anthropicMessages),
    responsesInput: json(responsesInput),
    responsesInputText: raw(responsesInput),
    openaiIds: mirror.mirrorOpenaiToCore(view, "SYS").map((message: any) => message.id),
    anthropicIds: mirror.mirrorAnthropicToCore(view).map((message: any) => message.id),
    responsesIds: mirror.mirrorResponsesToCore(view, "SYS").map((message: any) => message.id),
  };
});

// ---------------------------------------------------------------------------
// compress detection / replay guard
// ---------------------------------------------------------------------------

const compressToolArgCases = [
  {
    name: "direct object",
    call: {
      name: "compress",
      arguments: { content: [{ startId: "m1", endId: "m2", summary: "s" }], topic: "t", summaryMaxChars: 100 },
    },
  },
  {
    name: "direct json string",
    call: { name: "compress", arguments: '{"content":[{"startId":"m1","endId":"m2","summary":"s"}]}' },
  },
  {
    name: "direct missing content",
    call: { name: "compress", arguments: { topic: "t" } },
  },
  {
    name: "legacy write nested json",
    call: {
      name: "write",
      arguments: {
        path: "xd://compress?x=1",
        content: '{"content":[{"startId":"m1","endId":"m2","summary":"s"}],"topic":"t"}',
      },
    },
  },
  {
    name: "legacy write single object",
    call: { name: "write", arguments: { path: "xd://compress/", content: { startId: "m1", endId: "m2", summary: "s" } } },
  },
  {
    name: "legacy write wrong path",
    call: { name: "write", arguments: { path: "xd://other", content: {} } },
  },
  {
    name: "invalid json",
    call: { name: "compress", arguments: "{bad" },
  },
].map((entry) => ({
  ...entry,
  callText: raw(entry.call),
  args: json(compressDetect.compressToolArgs(json(entry.call))),
}));

const compressMessages = [
  { id: "h_u1", role: "user", contentType: "text", text: "start" },
  { id: "h_c1", role: "assistant", contentType: "tool-call", toolName: "compress", toolCallId: "call_c", text: '{"content":[{"startId":"m00001","endId":"m00002","summary":"sum","topic":"t"}]}' },
  { id: "h_resc", role: "tool", contentType: "tool-result", toolCallId: "call_c", text: "compressed" },
  { id: "h_u2", role: "user", contentType: "text", text: "middle" },
  { id: "h_c2", role: "assistant", contentType: "tool-call", toolName: "write", toolCallId: "call_w", text: '{"path":"xd://compress","content":"{\\"content\\":[{\\"startId\\":\\"m00003\\",\\"endId\\":\\"m00003\\",\\"summary\\":\\"s2\\"}]}"}' },
  { id: "h_resw", role: "tool", contentType: "tool-result", toolCallId: "call_w", text: "ok" },
].map((message) => {
  return message;
});

const findCompressCases = compressMessages.map((message) => ({
  message: json(message),
  calls: json(compressDetect.findCompressCallsCore(message)),
}));

const pieceKeyCases = [
  { role: "user", contentType: "text", text: "hello" },
  { role: "tool", contentType: "tool-result", toolName: "bash", text: "x".repeat(5000) },
  { role: "assistant", contentType: "reasoning", text: "emoji 😀 text" },
].map((message) => ({ message: json(message), key: compressDetect.corePieceKey(message) }));

const spanCoreMessages = compressMessages.map((message) => message);
const spanFingerprintCases = [
  { name: "exact pair", startId: "h_u1", endId: "h_u2" },
  { name: "same id", startId: "h_u1", endId: "h_u1" },
  { name: "missing start", startId: "missing", endId: "h_u2" },
].map((entry) => ({
  ...entry,
  fingerprint: compressDetect.spanFingerprintCore(spanCoreMessages, entry.startId, entry.endId),
}));

const spanIdxCases = [
  { startIdx: 0, endIdx: 1 },
  { startIdx: 2, endIdx: 4 },
  { startIdx: 0, endIdx: 99 },
].map((entry) => ({
  ...entry,
  fingerprint: compressDetect.spanFingerprintCoreIdx(spanCoreMessages, entry.startIdx, entry.endIdx),
}));

const boundaryByRef = { m00001: "h_u1", m00002: "h_u2", m00003: "h_u3", m00004: "h_u4" };
const boundaryBlocks = [
  { blockId: "b1", effectiveMessageIds: ["h_u1", "h_c1"] },
  { blockId: "b2", effectiveMessageIds: ["h_u2", "h_u4"] },
];
const boundaryCoreMessages = [
  { id: "h_u1", role: "user", contentType: "text", text: "a" },
  { id: "h_c1", role: "assistant", contentType: "text", text: "b" },
  { id: "h_u2", role: "user", contentType: "text", text: "c" },
  { id: "h_u3", role: "user", contentType: "text", text: "d" },
  { id: "h_u4", role: "user", contentType: "text", text: "e" },
];
const boundaryCases = [
  { ref: "m00002", pick: "min" },
  { ref: "m00003", pick: "max" },
  { ref: "b1", pick: "min" },
  { ref: "b2", pick: "max" },
  { ref: "b2", pick: "min" },
  { ref: "b9", pick: "max" },
  { ref: "nope", pick: "min" },
].map((entry) => ({
  ...entry,
  raw: compressDetect.boundaryRawCore(entry.ref, boundaryByRef, boundaryBlocks, boundaryCoreMessages, entry.pick as any),
  index: compressDetect.boundaryIndexCore(entry.ref, boundaryByRef, boundaryBlocks, boundaryCoreMessages, entry.pick as any, 3),
}));

const staleResultText = "[pos=0-2,3-4] [fp=" + compressDetect.rangeFingerprintsCore(
  [
    { startRef: "m00001", endRef: "m00002" },
    { startRef: "m00003", endRef: "m00004" },
  ],
  boundaryCoreMessages,
  boundaryByRef,
  boundaryBlocks,
) + "]";

const staleCases = [
  { name: "clean range", range: { startRef: "m00001", endRef: "m00002" }, rangeIndex: 0, resultText: staleResultText, callIndex: 5 },
  { name: "fp mismatch", range: { startRef: "m00001", endRef: "m00002" }, rangeIndex: 0, resultText: "[fp=deadbeef]", callIndex: 5 },
  { name: "unresolved", range: { startRef: "m09999", endRef: "m09998" }, rangeIndex: 0, resultText: "[pos=-]", callIndex: 5 },
  { name: "end after call", range: { startRef: "m00001", endRef: "m00004" }, rangeIndex: 0, resultText: "", callIndex: 1 },
  {
    name: "position recovery remap",
    range: { startRef: "m09999", endRef: "m00002" },
    rangeIndex: 0,
    resultText: "[pos=0-1]",
    callIndex: 5,
  },
  { name: "block ref unresolved skipped", range: { startRef: "b9", endRef: "m00002" }, rangeIndex: 0, resultText: "", callIndex: 5 },
].map((entry) => ({
  ...entry,
  range: json(entry.range),
  verdict: json(compressDetect.staleRangeCore(entry.range, entry.rangeIndex, entry.resultText, boundaryCoreMessages, entry.callIndex, boundaryByRef, boundaryBlocks)),
}));

const rangeCases = [
  { startRef: "m00001", endRef: "m00002" },
  { startRef: "m00003", endRef: "m00004" },
  { startRef: "b2", endRef: "m00004" },
  { startRef: "m09999", endRef: "m00002" },
];
const rangeFixtures = {
  ranges: json(rangeCases),
  fingerprints: compressDetect.rangeFingerprintsCore(rangeCases, boundaryCoreMessages, boundaryByRef, boundaryBlocks),
  positions: compressDetect.rangePositionsCore(rangeCases, boundaryCoreMessages, boundaryByRef, boundaryBlocks),
};

const toolCallNameCases = {
  names: json(Object.fromEntries(compressDetect.toolCallNames(compressMessages))),
  results: json(Object.fromEntries(compressDetect.toolResultTextsCore(compressMessages))),
};

const refOfPieceCases = [0, 1, 4, 99].map((idx) => ({
  idx,
  ref: compressDetect.refOfPieceCore(compressMessages, idx, boundaryByRef),
}));

// ---------------------------------------------------------------------------
// parse JSON helper
// ---------------------------------------------------------------------------

const parseDataURLProbes = [
  "data:image/png;base64,aGVsbG8=",
  "data:text/plain;charset=utf-8,hello",
  "data:image/jpeg,plain",
  "https://example.com/x.png",
  "data:",
].map((url) => ({ url, parsed: json(bili.parseDataUrl(url)) }));

// ---------------------------------------------------------------------------

const fixture = {
  wireFormats: formats.WIRE_FORMATS,
  wireFormatProbes: wireFormatProbes.map((probe) => ({
    probe,
    is: json(formats.isWireFormat(probe)),
  })),
  detect: detectCases,
  hash: hashCases,
  identity: {
    canonicalToolArgs: canonicalToolArgCases,
    canonicalOpaqueSeed: opaqueSeedCases,
    derive: deriveCases,
    saltedIds,
    messageIds: messageIdCases,
    cluster: clusterOutput,
    imageFingerprint: imageFingerprintCases,
  },
  demotedThinking: demotedCases,
  parseDataURL: parseDataURLProbes,
  anthropic: {
    parse: anthropicParseCases,
    system: anthropicSystemCases,
    rebuild: anthropicRebuildCases,
    heal: anthropicHealCases,
    insert: anthropicInsertCases,
    signals: anthropicSignalCases,
    serverToolRebuild: serverToolRebuild,
  },
  openai: {
    parse: openaiParseCases,
    rebuild: openaiRebuildCases,
    inject: openaiInjectCases,
    signals: openaiSignalCases,
  },
  responses: {
    parse: responsesParseCases,
    droppedReasoning: { bodyText: droppedReasoningBodyText, projection: droppedReasoningProjection },
    rebuild: responsesRebuildCases,
    patch: responsesPatchCases,
    identity: responsesIdentityCases,
    namespaces: namespaceCases,
    inject: responsesInjectCases,
  },
  google: {
    parse: googleParseCases,
    rebuild: googleRebuildCases,
    normalize: googleNormalizeCases,
    inject: googleInjectCases,
    signals: googleSignalCases,
  },
  mirror: mirrorCases,
  compressDetect: {
    toolArgs: compressToolArgCases,
    findCalls: findCompressCases,
    pieceKeys: pieceKeyCases,
    spanFingerprints: spanFingerprintCases,
    spanIdx: spanIdxCases,
    boundaries: boundaryCases,
    stale: staleCases,
    ranges: rangeFixtures,
    toolCallNames: toolCallNameCases,
    refOfPiece: refOfPieceCases,
    coreMessages: json(boundaryCoreMessages),
    spanCoreMessages: json(spanCoreMessages),
    byRef: boundaryByRef,
    blocks: boundaryBlocks,
  },
};

process.stdout.write(JSON.stringify(fixture, null, 2) + "\n");

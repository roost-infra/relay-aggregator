// Golden-fixture generator for the Go port of kernel/src/crush.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/crush.mts \
//     > <relay-aggregator>/internal/acp/testdata/crush.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const crush = (await import(pathToFileURL(join(root, "crush.ts")).href)) as any;
const { defaultConfig } = (await import(pathToFileURL(join(root, "config.ts")).href)) as any;
const { defaultCountTokens } = (await import(pathToFileURL(join(root, "tokenize.ts")).href)) as any;

const {
  classifyCrushText,
  crushJson,
  crushCode,
  crushLog,
  crushText,
  evaluateToolResult,
  applyCrushToMessages,
  resolveCrushConfig,
  jsonFoldPlugin,
  codeTrimPlugin,
  logSelectPlugin,
  registerCrushPlugin,
  unregisterCrushPlugin,
  listCrushPlugins,
  resetCrushPlugins,
} = crush;

const tok = (text: string): number => Math.ceil(text.length / 4);

const classify: any[] = [];
const crushJsonCases: any[] = [];
const crushCodeCases: any[] = [];
const crushLogCases: any[] = [];
const crushTextCases: any[] = [];
const evaluateCases: any[] = [];
const applyCases: any[] = [];

function addClassify(name: string, input: string): void {
  classify.push({ name, input, expected: classifyCrushText(input) });
}

// --- classify -------------------------------------------------------------
addClassify("json object", '{"a":1}');
addClassify("json array", "[1,2,3]");
addClassify("json with surrounding whitespace", '  \n {"a":1} \t ');
addClassify("python code", ["#!/usr/bin/env python3", "def f(x):", "    return x", "", "import os"].join("\n"));
addClassify("js code", ["function f(x) {", "  const y = x + 1;", "  return y;", "}"].join("\n"));
addClassify("prose is log bucket", "This is a plain English paragraph. ".repeat(10));
addClassify("blank input is log bucket", "");

// --- json-fold ------------------------------------------------------------
function addJson(name: string, input: string): void {
  crushJsonCases.push({ name, input, expected: crushJson(input) });
}

const rows = Array.from({ length: 8 }, (_, i) => ({
  id: i * 7,
  ts: "2026-09-21T12:00:00Z",
  level: i % 3 === 0 ? "INFO" : "WARN",
  name: `worker-${i}`,
}));
addJson("const-field hoist", JSON.stringify(rows));
addJson("const-field hoist with pretty input", JSON.stringify(rows, null, 2));
addJson("identical-run fold", JSON.stringify(Array(6).fill("same value")));
addJson(
  "fully identical object array collapses",
  JSON.stringify(Array(5).fill({ a: 1, b: "x" })),
);
addJson("no redundancy", JSON.stringify({ a: 1, b: { c: [1, 2, 3] } }));
addJson("small array of distinct objects", JSON.stringify([{ a: 1 }, { a: 2 }, { b: 3 }]));
addJson(
  "nested envelopes recurse",
  JSON.stringify({
    outer: Array.from({ length: 6 }, (_, i) => ({ tag: "x", i })),
    inner: Array.from({ length: 5 }, () => ({ k: "v" })),
  }),
);
addJson(
  "mixed run and objects",
  JSON.stringify([
    ...Array.from({ length: 4 }, () => ({ same: true, n: 1 })),
    { other: 2 },
    { other: 3 },
  ]),
);
addJson(
  "sparse null key absent in row 0",
  JSON.stringify([
    { id: 1, note: "a" },
    { id: 2, note: null },
    { id: 3, note: null },
    { id: 4, note: null },
    { id: 5, note: null },
  ]),
);
addJson(
  "numeric values and floats",
  JSON.stringify(Array.from({ length: 5 }, (_, i) => ({ v: i + 0.5, e: i * 1e21 }))),
);
addJson(
  "unicode strings",
  JSON.stringify(Array.from({ length: 5 }, (_, i) => ({ label: "项目" + i, emoji: "🚀" }))),
);
addJson(
  "escaped characters",
  JSON.stringify(Array.from({ length: 5 }, () => ({ text: "line\nbreak\t\"quoted\"\\slash" }))),
);
addJson('duplicate keys keep first position last value', '{"a":1,"b":2,"a":3}');
addJson(
  "object with varying keys",
  JSON.stringify({ x: { a: 1, b: 2 }, y: { b: 2, c: 3 } }),
);
addJson(
  "rows envelope inside a nested array",
  JSON.stringify({ data: Array.from({ length: 4 }, (_, i) => ({ f: "const", i })) }),
);
addJson("empty array", "[]");
addJson("empty object", "{}");
addJson(
  "run of four identical then different",
  JSON.stringify(["a", "a", "a", "a", "b", "c"]),
);
addJson(
  "run shorter than RUN_MIN is not folded",
  JSON.stringify(["a", "a", "a", "b", "b", "b"]),
);
addJson("non-compacting payload", JSON.stringify({ a: [1], b: [2], c: [3] }));
addJson(
  "array-index keys enumerate first (identical run)",
  '[{"10":1,"2":2,"x":3},{"10":1,"2":2,"x":3},{"10":1,"2":2,"x":3},{"10":1,"2":2,"x":3}]',
);
addJson(
  "array-index keys enumerate first (row hoist)",
  '[{"10":0,"2":"v","x":"const"},{"10":1,"2":"v","x":"const"},{"10":2,"2":"v","x":"const"},{"10":3,"2":"v","x":"const"},{"10":4,"2":"v","x":"const"}]',
);
addJson(
  "array-index keys inside a normal object",
  '{"10":"a","2":"b","nested":{"10":1,"2":2,"keep":true}}',
);
addJson(
  "leading-zero keys are not array indices",
  '[{"01":1,"1":2,"x":3},{"01":1,"1":2,"x":3},{"01":1,"1":2,"x":3},{"01":1,"1":2,"x":3}]',
);

// --- code-trim ------------------------------------------------------------
function addCode(name: string, input: string): void {
  crushCodeCases.push({ name, input, expected: crushCode(input) });
}

const PY_DOCSTRING = [
  "#!/usr/bin/env python3",
  "# module-level comment one",
  "# module-level comment two",
  '"""Module docstring.',
  "",
  "Second paragraph of the module docstring.",
  '"""',
  "",
  "import os",
  "",
  "",
  "",
  "def fetch(url):",
  '    """Fetch the url.',
  "",
  "        Multi-line body.",
  '    """',
  "    # inline comment about the request",
  "    import urllib.request",
  "    return urllib.request.urlopen(url).read()",
  "",
  "",
  "class Client:",
  '    """Client docstring."""',
  "    def get(self, path):",
  "        return fetch(path)",
].join("\n");
addCode("python docstrings and comments", PY_DOCSTRING);
addCode(
  "assigned triple-quoted string is kept",
  [
    "import os",
    "# comment one",
    "# comment two",
    "# comment three",
    "# comment four",
    "# comment five",
    "",
    "def gen():",
    '    """Docstring body.',
    "        second line.",
    '    """',
    '    x = """kept string"""',
    "    return x",
  ].join("\n"),
);
addCode(
  "unterminated triple quote fails open",
  ["import os", "", "def f():", '    """unclosed docstring', "    return x"].join("\n"),
);
addCode(
  "python triple mid-line opens and closes",
  [
    "import sys",
    "def a():",
    "    x = sys.platform",
    '    y = """start',
    "    middle line",
    '    end"""',
    "    return x, y",
  ].join("\n"),
);
addCode(
  "python decorators and comments",
  [
    "import functools",
    "# comment a",
    "# comment b",
    "# comment c",
    "@functools.cache",
    "def slow(x):",
    "    return x * 2",
  ].join("\n"),
);
addCode(
  "python blank-line runs collapse",
  [
    "import os",
    "def a():",
    "    return 1",
    "",
    "",
    "",
    "",
    "",
    "def b():",
    "    return 2",
  ].join("\n"),
);
addCode(
  "python crlf input",
  PY_DOCSTRING.split("\n").join("\r\n") + "\r\n",
);
addCode(
  "python single line comment marker pluralization",
  ["import os", "def f():", "    # one comment", "    return 1"].join("\n"),
);

const JS_TPL = [
  "// top comment one",
  "// top comment two",
  "// top comment three",
  "// top comment four",
  "function greet(name) {",
  "  // build a safe url",
  '  const url = `https://x/${name.split("//")[0]}/y`;',
  "  /* block",
  "     comment line two",
  "     comment */",
  "  console.log(`hi ${url}`);",
  "  return url;",
  "}",
].join("\n");
addCode("js comments and template literals", JS_TPL);
addCode(
  "js regex literal containing comment open",
  [
    "function strip(text) {",
    "  // remove comments",
    "  return text.replace(/[/*]/g, '');",
    "}",
    "const RE = /a\\/b/g;",
    "export { strip, RE };",
  ].join("\n"),
);
addCode(
  "js division is not a regex",
  [
    "// header one",
    "// header two",
    "// header three",
    "const a = 10;",
    "const b = a / 2;",
    "const c = a / 5;",
    "export { a, b, c };",
  ].join("\n"),
);
addCode(
  "js multiline template spans lines",
  [
    "// comment one",
    "// comment two",
    "// comment three",
    "// comment four",
    "function f(name) {",
    "  return `hello",
    "  ${name}",
    "  and ${name.toUpperCase()}`;",
    "}",
  ].join("\n"),
);
addCode(
  "js block comment closed on same line",
  [
    "/* one */",
    "/* two */",
    "/* three */",
    "/* four */",
    "const x = 1;",
    "const y = 2;",
    "export { x, y };",
  ].join("\n"),
);
addCode("prose is not code", "This is a plain English paragraph. ".repeat(30));
addCode(
  "js template with escaped backtick",
  [
    "// a",
    "// b",
    "// c",
    "// d",
    "const greeting = `hi \\`friend\\``;",
    "console.log(greeting);",
  ].join("\n"),
);

// --- log-select -----------------------------------------------------------
function addLog(name: string, input: string): void {
  crushLogCases.push({ name, input, expected: crushLog(input) });
}

function pytestLog(): string {
  const lines: string[] = [];
  lines.push("=== test session starts ===");
  lines.push("platform linux -- Python 3.12.4, pytest-8.3.2");
  for (let i = 0; i < 40; i++) lines.push(`tests/test_api.py::test_case_${i} PASSED`);
  for (let i = 0; i < 12; i++) {
    lines.push(`___________ test_case_fail_${i} ___________`);
    lines.push(`E   AssertionError: expected status 200, got ${500 + i}`);
    lines.push(`ERROR tests/test_api.py::test_case_fail_${i}`);
    lines.push("");
  }
  for (let i = 0; i < 500; i++)
    lines.push(
      "WARNING  urllib3.connectionpool:connectionpool.py:869 - Connection pool is full, discarding connection",
    );
  for (let i = 0; i < 100; i++) lines.push(`INFO  app.api:api.py:${i} - request handled in ${i}ms`);
  lines.push("");
  lines.push("=== short test summary info ===");
  lines.push(
    "FAILED tests/test_api.py::test_case_fail_0 - AssertionError: expected status 200, got 500",
  );
  lines.push("======== 12 failed, 40 passed in 3.42s ========");
  return lines.join("\n");
}

function jsTraceLog(): string {
  const lines: string[] = ["ERROR unhandled exception in worker pool"];
  for (let i = 0; i < 25; i++)
    lines.push(`    at Worker.task (/app/node_modules/pkg/dist/worker.js:${10 + i}:${i})`);
  lines.push("    at process.processTicksAndRejections (node:internal/process/task_queues:95:5)");
  for (let i = 0; i < 40; i++) lines.push("info  heartbeat ok");
  return lines.join("\n");
}

function errorInvariantLog(): string {
  const lines: string[] = [];
  for (let i = 0; i < 25; i++) {
    lines.push(`ERROR db_${String.fromCharCode(97 + (i % 26))}: connection lost shard ${i}`);
    for (let j = 0; j < 8; j++) lines.push(`INFO heartbeat ok shard-${i} tick-${j}`);
  }
  return lines.join("\n");
}

addLog("pytest log", pytestLog());
addLog("js stack trace", jsTraceLog());
addLog("too many distinct errors", errorInvariantLog());
addLog(
  "short log passes through",
  ["INFO start", "ERROR boom", "ERROR bang", ...Array(30).fill("INFO tick")].join("\n"),
);
addLog(
  "prose passes through",
  Array.from({ length: 60 }, (_, i) => `Sentence number ${i} talks about ordinary topics without any structure.`).join("\n"),
);
addLog(
  "pytest-style summary only",
  [
    "collected 12 items",
    ...Array.from({ length: 80 }, (_, i) => `tests/test_x.py::test_${i} PASSED`),
    "=== 12 passed in 0.11s ===",
  ].join("\n"),
);
addLog(
  "npm log",
  [
    "npm info using npm@10.0.0",
    ...Array.from({ length: 60 }, (_, i) => `npm WARN deprecated package-${i}@1.0.0: use package-${i}@2.0.0`),
    "npm ERR! code ELIFECYCLE",
    "npm ERR! errno 1",
  ].join("\n"),
);
addLog(
  "java stack trace",
  [
    "ERROR com.example.App - failed to start",
    "java.lang.IllegalStateException: boom",
    "\tat com.example.App.start(App.java:42)",
    "\tat com.example.Main.main(Main.java:10)",
    ...Array.from({ length: 40 }, (_, i) => `INFO heartbeat ${i}`),
  ].join("\n"),
);
addLog(
  "go panic",
  [
    "panic: runtime error: index out of range [5] with length 3",
    "",
    "goroutine 1 [running]:",
    "main.main()",
    "\t/app/main.go:10 +0x1d",
    ...Array.from({ length: 40 }, (_, i) => `INFO tick ${i}`),
  ].join("\n"),
);
addLog("crlf log", pytestLog().split("\n").join("\r\n"));

// --- crushText ------------------------------------------------------------
function addCrushText(
  name: string,
  input: string,
  options: Record<string, unknown> = {},
): void {
  const expected = crushText(input, { countTokens: defaultCountTokens, ...options });
  const { plugins: _plugins, ...serializable } = options as any;
  const pluginMode = _plugins ? String(options.pluginMode ?? "custom") : "default";
  crushTextCases.push({ name, input, options: { ...serializable, pluginMode }, expected });
}

addCrushText("json dispatch", JSON.stringify(rows));
addCrushText("code dispatch", JS_TPL);
addCrushText("log dispatch", pytestLog());
addCrushText("prose pass-through", "This is a plain English paragraph. ".repeat(30));
addCrushText("malformed json falls through", '{"a": 1,');
addCrushText("minReduction rejects marginal savings", JSON.stringify(Array(40).fill("x")), {
  minReduction: 0.99,
});
addCrushText("empty input", "");
addCrushText("identity plugin output is a no-op", JSON.stringify(rows), {
  pluginMode: "identity",
  plugins: [{ id: "identity", kinds: ["json"], run: (t: string) => ({ text: t, lossy: false }) }],
});
addCrushText("throwing plugin fails open to next", JSON.stringify(rows), {
  pluginMode: "thrower+json",
  plugins: [
    {
      id: "thrower",
      kinds: ["json"],
      run: () => {
        throw new Error("boom");
      },
    },
    jsonFoldPlugin,
  ],
});
addCrushText("kind-mismatched plugin skipped", JSON.stringify(rows), {
  pluginMode: "code-only+json",
  plugins: [{ ...jsonFoldPlugin, id: "code-only", kinds: ["code"] }, jsonFoldPlugin],
});

// --- evaluateToolResult ---------------------------------------------------
function addEvaluate(name: string, input: Record<string, unknown>): void {
  evaluateCases.push({ name, input, expected: evaluateToolResult(input as any) });
}

const bigJSON = JSON.stringify(rows);
const absorbBase = {
  enabled: true,
  toolName: "absorb",
  minToolTokens: 100,
  contextThresholdPct: 0,
  excludeTools: [],
};
addEvaluate("skip under minToolTokens", {
  text: "small result",
  absorb: { ...absorbBase, minToolTokens: 1000 },
  crush: resolveCrushConfig(defaultConfig(100_000, { crush: { enabled: true } })),
  tokenCount: 5000,
  modelContextLimit: 100_000,
  countTokens: defaultCountTokens,
});
addEvaluate("skip under context pressure", {
  text: bigJSON,
  absorb: { ...absorbBase, contextThresholdPct: 0.8 },
  crush: resolveCrushConfig(defaultConfig(100_000, { crush: { enabled: true } })),
  tokenCount: 1000,
  modelContextLimit: 100_000,
  countTokens: defaultCountTokens,
});
addEvaluate("crushed below minToolTokens", {
  text: bigJSON,
  absorb: { ...absorbBase, minToolTokens: 100 },
  crush: resolveCrushConfig(defaultConfig(100_000, { crush: { enabled: true } })),
  tokenCount: 5000,
  modelContextLimit: 100_000,
  countTokens: defaultCountTokens,
});
addEvaluate("distill when still over threshold", {
  text: bigJSON,
  absorb: { ...absorbBase, minToolTokens: 1 },
  crush: resolveCrushConfig(defaultConfig(100_000, { crush: { enabled: true } })),
  tokenCount: 5000,
  modelContextLimit: 100_000,
  countTokens: defaultCountTokens,
});
addEvaluate("uncrushable payload distills with original text", {
  text: "plain prose result ".repeat(200),
  absorb: { ...absorbBase, minToolTokens: 100 },
  crush: resolveCrushConfig(defaultConfig(100_000, { crush: { enabled: true } })),
  tokenCount: 5000,
  modelContextLimit: 100_000,
  countTokens: defaultCountTokens,
});
addEvaluate("per-strategy disable", {
  text: bigJSON,
  absorb: { ...absorbBase, minToolTokens: 100 },
  crush: resolveCrushConfig(
    defaultConfig(100_000, { crush: { enabled: true, strategies: { "json-fold": { enabled: false } } } }),
  ),
  tokenCount: 5000,
  modelContextLimit: 100_000,
  countTokens: defaultCountTokens,
});
addEvaluate("excludeTools", {
  text: bigJSON,
  absorb: { ...absorbBase, minToolTokens: 100 },
  crush: resolveCrushConfig(
    defaultConfig(100_000, { crush: { enabled: true, strategies: { "json-fold": { excludeTools: ["fetch*"] } } } }),
  ),
  tokenCount: 5000,
  modelContextLimit: 100_000,
  meta: { toolName: "fetch_url" },
  countTokens: defaultCountTokens,
});

// --- applyCrushToMessages -------------------------------------------------
function msg(
  id: string,
  contentType: string,
  extra: Record<string, unknown>,
): Record<string, unknown> {
  return { id, role: extra.role ?? "tool", contentType, ...extra };
}

function addApply(
  name: string,
  messages: any[],
  config: any,
  tokenCount: number,
): void {
  const result = applyCrushToMessages(messages, config, tokenCount, defaultCountTokens);
  applyCases.push({
    name,
    messages,
    config,
    tokenCount,
    expected: {
      messages: result.messages,
      crushedCount: result.crushedCount,
      distilledCount: result.distilledCount,
    },
  });
}

const absorbConfig = (extra: Record<string, unknown> = {}) =>
  defaultConfig(100_000, {
    absorb: { enabled: true, minToolTokens: 100, excludeTools: [], ...extra },
    crush: { enabled: true },
  });

addApply(
  "crushed result replaced",
  [
    msg("m1", "tool-call", { role: "assistant", toolName: "dump", toolCallId: "c1", text: "{}" }),
    msg("m2", "tool-result", { toolName: "dump", toolCallId: "c1", text: bigJSON }),
  ],
  absorbConfig(),
  5000,
);
addApply(
  "distill keeps crushed payload",
  [
    msg("m1", "tool-call", { role: "assistant", toolName: "dump", toolCallId: "c1", text: "{}" }),
    msg("m2", "tool-result", { toolName: "dump", toolCallId: "c1", text: bigJSON }),
  ],
  absorbConfig({ minToolTokens: 1 }),
  5000,
);
addApply(
  "skip keeps messages identical",
  [
    msg("m1", "tool-call", { role: "assistant", toolName: "dump", toolCallId: "c1", text: "{}" }),
    msg("m2", "tool-result", { toolName: "dump", toolCallId: "c1", text: "small" }),
  ],
  absorbConfig(),
  5000,
);
addApply(
  "stale absorb marker stripped from payload",
  [
    msg("m1", "tool-call", { role: "assistant", toolName: "dump", toolCallId: "c1", text: "{}" }),
    msg("m2", "tool-result", {
      toolName: "dump",
      toolCallId: "c1",
      text: bigJSON + "\n\n[ACP absorb] This tool result (~10 tokens) will be REMOVED from context.",
    }),
  ],
  absorbConfig(),
  5000,
);
addApply(
  "absorb tool result is never touched",
  [
    msg("m1", "tool-call", { role: "assistant", toolName: "absorb", toolCallId: "c1", text: "{}" }),
    msg("m2", "tool-result", { toolName: "absorb", toolCallId: "c1", text: bigJSON }),
  ],
  absorbConfig(),
  5000,
);

// --- plugins (host-defined behavior) --------------------------------------
// These are exercised in Go with equivalent plugin definitions; the fixture
// pins the upstream sequence semantics (order, replacement, removal, reset).
resetCrushPlugins();
const builtinList = listCrushPlugins();
registerCrushPlugin({ id: "a-host", kinds: ["json"], run: () => null });
registerCrushPlugin({ id: "b-host", kinds: ["log"], run: () => null });
const afterRegister = listCrushPlugins();
registerCrushPlugin({ id: "json-fold", kinds: ["json"], run: () => null });
const afterReplace = listCrushPlugins();
unregisterCrushPlugin("a-host");
const afterUnregister = listCrushPlugins();
resetCrushPlugins();
const afterReset = listCrushPlugins();

process.stdout.write(
  JSON.stringify(
    {
      classify,
      crushJson: crushJsonCases,
      crushCode: crushCodeCases,
      crushLog: crushLogCases,
      crushText: crushTextCases,
      evaluate: evaluateCases,
      apply: applyCases,
      plugins: {
        builtin: builtinList,
        afterRegister,
        afterReplace,
        afterUnregister,
        afterReset,
      },
    },
    null,
    2,
  ) + "\n",
);

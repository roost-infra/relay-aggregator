// Golden-fixture generator for the Go port of kernel/src/search.ts and
// kernel/src/search/*.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/search.mts \
//     > <relay-aggregator>/internal/acp/testdata/search.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const searchIndex = (await import(pathToFileURL(join(root, "search/index.ts")).href)) as any;
const searchTypes = (await import(pathToFileURL(join(root, "search/types.ts")).href)) as any;
const searchRegistry = (await import(pathToFileURL(join(root, "search/registry.ts")).href)) as any;
const semantic = (await import(pathToFileURL(join(root, "search/algorithms/semantic.ts")).href)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function block(overrides: Record<string, unknown>): Record<string, unknown> {
  return {
    blockId: "b1",
    runId: "r1",
    tier: 1,
    summary: "",
    directMessageIds: [],
    effectiveMessageIds: [],
    directBlockIds: [],
    compressedTokens: 0,
    createdAt: 0,
    survivedCount: 0,
    generation: "young",
    active: true,
    ...overrides,
  };
}

function stateWithBlocks(...blocks: any[]): any {
  return { ...createInitialState(), blocks };
}

const blockDocCases = [
  {
    name: "active and inactive blocks are both searchable",
    state: stateWithBlocks(
      block({ blockId: "b1", active: true, topic: "active", summary: "live content" }),
      block({ blockId: "b2", active: false, topic: "archived", summary: "old content" }),
    ),
  },
  {
    name: "absent topic renders an empty title and a leading-space text",
    state: stateWithBlocks(block({ blockId: "b3", summary: "no topic here" })),
  },
  {
    name: "empty-string topic is preserved",
    state: stateWithBlocks(block({ blockId: "b4", topic: "", summary: "empty topic" })),
  },
  {
    name: "tier and compressedTokens ride along",
    state: stateWithBlocks(block({ blockId: "b5", tier: 2, summary: "tiered", compressedTokens: 321 })),
  },
];
for (const entry of blockDocCases) {
  entry.expected = searchIndex.blockDocs(entry.state);
}

const messageDocCases = [
  {
    name: "roles, block ids and tokens",
    messages: [
      { ref: "m00100", role: "user", text: "how does auth work", blockId: "b1" },
      { ref: "m00200", role: "tool", text: "auth.ts: 401 handler", blockId: "b1", tokens: 12, tier: 2 },
      { ref: "m00300", role: "assistant", text: "a".repeat(120) },
    ],
  },
];
for (const entry of messageDocCases) {
  entry.expected = searchIndex.messageDocs(entry.messages);
}

function buildDocs(): any[] {
  const blocks = stateWithBlocks(
    block({ blockId: "b1", topic: "Auth", summary: "Auth token refresh" }),
    block({ blockId: "b2", topic: "DB", summary: "database connection pool" }),
    block({ blockId: "b3", topic: "Deploy", summary: "deploy pipeline stages" }),
    block({ blockId: "b4", active: false, topic: "Archive", summary: "old auth token logic" }),
    block({ blockId: "b5", tier: 2, topic: "compress", summary: "the compress utility" }),
  );
  const messages = searchIndex.messageDocs([
    { ref: "m00100", role: "user", text: "implement jwt refresh endpoint for the auth service", blockId: "b1", tokens: 40 },
    { ref: "m00200", role: "tool", text: "postgres connection string pool config", blockId: "b2", tokens: 30 },
    { ref: "m00300", role: "assistant", text: "the compress utility folds spent turns", blockId: "b5", tokens: 25 },
  ]);
  return [...searchIndex.blockDocs(blocks), ...messages];
}

const docs = buildDocs();

// CJK documents are only used with the substring algorithm: BM25/fuzzy/hybrid
// tokenize CJK through Intl.Segmenter, which a pure-stdlib Go port cannot
// reproduce (see doc.go's parity gaps).
const cjkDocs = [
  ...searchIndex.blockDocs(
    stateWithBlocks(block({ blockId: "b7", topic: "用户认证", summary: "实现了用户登录认证流程" })),
  ),
  ...searchIndex.messageDocs([
    { ref: "m00400", role: "user", text: "请搜索登录流程与身份验证", blockId: "b6" },
  ]),
];

const roleWeightDocs = searchIndex.messageDocs([
  { ref: "m-tool", role: "tool", text: "match match here", blockId: "b1" },
  { ref: "m-user", role: "user", text: "match match here", blockId: "b1" },
  { ref: "m-assistant", role: "assistant", text: "match match here", blockId: "b1" },
]);

const searchCases = [
  { name: "defaults find an active block", query: "auth" },
  { name: "inactive blocks are searchable", query: "archived" },
  { name: "message hits carry the owning block", query: "jwt" },
  { name: "role weighting ranks user above tool", docs: roleWeightDocs, query: "match" },
  { name: "limit truncates the ranked list", query: "deploy", options: { limit: 1 } },
  { name: "preview centres on the match", query: "NEEDLE", options: { previewLength: 40 } },
  { name: "minScore filters weak matches", query: "pipeline", options: { minScore: 0.5 } },
  { name: "substring algorithm counts occurrences", query: "auth", options: { algorithm: "substring" } },
  { name: "bm25 algorithm", query: "auth", options: { algorithm: "bm25" } },
  { name: "fuzzy algorithm", query: "tokan", options: { algorithm: "fuzzy" } },
  { name: "hybrid typo tolerance", query: "tokan" },
  { name: "hybrid stemming matches morphology", query: "compressed" },
  { name: "empty query returns nothing", query: "" },
  { name: "whitespace-only query returns nothing", query: "   " },
  { name: "unknown algorithm returns nothing", query: "auth", options: { algorithm: "nope" } },
  {
    name: "roleWeights override equalizes roles",
    docs: roleWeightDocs,
    query: "match",
    options: { roleWeights: { user: 1, assistant: 1, tool: 1, block: 1 } },
  },
  { name: "cjk substring query", docs: cjkDocs, query: "登录", options: { algorithm: "substring" } },
];
for (const entry of searchCases) {
  entry.docs = entry.docs ?? docs;
  entry.expected = searchIndex.searchBlocks(entry.docs, entry.query, entry.options ?? {});
}

const needleDocs = searchIndex.messageDocs([
  {
    ref: "m00900",
    role: "assistant",
    text: "padding ".repeat(20) + " NEEDLE found here " + "more ".repeat(20),
    blockId: "b1",
  },
]);
const previewCases = [
  { name: "preview centres on the matched term", docs: needleDocs, query: "NEEDLE", options: { previewLength: 40 } },
  { name: "preview falls back to the head", docs: needleDocs, query: "absent", options: { previewLength: 20 } },
  {
    name: "duplicate docs keep the first position for ties",
    docs: searchIndex.messageDocs([
      { ref: "m1", role: "user", text: "match match here", blockId: "b1" },
      { ref: "m2", role: "user", text: "match match here", blockId: "b1" },
      { ref: "m3", role: "tool", text: "match match here", blockId: "b1" },
    ]),
    query: "match",
    options: {},
  },
];
for (const entry of previewCases) {
  entry.expected = searchIndex.searchBlocks(entry.docs, entry.query, entry.options ?? {});
}

const embed = async (texts: string[]): Promise<number[][]> =>
  texts.map((text) => [text.length, text.split("a").length - 1]);
searchRegistry.registerSearchAlgorithm(
  semantic.createSemanticAlgorithm({ name: "semantic-test", embed }),
);

const semanticDocs = searchIndex.messageDocs([
  { ref: "m1", role: "user", text: "aaa login flow", blockId: "b1" },
  { ref: "m2", role: "tool", text: "0123456789abcdef", blockId: "b2" },
  { ref: "m3", role: "assistant", text: "aaa", blockId: "b1" },
]);

const asyncCases = [
  {
    name: "semantic scores by cosine",
    docs: semanticDocs,
    query: "aaa",
    options: { algorithm: "semantic-test" },
  },
  {
    name: "semantic limit applies after scoring",
    docs: semanticDocs,
    query: "aaa",
    options: { algorithm: "semantic-test", limit: 1 },
  },
  {
    name: "async entry accepts sync algorithms",
    docs: semanticDocs,
    query: "login",
    options: { algorithm: "hybrid" },
  },
];
for (const entry of asyncCases) {
  entry.docs = entry.docs ?? semanticDocs;
  entry.expected = await searchIndex.searchBlocksAsync(entry.docs, entry.query, entry.options ?? {});
}

let asyncSyncError: string | null = null;
try {
  searchIndex.searchBlocks(semanticDocs, "aaa", { algorithm: "semantic-test" });
} catch (error) {
  asyncSyncError = (error as Error).message;
}

const mismatchDocs = searchIndex.messageDocs([{ ref: "m9", role: "user", text: "login" }]);
const throwingEmbed = async (): Promise<number[][]> => [];
searchRegistry.registerSearchAlgorithm(
  semantic.createSemanticAlgorithm({ name: "semantic-mismatch", embed: throwingEmbed }),
);
const mismatchResult = await searchIndex.searchBlocksAsync(mismatchDocs, "login", {
  algorithm: "semantic-mismatch",
});

const builtinNames = ["substring", "bm25", "fuzzy", "hybrid"];

process.stdout.write(
  JSON.stringify(
    {
      blockDocCases,
      messageDocCases,
      searchCases,
      previewCases,
      asyncCases,
      asyncSyncError,
      mismatchResult,
      defaultAlgorithm: searchTypes.DEFAULT_ALGORITHM,
      defaultRoleWeights: clone(searchTypes.DEFAULT_ROLE_WEIGHTS),
      builtinNames,
    },
    null,
    2,
  ) + "\n",
);

// Golden-fixture generator for the Go port of kernel/src/packs.ts.
//
// Run from the relay-aggregator checkout so the committed testdata/packs
// directory resolves:
//
//   cd <relay-aggregator>
//   KERNEL_SRC=<billion-context>/kernel/src node --import tsx \
//     internal/acp/testdata/gen/packs.mts > internal/acp/testdata/packs.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const packs = (await import(pathToFileURL(join(root, "packs.ts")).href)) as any;

if (process.env.FIXTURE_CWD) process.chdir(process.env.FIXTURE_CWD);
const fixtureDir = "testdata/packs";

const {
  isValidPackName,
  sanitizePackSurface,
  defaultPack,
  leanPack,
  leanHowToCompress,
  TIMELINE_RULE_LINE,
  LEAN_HOW_TO_COMPRESS_TIMESTAMPED,
  builtinSource,
  createDirPackSource,
  createPackResolver,
  defaultPackSources,
} = packs;

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

const nameCases = [
  "default",
  "lean",
  "team",
  "team.v2",
  "team_v2-beta",
  "..",
  "a..b",
  ".hidden",
  "-dash",
  "",
  "with space",
  "nested/name",
  "UPPER",
  "0start",
];

const sanitizeCases = [
  {
    name: "full valid surface",
    raw: {
      prompts: { compressPhilosophy: "philosophy", tier3CondenseRules: "t3", bogus: "x", tier2DistillRules: 4 },
      promptSections: { acpTags: "tags", tools: null, philosophy: "lead", bogus: "x", howToCompress: 3 },
      nudgeSections: { efficiencyNote: "note", t2Guidance: null, bogus: "x" },
      toolPrompts: {
        compress: {
          description: "desc",
          paramDescriptions: { content: "content", bad: 2 },
        },
        decompress: { description: 7 },
        search_context: { paramDescriptions: [] },
        acp_status: {},
        bogus: [1],
      },
      adapters: { pi: { promptSections: { acpTags: "a" } }, array: [1, 2] },
    },
  },
  {
    name: "empty object",
    raw: {},
  },
  {
    name: "null raw",
    raw: null,
  },
  {
    name: "arrays are malformed",
    raw: {
      prompts: [],
      promptSections: [],
      nudgeSections: [],
      toolPrompts: [],
      adapters: [],
    },
  },
  {
    name: "wrong types",
    raw: {
      prompts: "not an object",
      promptSections: 4,
      nudgeSections: null,
      toolPrompts: null,
      adapters: "nope",
    },
  },
];

const sanitize = sanitizeCases.map((testCase) => ({
  name: testCase.name,
  raw: clone(testCase.raw),
  expected: testCase.raw === null ? sanitizePackSurface(null) : sanitizePackSurface(clone(testCase.raw)),
}));

const builtin = {
  list: builtinSource.list(),
  resolveDefault: builtinSource.resolve("default"),
  resolveLean: builtinSource.resolve("lean"),
  resolveMissing: builtinSource.resolve("missing"),
  defaultPack,
  leanPack,
};

const dirSource = createDirPackSource("project", fixtureDir);
const dirResolveNames = ["team", "lean", "broken", "array", "null", "string", "missing", "bad name", "folder"];
const dir = {
  sourceId: dirSource.id,
  resolve: dirResolveNames.map((name) => ({ name, pack: dirSource.resolve(name) })),
  // Node's readdirSync order is host-dependent; the Go port sorts names, so
  // the fixture pins set semantics (sorted by name) explicitly.
  list: [...dirSource.list()].sort((a: any, b: any) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0)),
};

const resolver = createPackResolver([dirSource, builtinSource]);
const resolverFixture = {
  resolveTeam: resolver.resolve("team"),
  resolveLean: resolver.resolve("lean"),
  resolveDefault: resolver.resolve("default"),
  resolveMissing: resolver.resolve("missing"),
  resolveBadName: resolver.resolve("bad name"),
  resolveTraversal: resolver.resolve("../team"),
  listNamesSorted: resolver.listPacks().map((pack: any) => pack.name).sort(),
};

const chain = defaultPackSources({
  projectDir: fixtureDir,
  userDirs: [fixtureDir],
});
const chainFixture = {
  ids: chain.map((source: any) => source.id),
};

process.stdout.write(
  JSON.stringify(
    {
      names: nameCases.map((name) => ({ name, valid: isValidPackName(name) })),
      sanitize,
      builtin,
      dir,
      resolver: resolverFixture,
      chain: chainFixture,
      leanHowToCompress: leanHowToCompress(),
      leanHowToCompressLanguage: leanHowToCompress(true),
      timelineRuleLine: TIMELINE_RULE_LINE,
      leanHowToCompressTimestamped: LEAN_HOW_TO_COMPRESS_TIMESTAMPED,
    },
    null,
    2,
  ) + "\n",
);

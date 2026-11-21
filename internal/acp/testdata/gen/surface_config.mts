// Golden-fixture generator for the Go port of kernel/src/surface-config.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/surface_config.mts \
//     > <relay-aggregator>/internal/acp/testdata/surface_config.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const { cloneWithDescriptions, applyAcpToolOverrides } = (await import(
  pathToFileURL(join(root, "surface-config.ts")).href
)) as any;

const clone = <T,>(value: T): T => JSON.parse(JSON.stringify(value)) as T;

const schemas = [
  { name: "empty overrides returns input", schema: { type: "object", properties: { a: { type: "string" } } }, overrides: {} },
  {
    name: "top-level property description",
    schema: {
      type: "object",
      properties: {
        content: { type: "string", description: "original content" },
        topic: { type: "string" },
      },
    },
    overrides: { content: "replaced content" },
  },
  {
    name: "nested array items",
    schema: {
      type: "object",
      properties: {
        ranges: {
          type: "array",
          items: {
            type: "object",
            properties: {
              summary: { type: "string", description: "old" },
              content: { type: "string" },
            },
          },
        },
      },
    },
    overrides: { summary: "new summary", content: "new content" },
  },
  {
    name: "primitives and arrays untouched",
    schema: { a: 1, b: "text", c: true, d: null, e: [1, { f: "g" }] },
    overrides: { a: "ignored", f: "not an object" },
  },
  {
    name: "property itself an object gets a description",
    schema: { properties: { wrapper: { type: "object", properties: {} } } },
    overrides: { wrapper: "wrapper description" },
  },
  {
    name: "array node never receives a description",
    schema: { wrapper: [1, 2, 3] },
    overrides: { wrapper: "ignored" },
  },
];

const toolSets = [
  {
    name: "anthropic shape",
    tools: [
      {
        name: "compress",
        description: "compress tool",
        input_schema: { type: "object", properties: { content: { type: "string", description: "old" } } },
      },
      { name: "decompress", description: "untouched", input_schema: { type: "object" } },
      { name: "acp_status", input_schema: { type: "object" } },
    ],
    overrides: {
      compress: { description: "new description", paramDescriptions: { content: "new content" } },
      acp_status: { description: "status surface" },
    },
  },
  {
    name: "openai chat shape",
    tools: [
      {
        type: "function",
        function: {
          name: "compress",
          description: "compress tool",
          parameters: { type: "object", properties: { content: { type: "string", description: "old" } } },
        },
      },
      { type: "function", function: { name: "decompress", parameters: { type: "object" } } },
    ],
    overrides: { compress: { paramDescriptions: { content: "openai content" } } },
  },
  {
    name: "responses flat shape",
    tools: [
      {
        type: "function",
        name: "compress",
        description: "compress tool",
        parameters: { type: "object", properties: { content: { type: "string", description: "old" } } },
      },
      { type: "function", name: "search_context", parameters: { type: "object" } },
    ],
    overrides: {
      compress: { description: "flat compress", paramDescriptions: { content: "flat content" } },
      missing: { description: "no tool" },
    },
  },
  {
    name: "nil overrides returns copy",
    tools: [{ name: "compress", description: "x" }],
    overrides: null,
  },
  {
    name: "function object falls back to tool name",
    tools: [{ function: { parameters: {} }, name: "compress", description: "fallback" }],
    overrides: { compress: { description: "by fallback" } },
  },
  {
    name: "tool without a name passes through",
    tools: [{ description: "nameless" }, { function: {}, description: "fn nameless" }],
    overrides: { "": { description: "empty key" } },
  },
  {
    name: "empty overrides map",
    tools: [{ name: "compress", description: "x" }],
    overrides: {},
  },
];

process.stdout.write(
  JSON.stringify(
    {
      clone: schemas.map((testCase) => ({
        name: testCase.name,
        schema: clone(testCase.schema),
        overrides: clone(testCase.overrides),
        expected: clone(cloneWithDescriptions(testCase.schema, testCase.overrides)),
      })),
      tools: toolSets.map((testCase) => ({
        name: testCase.name,
        tools: clone(testCase.tools),
        overrides: clone(testCase.overrides),
        expected: clone(
          testCase.overrides === null
            ? applyAcpToolOverrides(testCase.tools, undefined)
            : applyAcpToolOverrides(testCase.tools, testCase.overrides),
        ),
      })),
    },
    null,
    2,
  ) + "\n",
);

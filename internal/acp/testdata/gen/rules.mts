// Golden-fixture generator for the Go port of kernel/src/rules.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/rules.mts \
//     > <relay-aggregator>/internal/acp/testdata/rules.json

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const rules = (await import(pathToFileURL(join(root, "rules.ts")).href)) as any;
const { defaultConfig } = (await import(pathToFileURL(join(root, "config.ts")).href)) as any;
const { createInitialState } = (await import(pathToFileURL(join(root, "state.ts")).href)) as any;

const {
  RULE_TOOL_NAME,
  DEFAULT_RULE_LIMITS,
  RULES_USAGE_PROMPT,
  listRules,
  allocateRuleId,
  resolveRuleLimits,
  addRule,
  removeRule,
  clearRules,
  formatRulesForPrompt,
  formatRulesList,
} = rules;

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

const resolveLimits = [
  { name: "no config", config: null },
  { name: "default config", config: defaultConfig(100000) },
  { name: "maxRules override", config: defaultConfig(100000, { rules: { maxRules: 10 } }) },
  { name: "maxRuleChars override", config: defaultConfig(100000, { rules: { maxRuleChars: 80 } }) },
  { name: "both overrides", config: defaultConfig(100000, { rules: { maxRules: 3, maxRuleChars: 20 } }) },
].map((testCase) => ({
  name: testCase.name,
  config: clone(testCase.config),
  expected: clone(resolveRuleLimits(testCase.config ?? undefined)),
}));

const cases: any[] = [];

function scenario(name: string, initialRules: any[] = [], nextRuleId?: number) {
  const state = createInitialState();
  state.rules = clone(initialRules);
  if (nextRuleId !== undefined) state.nextRuleId = nextRuleId;
  const steps: any[] = [];
  return {
    name,
    stateBefore: clone(state),
    state,
    steps,
  };
}

function addStep(target: any, kind: string, payload: Record<string, unknown>, run: () => unknown): void {
  const result = run();
  const expected: any = clone(result);
  target.steps.push({
    kind,
    ...payload,
    expected,
    stateAfter: clone(target.state),
  });
}

function finish(target: any): void {
  cases.push({
    name: target.name,
    state: clone(target.stateBefore),
    steps: target.steps,
  });
}

{
  const target = scenario("add, dedupe, remove, clear lifecycle");
  addStep(target, "add", { text: "  always run tests before pushing  " }, () => addRule(target.state, "  always run tests before pushing  "));
  addStep(target, "add", { text: "never force-push" }, () => addRule(target.state, "never force-push"));
  addStep(target, "add", { text: "never force-push" }, () => addRule(target.state, "never force-push"));
  addStep(target, "list", {}, () => listRules(target.state));
  addStep(target, "formatPrompt", {}, () => formatRulesForPrompt(target.state));
  addStep(target, "formatList", {}, () => formatRulesList(listRules(target.state)));
  addStep(target, "allocate", {}, () => allocateRuleId(target.state));
  addStep(target, "remove", { id: "rule1" }, () => removeRule(target.state, "rule1"));
  addStep(target, "remove", { id: "  rule1  " }, () => removeRule(target.state, "  rule1  "));
  addStep(target, "allocate", {}, () => allocateRuleId(target.state));
  addStep(target, "add", { text: "third rule" }, () => addRule(target.state, "third rule"));
  addStep(target, "clear", {}, () => clearRules(target.state));
  addStep(target, "clear", {}, () => clearRules(target.state));
  addStep(target, "list", {}, () => listRules(target.state));
  addStep(target, "formatPrompt", {}, () => formatRulesForPrompt(target.state));
  finish(target);
}

{
  const target = scenario("limits: empty, over-length, cap, custom limits");
  addStep(target, "add", { text: "   " }, () => addRule(target.state, "   "));
  addStep(target, "add", { text: "y".repeat(301) }, () => addRule(target.state, "y".repeat(301)));
  addStep(target, "add", { text: "y".repeat(301), limits: { maxRuleChars: 400 } }, () =>
    addRule(target.state, "y".repeat(301), { maxRuleChars: 400 }),
  );
  addStep(target, "add", { text: "rule text 0" }, () => addRule(target.state, "rule text 0"));
  addStep(target, "add", { text: "one too many", limits: { maxRules: 2 } }, () =>
    addRule(target.state, "one too many", { maxRules: 2 }),
  );
  addStep(target, "add", { text: "explicit zero limits", limits: { maxRules: 0, maxRuleChars: 0 } }, () =>
    addRule(target.state, "explicit zero limits", { maxRules: 0, maxRuleChars: 0 }),
  );
  finish(target);
}

{
  const target = scenario("unicode length counts UTF-16 code units", [], 1);
  addStep(target, "add", { text: "改写后的规则内容", limits: { maxRuleChars: 7 } }, () => addRule(target.state, "改写后的规则内容", { maxRuleChars: 7 }));
  addStep(target, "add", { text: "🚀🚀🚀", limits: { maxRuleChars: 6 } }, () => addRule(target.state, "🚀🚀🚀", { maxRuleChars: 6 }));
  addStep(target, "add", { text: "🚀🚀🚀", limits: { maxRuleChars: 5 } }, () => addRule(target.state, "🚀🚀🚀", { maxRuleChars: 5 }));
  finish(target);
}

{
  const target = scenario(
    "hand-crafted ids backfill the counter",
    [
      { id: "rule7", text: "seven" },
      { id: "rule3", text: "three" },
      { id: "custom", text: "custom id" },
    ],
    2,
  );
  addStep(target, "allocate", {}, () => allocateRuleId(target.state));
  addStep(target, "add", { text: "eight" }, () => addRule(target.state, "eight"));
  addStep(target, "allocate", {}, () => allocateRuleId(target.state));
  finish(target);
}

{
  const target = scenario("hand-crafted state without nextRuleId", [], undefined);
  finish(target);
}

process.stdout.write(
  JSON.stringify(
    {
      ruleToolName: RULE_TOOL_NAME,
      defaultRuleLimits: clone(DEFAULT_RULE_LIMITS),
      rulesUsagePrompt: RULES_USAGE_PROMPT,
      resolveLimits,
      cases,
    },
    null,
    2,
  ) + "\n",
);

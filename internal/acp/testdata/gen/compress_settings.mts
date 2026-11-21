// Golden-fixture generator for the Go port of the proxy compression-settings
// layer (src/compress-settings.ts + the src/config.ts read subset).
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/compress_settings.mts \
//     > <relay-aggregator>/internal/acp/testdata/compress_settings.json
//
// The generator writes deterministic JSON: the resolved Config is reduced to
// the fields this port maps (Go types carry no camelCase JSON tags, so the
// fixture uses an explicit view rather than serializing Config).

import { pathToFileURL } from "node:url";
import { join } from "node:path";

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const kernel = (await import(pathToFileURL(join(root, "index.ts")).href)) as any;
const cs = (await import(pathToFileURL(join(process.cwd(), "..", "src", "compress-settings.ts")).href)) as any;

const { defaultConfig } = kernel;

function stripped<T>(value: T): any {
    return JSON.parse(JSON.stringify(value));
}

function configView(config: any): any {
    const nudge = config.nudge ?? {};
    return stripped({
        modelContextLimit: config.modelContextLimit,
        nudge: {
            maxContextLimitPct: nudge.maxContextLimitPct,
            emergencyThresholdPct: nudge.emergencyThresholdPct,
            growthFloor: nudge.growthFloor,
            growthCap: nudge.growthCap,
            minPressureBenefitTokens: nudge.minPressureBenefitTokens,
            requireUsageSampleForPressure: nudge.requireUsageSampleForPressure,
            maxEstimateHoldRounds: nudge.maxEstimateHoldRounds,
            tierGrowthTokens: nudge.tierGrowthTokens,
        },
        truncate: { threshold: config.truncate?.threshold },
        compress: {
            minCompressRange: config.compress?.minCompressRange,
            maxSummaryLength: config.compress?.maxSummaryLength,
            minSummaryLength: config.compress?.minSummaryLength,
        },
        tiers: { enabled: config.tiers?.enabled },
        preserveRecentMessages: config.preserveRecentMessages,
        preserveRecentTokens: config.preserveRecentTokens,
        protectedTools: config.protectedTools,
        protectedLatestTools: config.protectedLatestTools,
        neverPreserveRecentTools: config.neverPreserveRecentTools,
        preserveRecentTools: config.preserveRecentTools,
        absorb: config.absorb,
        ccr: config.ccr,
        blockOps: config.blockOps,
        rules: config.rules,
        externalSummary: config.externalSummary,
    });
}

const contextLimits = [
    { name: "number", raw: 123456, native: 200000 },
    { name: "percent", raw: "70%", native: 200000 },
    { name: "percent fraction", raw: "12.5%", native: 128000 },
    { name: "percent spaced", raw: " 70 % ", native: 200000 },
    { name: "numeric string", raw: "1234", native: 200000 },
    { name: "invalid string", raw: "abc", native: 200000 },
    { name: "zero number", raw: 0, native: 200000 },
    { name: "negative", raw: -5, native: 200000 },
    { name: "absent", raw: undefined, native: 200000 },
    { name: "fraction rounds down", raw: 1234.9, native: 200000 },
].map((testCase) => ({
    name: testCase.name,
    raw: testCase.raw ?? null,
    native: testCase.native,
    expected: cs.resolveContextLimitValue(testCase.raw, testCase.native),
}));

const merges = [
    {
        name: "empty",
        global: undefined,
        provider: undefined,
        model: undefined,
    },
    {
        name: "global only",
        global: {
            maxContextLimit: "75%",
            nudgeGrowthTokens: 20000,
            tiers: true,
            protectedTools: ["skill"],
        },
    },
    {
        name: "provider overrides global field",
        global: { maxContextLimit: "75%", emergencyThresholdPercent: "95%" },
        provider: { maxContextLimit: "60%" },
    },
    {
        name: "model deepest wins",
        global: { preserveRecentMessages: 4 },
        provider: { preserveRecentMessages: 6 },
        model: { preserveRecentMessages: 8 },
    },
    {
        name: "undefined deeper does not clear",
        global: { nudgeGrowthTokens: 10000, minCompressRangeChars: 5000 },
        provider: { nudgeGrowthTokens: undefined },
        model: undefined,
    },
    {
        name: "prompts sub-field merge",
        global: { prompts: { compressPhilosophy: "G", howToCompressRules: "H" }, acknowledgePromptsRisk: true },
        provider: { prompts: { howToCompressRules: "P" } },
        model: { prompts: { tier2DistillRules: "M2" } },
    },
    {
        name: "absorb sub-field merge",
        global: { absorb: { enabled: true, minToolTokens: 1000 } },
        provider: { absorb: { toolName: "distill" } },
        model: { absorb: { minToolTokens: 2000 } },
    },
    {
        name: "tier nudge merge",
        global: { tierNudgeTokens: { t1: 1000, t2: 2000 } },
        provider: { tierNudgeTokens: { t2: 2500, t3: 3000 } },
    },
    {
        name: "ccr merge",
        global: { ccr: { enabled: true, minToolTokens: 4000 } },
        model: { ccr: { maxHeadChars: 128 } },
    },
    {
        name: "min compress alias per level",
        global: { minCompressRange: 4000 },
        provider: { minCompressRangeChars: 6000 },
        model: { minCompressRange: 9000 },
    },
    {
        name: "min compress alias same level new wins",
        global: { minCompressRange: 4000, minCompressRangeChars: 5000 },
    },
    {
        name: "arrays whole replace",
        global: { protectedTools: ["a"], neverPreserveRecentTools: ["read"] },
        provider: { protectedTools: [] },
    },
    {
        name: "nested multi",
        global: { reasoning: { drop: true, threshold: 2048 }, outputSteering: { enabled: true } },
        provider: { reasoning: { threshold: 4096 } },
        model: { outputSteering: { verbosityLevel: 2 } },
    },
].map((testCase) => {
    const value = testCase as any;
    return {
        name: value.name,
        global: value.global ?? null,
        provider: value.provider ?? null,
        model: value.model ?? null,
        merged: stripped(cs.mergeCompress(value.global, value.provider, value.model)),
        hasSettings: cs.hasCompressSettings(cs.mergeCompress(value.global, value.provider, value.model)),
    };
});

const compressResolution = [
    {
        name: "exact url longest prefix",
        routes: {
            "https://api.example.com": { compress: { maxContextLimit: "70%" } },
            "https://api.example.com/v1": { compress: { maxContextLimit: "80%" } },
        },
        url: "https://api.example.com/v1/chat",
        model: "m1",
        global: null,
    },
    {
        name: "model entry compress",
        routes: {
            "https://api.example.com": {
                compress: { maxContextLimit: "70%" },
                models: { m1: { compress: { nudgeGrowthTokens: 30000 } } },
            },
        },
        url: "https://api.example.com/v1",
        model: "m1",
        global: { emergencyThresholdPercent: "95%" },
    },
    {
        name: "canonical model fallback",
        routes: {
            "https://api.example.com": {
                models: { "vendor/model.1": { compress: { preserveRecentTokens: 16000 } } },
            },
        },
        url: "https://api.example.com",
        model: "vendor-model-1",
        global: null,
    },
    {
        name: "canonical ambiguity yields nothing",
        routes: {
            "https://api.example.com": {
                models: {
                    "a/b": { compress: { preserveRecentTokens: 1 } },
                    "a_b": { compress: { preserveRecentTokens: 2 } },
                },
            },
        },
        url: "https://api.example.com",
        model: "a-b",
        global: null,
    },
    {
        name: "no route",
        routes: { "https://other.example.com": { compress: { maxContextLimit: "50%" } } },
        url: "https://api.example.com",
        model: "m1",
        global: { nudgeGrowthTokens: 10000 },
    },
].map((testCase) => {
    const value = testCase as any;
    return {
        name: value.name,
        routes: value.routes,
        url: value.url,
        model: value.model,
        global: value.global ?? null,
        resolved: stripped(cs.resolveCompress(value.routes, value.url, value.model, value.global ?? undefined)),
    };
});

const applyCases = [
    {
        name: "no settings keeps base",
        limit: 100000,
        settings: {},
    },
    {
        name: "percent thresholds",
        limit: 200000,
        settings: { maxContextLimit: "75%", emergencyThresholdPercent: "95%" },
    },
    {
        name: "growth tokens flatten",
        limit: 100000,
        settings: { nudgeGrowthTokens: 30000 },
    },
    {
        name: "zero growth tokens ignored",
        limit: 100000,
        settings: { nudgeGrowthTokens: 0 },
    },
    {
        name: "pressure knobs",
        limit: 100000,
        settings: { minPressureBenefitTokens: 0, requireUsageSampleForPressure: false, maxEstimateHoldRounds: 3.9 },
    },
    {
        name: "tier nudge",
        limit: 100000,
        settings: { tierNudgeTokens: { t1: 10000, t3: 40000 } },
    },
    {
        name: "avoid empty tier object",
        limit: 100000,
        settings: { tierNudgeTokens: {} },
    },
    {
        name: "tiers and preserves",
        limit: 100000,
        settings: { tiers: true, preserveRecentMessages: 6, preserveRecentTokens: 32000 },
    },
    {
        name: "compress lengths and alias",
        limit: 100000,
        settings: { minCompressRange: 4321, maxSummaryLength: 111, minSummaryLength: 7 },
    },
    {
        name: "canonical alias wins",
        limit: 100000,
        settings: { minCompressRange: 4321, minCompressRangeChars: 8765 },
    },
    {
        name: "tool lists replace",
        limit: 100000,
        settings: {
            protectedTools: ["skill"],
            protectedLatestTools: ["todo*"],
            neverPreserveRecentTools: [],
            preserveRecentTools: ["read"],
        },
    },
    {
        name: "absorb resolved",
        limit: 100000,
        settings: {
            absorb: {
                enabled: true,
                toolName: "distill",
                minToolTokens: 1234,
                contextThresholdPct: "50%",
                excludeTools: ["read"],
                mediaOnly: false,
            },
        },
    },
    {
        name: "absorb partial defaults",
        limit: 100000,
        settings: { absorb: { enabled: true } },
    },
    {
        name: "ccr opt in",
        limit: 100000,
        settings: { ccr: { enabled: true, minToolTokens: 5000, maxHeadChars: 128, excludeTools: ["bash"] } },
    },
    {
        name: "block ops and rules",
        limit: 100000,
        settings: { blockOps: { enabled: true }, rules: true },
    },
    {
        name: "block ops explicit false",
        limit: 100000,
        settings: { blockOps: { enabled: false }, rules: false },
    },
    {
        name: "prompts ignored without ack",
        limit: 100000,
        settings: { prompts: { compressPhilosophy: "IGNORED" } },
    },
    {
        name: "prompts honored with ack",
        limit: 100000,
        settings: { prompts: { compressPhilosophy: "P", tier3CondenseRules: "T3" }, acknowledgePromptsRisk: true },
    },
].map((testCase) => {
    const value = testCase as any;
    const base = defaultConfig(100000);
    const resolved = cs.applyCompressSettings(base, value.limit, value.settings, {});
    return {
        name: value.name,
        limit: value.limit,
        settings: value.settings,
        view: configView(resolved),
        prompts: value.settings.prompts === undefined ? null : (() => {
            const prompts = cs.resolveCompressPrompts(cs.mergeCompress(undefined, undefined, value.settings));
            return {
                compressPhilosophy: prompts.compressPhilosophy,
                howToCompressRules: prompts.howToCompressRules,
                tier2DistillRules: prompts.tier2DistillRules,
                tier3CondenseRules: prompts.tier3CondenseRules,
            };
        })(),
    };
});

// resolveRequestConfig: the pure half of the per-request pipeline.
const requestConfigs = [
    {
        name: "unchanged returns base",
        routes: {},
        url: "https://api.example.com",
        model: "m1",
        native: null,
        global: null,
    },
    {
        name: "native limit change",
        routes: {},
        url: "https://api.example.com",
        model: "m1",
        native: 300000,
        global: null,
    },
    {
        name: "route compress applies",
        routes: {
            "https://api.example.com": { compress: { maxContextLimit: "70%" } },
        },
        url: "https://api.example.com/v1",
        model: "m1",
        native: 200000,
        global: null,
    },
    {
        name: "model context limit percent",
        routes: {
            "https://api.example.com": {
                models: { m1: { compress: { modelContextLimit: "50%" } } },
            },
        },
        url: "https://api.example.com",
        model: "m1",
        native: 200000,
        global: null,
    },
].map((testCase) => {
    const value = testCase as any;
    const base = defaultConfig(100000);
    const resolved = cs.resolveRequestConfig(base, value.routes, value.url, value.model, value.native ?? undefined, value.global ?? undefined, {});
    return {
        name: value.name,
        routes: value.routes,
        url: value.url,
        model: value.model,
        native: value.native,
        global: value.global,
        sameAsBase: resolved === base,
        view: configView(resolved),
    };
});

// Absorb resolution.
const absorbResolution = [
    { name: "absent", settings: null },
    { name: "empty", settings: {} },
    { name: "full", settings: { enabled: true, toolName: "t", minToolTokens: 7, contextThresholdPct: "25%", excludeTools: ["x"], mediaOnly: false } },
].map((testCase) => ({
    name: testCase.name,
    settings: testCase.settings,
    resolved: stripped(testCase.settings === null ? null : cs.resolveAbsorbSettings(testCase.settings)),
}));

process.stdout.write(JSON.stringify({
    contextLimits,
    merges,
    compressResolution,
    applyCases,
    requestConfigs,
    absorbResolution,
}, null, 2) + "\n");

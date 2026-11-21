// Golden-fixture generator for the Go port of the proxy session layer:
// src/session.ts (effective config, status baselines, nudge stamps,
// anchors, transient notes), src/session-gc.ts (pure decision helpers),
// src/session-id.ts, src/session-resolve.ts and the persistence snapshot
// surfaces of src/prefix-affinity.ts / src/affinity-persist.ts.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/session_layer.mts \
//     > <relay-aggregator>/internal/acp/testdata/session_layer.json
//
// The generator points BILI_CONFIG_FILE at a nonexistent path so the host
// config-file tier can never make the output machine-dependent, and pins
// Date.now.

import { pathToFileURL } from "node:url";
import { join } from "node:path";

process.env.BILI_CONFIG_FILE = "/nonexistent/relay-aggregator-golden-config.json";
process.env.BILI_STATE_DIR = "/nonexistent/relay-aggregator-golden-state";

const FIXED_NOW = 1_700_000_000_000;
const realNow = Date.now;
Date.now = () => FIXED_NOW;

const root = process.env.KERNEL_SRC;
if (!root) throw new Error("set KERNEL_SRC to the kernel/src directory");
const kernel = (await import(pathToFileURL(join(root, "index.ts")).href)) as any;
const sessionModule = (await import(pathToFileURL(join(process.cwd(), "..", "src", "session.ts")).href)) as any;
const gcModule = (await import(pathToFileURL(join(process.cwd(), "..", "src", "session-gc.ts")).href)) as any;
const idModule = (await import(pathToFileURL(join(process.cwd(), "..", "src", "session-id.ts")).href)) as any;
const resolveModule = (await import(pathToFileURL(join(process.cwd(), "..", "src", "session-resolve.ts")).href)) as any;
const selfHeal = (await import(pathToFileURL(join(process.cwd(), "..", "src", "session-self-heal.ts")).href)) as any;
const subagent = (await import(pathToFileURL(join(process.cwd(), "..", "src", "subagent-sessions.ts")).href)) as any;
const affinity = (await import(pathToFileURL(join(process.cwd(), "..", "src", "prefix-affinity.ts")).href)) as any;
const imageRestore = (await import(pathToFileURL(join(process.cwd(), "..", "src", "image-restore.ts")).href)) as any;
const fs = await import("node:fs");
const nodePath = await import("node:path");
const configModule = (await import(pathToFileURL(join(process.cwd(), "..", "src", "config.ts")).href)) as any;

const { createInitialState, defaultConfig } = kernel;

const clone = (value) => JSON.parse(JSON.stringify(value));

function sessionLike(overrides = {}) {
    return {
        id: "sess",
        meta: {},
        stats: sessionModule.zeroStats(),
        metadata: { biliVersion: "fixture" },
        state: createInitialState(),
        transient: {},
        blockContents: new Map(),
        pendingRetrievals: [],
        createdAt: FIXED_NOW,
        lastSeen: FIXED_NOW,
        inFlight: 0,
        persisted: false,
        ...overrides,
    };
}

function configView(config) {
    const nudge = config.nudge ?? {};
    return clone({
        modelContextLimit: config.modelContextLimit,
        preserveRecentMessages: config.preserveRecentMessages,
        preserveRecentTokens: config.preserveRecentTokens,
        minCompressRange: config.compress?.minCompressRange,
        maxSummaryLength: config.compress?.maxSummaryLength,
        minSummaryLength: config.compress?.minSummaryLength,
        nudgeGrowthFloor: nudge.growthFloor,
        nudgeGrowthCap: nudge.growthCap,
        maxContextLimitPct: nudge.maxContextLimitPct,
        emergencyThresholdPct: nudge.emergencyThresholdPct,
        truncateThreshold: config.truncate?.threshold,
        protectedTools: config.protectedTools,
    });
}

function stripped(value) {
    if (value === undefined) return null;
    return JSON.parse(JSON.stringify(value));
}

// --- effective config -----------------------------------------------------

const configResolution = (() => {
    const stored = sessionLike();
    const configured = defaultConfig(200000, {
        preserveRecentMessages: 7,
        nudge: { growthFloor: 21000, growthCap: 31000 },
    });
    sessionModule.storeEffectiveConfig(stored, configured);
    const fallback = defaultConfig(100000, { preserveRecentMessages: 9 });
    const resolved = sessionModule.effectiveConfig(stored, fallback);
    const epoch = configModule.configFileEpoch;

    const stale = sessionLike({ metadata: { ...stored.metadata, effectiveConfigEpoch: "definitely-stale-epoch" } });
    const staleResolved = sessionModule.effectiveConfig(stale, fallback);

    const noStamp = sessionModule.effectiveConfig(sessionLike(), fallback);

    return {
        epochMatches: stored.metadata.effectiveConfigEpoch === epoch(),
        stored: configView(configured),
        resolved: configView(resolved),
        staleResolved: configView(staleResolved),
        unstamped: configView(noStamp),
        metadataKeys: Object.keys(stored.metadata).sort(),
    };
})();

// --- usage evidence / status baselines ------------------------------------

const baselineCases = [
    { name: "usage fresh", stats: { lastInputTokens: 50000, lastInputTokensSource: "usage", contextTokens: 50000, contextTokensSource: "usage", lastUsageGradeTokens: 49000 } },
    { name: "usage cycle stale", stats: { lastInputTokens: 50000, lastInputTokensSource: "usage", contextTokens: 50000, contextTokensSource: "estimate", localInputEstimate: 51234 } },
    { name: "usage cycle stale no estimate", stats: { lastInputTokens: 50000, lastInputTokensSource: "usage", contextTokens: 50000, contextTokensSource: "estimate" } },
    { name: "estimate keeps usage anchor", stats: { lastInputTokens: 174000, lastInputTokensSource: "estimate", contextTokens: 174000, contextTokensSource: "estimate", lastUsageGradeTokens: 60000, contextEstimateTokens: 61000 } },
    { name: "estimate no anchor", stats: { lastInputTokens: 174000, lastInputTokensSource: "estimate", contextTokens: 174000, contextTokensSource: "estimate" } },
    { name: "overflow arm", stats: { lastInputTokens: 128000, lastInputTokensSource: "overflow-arm", contextTokens: 128000, contextTokensSource: "usage" } },
    { name: "legacy no source", stats: { lastInputTokens: 70000, contextTokens: 70000, lastUsageGradeTokens: 65000 } },
    { name: "zero after credits", stats: { lastInputTokens: 0, lastInputTokensSource: "usage", contextTokens: 0, contextTokensSource: "usage", lastUsageGradeTokens: 80000 } },
    { name: "stale small demoted", stats: { lastInputTokens: 9000, lastInputTokensSource: "usage", contextTokens: 9000, contextTokensSource: "estimate", contextEstimateTokens: 100000 } },
    { name: "stale small boundary", stats: { lastInputTokens: 25000, lastInputTokensSource: "usage", contextTokens: 25000, contextTokensSource: "estimate", contextEstimateTokens: 100000 } },
    { name: "stale small no estimate", stats: { lastInputTokens: 9000, lastInputTokensSource: "usage", contextTokens: 9000, contextTokensSource: "estimate" } },
].map((testCase) => {
    const session = sessionLike({ stats: { ...sessionModule.zeroStats(), ...testCase.stats } });
    const best = sessionModule.displayContextBest({ stats: testCase.stats, metadata: { contextTokensAt: 1700000000000 } });
    const baseline = {
        evidence: sessionModule.evidenceInputBaseline(testCase.stats),
        cycleStale: sessionModule.usageAnchorCycleStale(testCase.stats),
        status: sessionModule.statusInputBaseline(session),
        staleSmall: sessionModule.staleSmallAnchorFallback(testCase.stats, testCase.stats.lastInputTokens),
        best,
    };
    return { name: testCase.name, stats: testCase.stats, expected: stripped(baseline) };
});

const bestCases = [
    { name: "usage", stats: { contextTokens: 1234, contextTokensSource: "usage" }, metadata: { contextTokensAt: 1700000000000 } },
    { name: "usage no timestamp", stats: { contextTokens: 1234, contextTokensSource: "usage" }, metadata: {} },
    { name: "estimate anchored", stats: { contextTokens: 0, contextTokensSource: "estimate", lastUsageGradeTokens: 10, contextEstimateTokens: 5000, contextEstimateCalibrated: true }, metadata: {} },
    { name: "estimate unanchored", stats: { contextTokens: 0, contextTokensSource: "estimate", contextEstimateTokens: 5000 }, metadata: {} },
    { name: "upper fallback", stats: { contextTokens: 7000, contextTokensSource: "estimate" }, metadata: {} },
    { name: "unknown", stats: {}, metadata: {} },
].map((testCase) => ({
    name: testCase.name,
    stats: testCase.stats,
    metadata: testCase.metadata,
    expected: stripped(sessionModule.displayContextBest({ stats: testCase.stats, metadata: testCase.metadata })),
}));

// --- nudge stamps / reject / restore --------------------------------------

const nudgeStamps = (() => {
    const session = sessionLike();
    session.state.nudge.lastPerMessageNudgeTokens = 1000;
    session.state.nudge.lastNudgeShownTokens = 1234;
    session.state.nudge.lastShownByTier = { 1: 100, 2: 200 };
    const stamps = sessionModule.nudgeStampsOf(session);
    session.state.nudge.lastNudgeShownTokens = 9999;
    session.state.nudge.lastShownByTier = { 3: 300 };
    sessionModule.restoreNudgeStamps(session, stamps);
    const restored = { shown: session.state.nudge.lastNudgeShownTokens, byTier: session.state.nudge.lastShownByTier };

    const before = sessionModule.nudgeStampsOf(session);
    sessionModule.rejectNudge(session, before, 400);
    const rejected = {
        shown: session.state.nudge.lastNudgeShownTokens,
        byTier: session.state.nudge.lastShownByTier,
        held: session.transient.nudgeHeldAfterReject,
    };
    sessionModule.releaseNudgeHold(session);
    return {
        stamps,
        restored,
        rejected,
        afterRelease: { held: session.transient.nudgeHeldAfterReject ?? false },
    };
})();

// --- post-rebuild anchor --------------------------------------------------

const postRebuildAnchor = (() => {
    const session = sessionLike();
    sessionModule.setPostRebuildAnchor(session, 4321);
    const steps = [];
    const stampOf = () => session.metadata.postRebuildAnchor === undefined ? undefined : { ...session.metadata.postRebuildAnchor };
    steps.push({ step: "set", tokens: sessionModule.postRebuildAnchorTokens(session), stamp: stampOf() });
    sessionModule.tickPostRebuildAnchor(session);
    steps.push({ step: "tick1", tokens: sessionModule.postRebuildAnchorTokens(session), stamp: stampOf() });
    sessionModule.tickPostRebuildAnchor(session);
    sessionModule.tickPostRebuildAnchor(session);
    steps.push({ step: "tick3", tokens: sessionModule.postRebuildAnchorTokens(session), hasStamp: session.metadata.postRebuildAnchor !== undefined });
    sessionModule.setPostRebuildAnchor(session, 100);
    sessionModule.clearPostRebuildAnchor(session);
    steps.push({ step: "cleared", tokens: sessionModule.postRebuildAnchorTokens(session), hasStamp: session.metadata.postRebuildAnchor !== undefined });

    const corrupt = sessionLike();
    corrupt.metadata.postRebuildAnchor = { tokens: "bad" };
    const corrupt2 = sessionLike();
    corrupt2.metadata.postRebuildAnchor = { tokens: 5 };
    const negative = sessionLike();
    sessionModule.setPostRebuildAnchor(negative, -1);
    return {
        steps,
        corruptTokens: sessionModule.postRebuildAnchorTokens(corrupt),
        mapTokens: sessionModule.postRebuildAnchorTokens(corrupt2),
        negative: { tokens: sessionModule.postRebuildAnchorTokens(negative), hasStamp: negative.metadata.postRebuildAnchor !== undefined },
    };
})();

// --- truncated upstream / aborted turn ------------------------------------

const transientNotes = (() => {
    const truncated = sessionLike();
    sessionModule.noteTruncatedUpstream(truncated, "anthropic", "eof");
    const fresh = sessionModule.truncatedUpstreamOf(truncated);
    const nonConsuming = sessionModule.truncatedUpstreamOf(truncated);
    const expired = sessionLike({ transient: { truncatedUpstream: { at: FIXED_NOW - 300001, protocol: "openai", cause: "read-error" } } });
    const expiredRead = sessionModule.truncatedUpstreamOf(expired);
    const empty = sessionModule.truncatedUpstreamOf(sessionLike());

    const aborted = sessionLike();
    aborted.stats.lastInputTokens = 50000;
    sessionModule.noteAbortedTurn(aborted);
    const pending = { ...aborted.transient.abortReanchor };
    sessionModule.absorbAbortedTurnGrowth(aborted, 50000);
    const unchanged = { fired: aborted.transient.abortReanchor !== undefined, nudge: clone(aborted.state.nudge) };
    sessionModule.absorbAbortedTurnGrowth(aborted, 51000);
    const absorbed = {
        pending,
        nudge: clone(aborted.state.nudge),
        flag: aborted.transient.abortReanchor !== undefined,
    };
    const expiredAbort = sessionLike({ transient: { abortReanchor: { anchor: 100, at: FIXED_NOW - 1800001 } } });
    expiredAbort.stats.lastInputTokens = 100;
    sessionModule.absorbAbortedTurnGrowth(expiredAbort, 200);
    const expiredState = { flag: expiredAbort.transient.abortReanchor !== undefined, nudge: clone(expiredAbort.state.nudge) };
    const zeroMeter = sessionLike();
    sessionModule.noteAbortedTurn(zeroMeter);
    return {
        truncated: {
            fresh: stripped(fresh ?? null),
            nonConsuming: stripped(nonConsuming ?? null),
            expired: stripped(expiredRead ?? null),
            expiredStampDropped: expired.transient.truncatedUpstream === undefined,
            empty: stripped(empty ?? null),
        },
        aborted: {
            pending,
            unchanged,
            absorbed,
            expired: expiredState,
            zeroMeterStamped: zeroMeter.transient.abortReanchor !== undefined,
        },
    };
})();

// --- diagnostics ----------------------------------------------------------

const diagnostics = (() => {
    const session = sessionLike({ stats: { ...sessionModule.zeroStats(), lastInputTokens: 1234, lastInputTokensSource: "usage" } });
    sessionModule.diagnoseSuccessWithoutUsage(session, "openai");
    const first = session.metadata.warnedNoUsage;
    sessionModule.diagnoseSuccessWithoutUsage(session, "openai");
    const noMetadata = sessionModule.diagnoseSuccessWithoutUsage({ id: "x", stats: sessionModule.zeroStats() }, "x");
    return { warned: first, noMetadata };
})();

// --- self heal ------------------------------------------------------------

function selfHealRound(name, { pluginAgent, metadata = {}, nudgeActive = true, pluginHeaderPresent = false, biliToolsDeclared = false, biliToolUses = 0, degradeAvailable = true, rounds = 6, stateMutations = () => {} }) {
    const session = sessionLike({ metadata: { ...metadata } });
    if (pluginAgent !== undefined) session.metadata.pluginAgent = pluginAgent;
    selfHeal._resetSelfHealForTest?.();
    const roundsOut = [];
    for (let index = 0; index < rounds; index += 1) {
        stateMutations(session, index);
        selfHeal.evaluateSelfHealRound(session, { pluginHeaderPresent, biliToolsDeclared, nudgeActive, biliToolUses, degradeAvailable }, () => {});
        roundsOut.push({
            selfHeal: session.metadata.selfHeal ?? null,
            suppressed: selfHeal.nudgeSuppressed(session),
            degraded: selfHeal.pluginLaneDegraded(session),
        });
    }
    return { name, inputs: { pluginAgent: pluginAgent ?? null, pluginHeaderPresent, biliToolsDeclared, nudgeActive, biliToolUses, degradeAvailable }, rounds: roundsOut, reductionKey: selfHeal.reductionKeyOf(session) };
}

const selfHealCases = [
    selfHealRound("zombie degrades", { pluginAgent: "dsh", rounds: 6 }),
    selfHealRound("zombie no injection", { pluginAgent: "dsh", degradeAvailable: false, rounds: 6 }),
    selfHealRound("idle suppresses", { rounds: 6 }),
    selfHealRound("reduction resets", { rounds: 6, stateMutations: (session, index) => { if (index === 3) session.state.nextBlockId += 1; } }),
    selfHealRound("tool use resets", { rounds: 6, biliToolUses: 1 }),
];

const selfHealRecovery = (() => {
    const session = sessionLike({ metadata: { selfHeal: { detected: "plugin-lane-gone", action: "degrade-to-proxy", since: FIXED_NOW - 1000 }, pluginAgent: "dsh" } });
    const restored = selfHeal.pluginLaneRestore(session, true, () => {});
    const noHeader = selfHeal.pluginLaneRestore(sessionLike({ metadata: { selfHeal: { detected: "x", action: "degrade-to-proxy", since: 1 } } }), false, () => {});
    const expired = sessionLike({ metadata: { selfHeal: { detected: "nudge-idle", action: "suppress-nudge", since: FIXED_NOW - 600001 } } });
    selfHeal.evaluateSelfHealRound(expired, { pluginHeaderPresent: false, biliToolsDeclared: false, nudgeActive: true, biliToolUses: 0, degradeAvailable: true }, () => {});
    const suppressedResume = sessionLike({ metadata: { selfHeal: { detected: "nudge-idle", action: "suppress-nudge", since: FIXED_NOW - 1000 } } });
    selfHeal.evaluateSelfHealRound(suppressedResume, { pluginHeaderPresent: false, biliToolsDeclared: false, nudgeActive: true, biliToolUses: 1, degradeAvailable: true }, () => {});
    return {
        restored,
        noHeader,
        capExpired: { selfHeal: expired.metadata.selfHeal ?? null },
        evidenceResume: { selfHeal: suppressedResume.metadata.selfHeal ?? null },
    };
})();

const selfHealProbes = (() => {
    const wireRequests = [
        { name: "top level flat", body: { tools: [{ name: "mcp__bili__compress" }] } },
        { name: "top level function", body: { tools: [{ function: { name: "mcp__bili__compress" } }] } },
        { name: "google declarations", body: { tools: [{ functionDeclarations: [{ name: "mcp__bili__compress" }] }] } },
        { name: "namespace", body: { tools: [{ name: "mcp__bili" }] } },
        { name: "responses additional tools", body: { input: [{ type: "additional_tools", tools: [{ name: "mcp__bili__compress" }] }] } },
        { name: "bare acp", body: { tools: [{ name: "compress" }] } },
    ];
    return {
        declares: wireRequests.map((entry) => ({
            name: entry.name,
            body: entry.body,
            declared: selfHeal.declaresMcpBiliToolsOnWire(entry.body),
            biliTools: selfHeal.biliToolsDeclaredOnWire(entry.body, "responses", undefined),
            namedCompress: selfHeal.biliToolsDeclaredOnWire(entry.body, "responses", "compress"),
        })),
        toolUses: selfHeal.countBiliToolUses([
            { id: "1", toolName: "compress" },
            { id: "2", toolName: "mcp__bili__decompress" },
            { id: "3", toolName: "read" },
            { id: "4" },
        ]),
    };
})();

// --- session id -----------------------------------------------------------

const headerCases = [
    { name: "plugin conversation wins", headers: { "x-bili-plugin": "dsh", "x-bili-plugin-conversation": "conv-1", "x-session-id": "other" } },
    { name: "plugin conversation without marker ignored", headers: { "x-bili-plugin-conversation": "conv-1", "x-session-id": "other" } },
    { name: "claude header", headers: { "x-claude-code-session-id": " claude-1 " } },
    { name: "grok header", headers: { "x-grok-session-id": "grok-1" } },
    { name: "affinity before generic", headers: { "x-session-affinity": "aff", "x-session-id": "sid" } },
    { name: "case sensitive names", headers: { "X-Session-Id": "upper" } },
    { name: "empty values skipped", headers: { "x-session-id": "   ", "session-id": "fallback" } },
    { name: "array-like absent", headers: {} },
].map((testCase) => ({
    name: testCase.name,
    headers: testCase.headers,
    source: stripped(idModule.conversationHeaderSource(testCase.headers) ?? null),
    value: idModule.clientConversationHeader(testCase.headers) ?? null,
    fingerprint: idModule.instructionsFingerprintApplies(testCase.headers, false),
    fingerprintOff: idModule.instructionsFingerprintApplies(testCase.headers, true),
    personaOrder: idModule.claudeAnthropicPersonaOrderApplies(testCase.headers),
    dshPersona: idModule.dshPersonaFingerprintApplies(testCase.headers),
}));

const zcodeCases = [
    { name: "match", parent: "p1", headers: { "x-zcode-query-source": "project_memory_extract", "x-zcode-session-type": "other", "x-session-id": "p1", "x-query-id": "q_1-a" } },
    { name: "wrong source", parent: "p1", headers: { "x-zcode-query-source": "x", "x-zcode-session-type": "other", "x-session-id": "p1", "x-query-id": "q1" } },
    { name: "wrong parent", parent: "p1", headers: { "x-zcode-query-source": "project_memory_extract", "x-zcode-session-type": "other", "x-session-id": "p2", "x-query-id": "q1" } },
    { name: "bad query", parent: "p1", headers: { "x-zcode-query-source": "project_memory_extract", "x-zcode-session-type": "other", "x-session-id": "p1", "x-query-id": "bad/query" } },
    { name: "query too long", parent: "p1", headers: { "x-zcode-query-source": "project_memory_extract", "x-zcode-session-type": "other", "x-session-id": "p1", "x-query-id": "x".repeat(129) } },
].map((testCase) => ({
    name: testCase.name,
    parent: testCase.parent,
    headers: testCase.headers,
    expected: idModule.zcodeMemoryConversation(testCase.parent, testCase.headers) ?? null,
}));

const claudeSubagentCases = [
    { name: "agent header subagent system", headers: { "x-claude-code-agent-id": "agent-1" }, system: ["You are a file search specialist."] },
    { name: "main system wins", headers: { "x-claude-code-agent-id": "agent-1" }, system: ["  You are Claude Code, Anthropic's official CLI."] },
    { name: "parent fallback", headers: { "x-claude-code-parent-agent-id": "parent-1" }, system: ["You are a background job."] },
    { name: "agent beats parent", headers: { "x-claude-code-agent-id": "agent-1", "x-claude-code-parent-agent-id": "parent-1" }, system: ["You are a background job."] },
    { name: "no headers", headers: {}, system: ["You are Claude Code"] },
    { name: "interactive prefix", headers: { "x-claude-code-agent-id": "agent-1" }, system: ["\tYou are an interactive agent for code"] },
].map((testCase) => ({
    name: testCase.name,
    headers: testCase.headers,
    system: testCase.system,
    agentId: idModule.claudeSubagentAgentId(testCase.headers, testCase.system) ?? null,
    split: idModule.claudeSubagentSplit("main", testCase.headers, testCase.system),
}));

const codexTurnCases = [
    { name: "user thread", headers: { "x-codex-turn-metadata": JSON.stringify({ thread_source: "user", thread_id: "t1" }), "thread-id": "t1" } },
    { name: "subagent thread", headers: { "x-codex-turn-metadata": JSON.stringify({ thread_source: "subagent", thread_id: "t1" }), "thread-id": "t1" } },
    { name: "mismatch", headers: { "x-codex-turn-metadata": JSON.stringify({ thread_source: "subagent", thread_id: "t1" }), "thread-id": "t2" } },
    { name: "missing thread id", headers: { "x-codex-turn-metadata": JSON.stringify({ thread_source: "subagent" }), "thread-id": "t1" } },
    { name: "bad json", headers: { "x-codex-turn-metadata": "{not json", "thread-id": "t1" } },
    { name: "array json", headers: { "x-codex-turn-metadata": "[]", "thread-id": "t1" } },
].map((testCase) => ({
    name: testCase.name,
    headers: testCase.headers,
    expected: stripped(idModule.codexTurnIdentity(testCase.headers) ?? null),
}));

const bodyIdentityCases = [
    { name: "openai system text", openai: { messages: [{ role: "system", content: "S1" }, { role: "user", content: "U" }, { role: "system", content: [{ text: "S2" }, { content: "ignored" }] }] } },
    { name: "openai empty system", openai: { messages: [{ role: "system", content: "" }, { role: "user", content: "U" }] } },
].map((testCase) => ({
    name: testCase.name,
    body: testCase.openai,
    systemText: idModule.openaiSystemTextForPersona(testCase.openai),
}));

const firstUserFragCases = [
    { name: "string", messages: [{ role: "user", content: " hello " }] },
    { name: "text blocks", messages: [{ role: "assistant", content: "skip" }, { role: "user", content: [{ type: "text", text: "A" }, { type: "tool_result", content: "x" }, { type: "text", text: "B" }] }] },
    { name: "empty first user falls through", messages: [{ role: "user", content: "" }, { role: "user", content: "second" }] },
    { name: "long capped", messages: [{ role: "user", content: "x".repeat(2000) }] },
    { name: "non array", messages: null },
].map((testCase) => ({
    name: testCase.name,
    messages: testCase.messages,
    frag: idModule.anthropicFirstUserFrag(testCase.messages),
}));

const laneTokenCases = [
    { name: "valid token in text", messages: [{ role: "user", content: "hello bili-lane-token:abcdef123456 world" }] },
    { name: "token in text block", messages: [{ role: "user", content: [{ type: "text", text: "ctx bili-lane-token:0123456789ab" }] }] },
    { name: "token in later message ignored", messages: [{ role: "user", content: "first" }, { role: "user", content: "bili-lane-token:abcdef123456" }] },
    { name: "boundary guard", messages: [{ role: "user", content: "xbili-lane-token:abcdef123456" }] },
    { name: "suffix guard", messages: [{ role: "user", content: "bili-lane-token:abcdef123456a" }] },
    { name: "not user", messages: [{ role: "assistant", content: "bili-lane-token:abcdef123456" }] },
].map((testCase) => ({
    name: testCase.name,
    messages: testCase.messages,
    token: idModule.claudeSubagentLaneTokenOf(testCase.messages) ?? null,
}));

const identityTransforms = (() => {
    const contentFingerprint = { value: "fp-1", source: "content-fingerprint", clientProvided: false };
    const header = { value: "h-1", source: "header", clientProvided: true };
    return {
        preferFromFingerprint: idModule.preferPromptCacheKeyIdentity(contentFingerprint, { prompt_cache_key: " pck-1 " }),
        preferFromFingerprintEmpty: idModule.preferPromptCacheKeyIdentity(contentFingerprint, { prompt_cache_key: "  " }),
        preferFromHeader: idModule.preferPromptCacheKeyIdentity(header, { prompt_cache_key: "pck-1" }),
        affinityClient: idModule.affinityToken(header),
        affinityGenerated: idModule.affinityToken(contentFingerprint) ?? null,
    };
})();

const pckCases = [
    { name: "client key kept", headers: "x-session-id", clientPck: "my-key", routing: "disabled" },
    { name: "plugin lane stamps", headers: "x-bili-plugin-conversation", clientPck: undefined, routing: "auto", sessionId: "s1" },
    { name: "plugin lane disabled drops", headers: "x-bili-plugin-conversation", clientPck: undefined, routing: "disabled", sessionId: "s1" },
    { name: "bili owned key dropped", headers: "x-bili-plugin-conversation", clientPck: "s1", routing: "auto", sessionId: "s1" },
    { name: "plugin lane client key kept", headers: "x-bili-plugin-conversation", clientPck: "client", routing: "auto", sessionId: "s1" },
    { name: "non plugin lane drops", headers: "x-session-id", clientPck: undefined, routing: "auto", sessionId: "s1" },
].map((testCase) => ({
    name: testCase.name,
    headers: testCase.headers,
    clientPck: testCase.clientPck ?? null,
    routing: testCase.routing,
    sessionId: testCase.sessionId ?? null,
    expected: idModule.resolveRelayAffinityPck(testCase.headers, testCase.clientPck, undefined, "https://upstream.example.com", testCase.routing, testCase.sessionId, "model-1"),
}));

// --- session resolve ------------------------------------------------------

function resolveScenario(spec) {
    resolveModule.resetSessionOrderForTest();
    const steps = spec.steps.map((step) => {
        const readStored = step.storedMsgIds === undefined ? undefined : (key) => (key === step.rawId ? step.storedMsgIds : null);
        const result = resolveModule.resolveSessionOrder(step.rawId, step.history, step.tag, step.model, step.token, step.discriminator, step.msgIds, readStored);
        return {
            key: result.key,
            action: result.action,
            reason: result.reason ?? null,
            skeleton: resolveModule.sessionOrderSkeletonOf(step.rawId) ?? null,
            snapshot: resolveModule.orderSnapshot().map((row) => ({ ...row, lastSeen: undefined })).sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0)),
        };
    });
    return {
        name: spec.name,
        steps: steps.map((step, index) => ({
            ...step,
            rawId: spec.steps[index].rawId,
            history: spec.steps[index].history,
            tag: spec.steps[index].tag ?? null,
            model: spec.steps[index].model ?? null,
            token: spec.steps[index].token ?? null,
            discriminator: spec.steps[index].discriminator ?? null,
            msgIds: spec.steps[index].msgIds ?? null,
            storedMsgIds: spec.steps[index].storedMsgIds ?? null,
            hasStoredMsgIds: spec.steps[index].storedMsgIds !== undefined,
        })),
    };
}

const h = (role, content) => ({ role, content });
const mainPlan = [
    { rawId: "conv-a", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysA" },
    { rawId: "conv-a", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysA" },
];

const resolveScenarios = [
    resolveScenario({ name: "claim then continue", steps: mainPlan }),
    resolveScenario({
        name: "tag change on continuing history reanchors",
        steps: [
            { rawId: "conv-b", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysA" },
            { rawId: "conv-b", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysB" },
        ],
    }),
    resolveScenario({
        name: "tag change stranger forks",
        steps: [
            { rawId: "conv-c", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysA" },
            { rawId: "conv-c", history: [h("user", "x9"), h("assistant", "y9"), h("user", "z9")], tag: "sysB" },
        ],
    }),
    resolveScenario({
        name: "truncated head reanchors",
        steps: [
            { rawId: "conv-d", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2"), h("assistant", "a2")], tag: "" },
            { rawId: "conv-d", history: [h("user", "u2"), h("assistant", "a2")], tag: "" },
        ],
    }),
    resolveScenario({
        name: "diverged order derives task",
        steps: [
            { rawId: "conv-e", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2"), h("assistant", "a2")], tag: "" },
            { rawId: "conv-e", history: [h("user", "p1"), h("assistant", "q1"), h("user", "p2"), h("assistant", "q2")], tag: "" },
        ],
    }),
    resolveScenario({
        name: "shallow blob derives aux",
        steps: [{ rawId: "conv-f", history: [h("user", "blob")], tag: "" }],
    }),
    resolveScenario({
        name: "tagged shallow claims",
        steps: [
            { rawId: "conv-g", history: [h("user", "blob")], tag: "sysG" },
            { rawId: "conv-g", history: [h("user", "blob")], tag: "sysG" },
        ],
    }),
    resolveScenario({
        name: "lane token derives persona",
        steps: [{ rawId: "conv-h", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysH", token: "abcdef123456", discriminator: "task prompt" }],
    }),
    resolveScenario({
        name: "msgid rescue reanchors",
        steps: [
            { rawId: "conv-i", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysA" },
            {
                rawId: "conv-i",
                history: [h("user", "other"), h("assistant", "other"), h("user", "other2")],
                tag: "sysB",
                msgIds: ["msg-1", "msg-2"],
                storedMsgIds: ["msg-2"],
            },
        ],
    }),
    resolveScenario({
        name: "msgid rescue miss keeps fork",
        steps: [
            { rawId: "conv-j", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysA" },
            {
                rawId: "conv-j",
                history: [h("user", "other"), h("assistant", "other"), h("user", "other2")],
                tag: "sysB",
                msgIds: ["msg-1"],
                storedMsgIds: null,
            },
        ],
    }),
    resolveScenario({
        name: "model switch reanchors",
        steps: [
            { rawId: "conv-k", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysA", model: "model-1" },
            { rawId: "conv-k", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2")], tag: "sysB", model: "model-2" },
        ],
    }),
    resolveScenario({
        name: "shorter divergent derives task",
        steps: [
            { rawId: "conv-l", history: [h("user", "u1"), h("assistant", "a1"), h("user", "u2"), h("assistant", "a2")], tag: "" },
            { rawId: "conv-l", history: [h("assistant", "a2")], tag: "" },
        ],
    }),
];

const orderSkeleton = (() => {
    resolveModule.resetSessionOrderForTest();
    const messages = [h("user", "u1"), h("assistant", JSON.stringify({ x: 1 })), h("tool", "result")];
    return {
        skeleton: resolveModule.orderSkeletonOf(messages),
        personaTag: resolveModule.personaConversationOrder("conv-m", messages, "sysM", undefined, undefined, undefined, undefined) ?? null,
    };
})();

// --- self/heal + subagent fixtures ---------------------------------------

const subagentCases = (() => {
    const messages = [
        { id: "m1", contentType: "tool-call", toolName: "task", text: JSON.stringify({ sessionId: "ses_abc123", prompt: "x" }) },
        { id: "m2", contentType: "tool-result", toolName: "task", text: '<task id="ses_def456" state="completed">\nbody' },
        { id: "m3", contentType: "tool-result", toolName: "subagent", text: '<subagent sessionID="ses_ghi789" state="completed">\nbody' },
        { id: "m4", contentType: "tool-call", toolName: "task", text: JSON.stringify({ sessionId: "bad id" }) },
        { id: "m5", contentType: "tool-call", toolName: "other", text: JSON.stringify({ sessionId: "ses_ignored" }) },
        { id: "m6", contentType: "tool-call", toolName: "task", text: "not json" },
    ];
    const covered = new Set(["m1", "m2", "m3", "m4", "m5", "m6"]);
    const partial = new Set(["m1", "m4"]);
    return {
        all: subagent.captureSubagentSessionIds(messages, covered),
        partial: subagent.captureSubagentSessionIds(messages, partial),
        note: subagent.subagentSessionNote("b3", ["ses_a", "ses_b"]),
    };
})();

const subagentSync = (() => {
    const session = sessionLike({ metadata: { pluginAgent: "opencode", subagentSessions: { b1: ["ses_child"] } } });
    session.state.blocks = [{ blockId: "b1", active: true }, { blockId: "b2", active: true }];
    subagent.syncSubagentSessions(
        session,
        [{ blockId: "b2", effectiveMessageIds: ["m1"], directBlockIds: ["b1"] }],
        [{ id: "m1", contentType: "tool-call", toolName: "task", text: JSON.stringify({ sessionId: "ses_new" }) }],
    );
    const after = clone(session.metadata.subagentSessions);
    const attachSession = sessionLike({ metadata: { pluginAgent: "opencode", subagentSessions: { b2: ["ses_new"] } } });
    attachSession.state.blocks = [{ blockId: "b2", active: true }];
    const attached = subagent.attachSubagentSessions(
        [
            { id: "acp_summary_b2", text: "summary" },
            { id: "acp_summary_gone", text: "old" },
            { id: "plain", text: "plain" },
        ],
        attachSession,
    );
    const untouched = subagent.attachSubagentSessions([{ id: "plain", text: "plain" }], sessionLike({ metadata: { pluginAgent: "opencode", subagentSessions: {} } }));
    return { after, attached, untouched };
})();

// --- session gc -----------------------------------------------------------

const gcViews = [
    {
        name: "v3 envelope",
        parsed: { id: "s1", savedAt: 1000, payload: { state: { blocks: [] }, blockContents: {}, stats: { contextTokens: 100 }, metadata: { rawInputTokens: 200 } } },
    },
    { name: "legacy flat", parsed: { id: "s2", savedAt: 2000, contextTokens: 300 } },
    { name: "compressed blocks", parsed: { savedAt: 3000, state: { blocks: [{ blockId: "b1" }] } } },
    { name: "block contents only", parsed: { savedAt: 3000, blockContents: { b1: {} } } },
    { name: "missing savedAt", parsed: { state: {} } },
    { name: "bad savedAt", parsed: { savedAt: "x" } },
    { name: "state not object", parsed: { savedAt: 1, state: [] } },
    { name: "blocks not array", parsed: { savedAt: 1, state: { blocks: {} } } },
    { name: "stats not object", parsed: { savedAt: 1, stats: 5 } },
    { name: "negative context", parsed: { savedAt: 1, stats: { contextTokens: -1 } } },
    { name: "non number raw", parsed: { savedAt: 1, metadata: { rawInputTokens: "5" } } },
    { name: "numeric strings in payload", parsed: { savedAt: "12", state: { blocks: [] } } },
].map((testCase) => ({
    name: testCase.name,
    view: stripped(gcModule.viewFromParsed(testCase.parsed)),
}));

const storeDocs = [
    { name: "valid", parsed: { version: 1, byHash: { h1: "hello", h2: "世界" }, byRef: { m1: { hash: "h1" } } } },
    { name: "wrong version", parsed: { version: 2, byHash: {}, byRef: {} } },
    { name: "missing byRef", parsed: { version: 1, byHash: {} } },
    { name: "non string value", parsed: { version: 1, byHash: { h1: 5 }, byRef: {} } },
    { name: "empty", parsed: { version: 1, byHash: {}, byRef: {} } },
    { name: "not object", parsed: [] },
].map((testCase) => ({
    name: testCase.name,
    tokens: gcModule.contentStoreTokens(testCase.parsed),
}));

const gcEligibility = [
    { name: "old small raw", view: { savedAt: 1000, contextTokens: 500, everCompressed: false, rawInputTokens: 700, storedTokens: 100 }, now: 10_000_000_000, cfg: { maxAgeMs: 604800000, maxTokens: 1000 } },
    { name: "young", view: { savedAt: 9_999_999_000, contextTokens: 500, everCompressed: false, rawInputTokens: null }, now: 10_000_000_000, cfg: { maxAgeMs: 604800000, maxTokens: 1000 } },
    { name: "compressed", view: { savedAt: 1000, contextTokens: 500, everCompressed: true, rawInputTokens: null }, now: 10_000_000_000, cfg: { maxAgeMs: 604800000, maxTokens: 1000 } },
    { name: "raw over cap", view: { savedAt: 1000, contextTokens: 10, rawInputTokens: 2000 }, now: 10_000_000_000, cfg: { maxAgeMs: 604800000, maxTokens: 1000 } },
    { name: "legacy context fallback", view: { savedAt: 1000, contextTokens: 900, rawInputTokens: null }, now: 10_000_000_000, cfg: { maxAgeMs: 604800000, maxTokens: 1000 } },
    { name: "companion pushes over", view: { savedAt: 1000, contextTokens: 900, storedTokens: 200, rawInputTokens: null }, now: 10_000_000_000, cfg: { maxAgeMs: 604800000, maxTokens: 1000 } },
].map((testCase) => ({
    name: testCase.name,
    eligible: gcModule.isGcEligible(testCase.view, testCase.now, testCase.cfg),
}));

const gcConfigs = (() => {
    const run = (env) => {
        for (const key of ["BILI_SESSION_GC", "BILI_SESSION_GC_MAX_AGE_DAYS", "BILI_SESSION_GC_MAX_TOKENS", "BILI_SESSION_GC_INTERVAL_MS"]) delete process.env[key];
        Object.assign(process.env, env);
        const value = gcModule.gcConfigFromEnv();
        for (const key of ["BILI_SESSION_GC", "BILI_SESSION_GC_MAX_AGE_DAYS", "BILI_SESSION_GC_MAX_TOKENS", "BILI_SESSION_GC_INTERVAL_MS"]) delete process.env[key];
        return value;
    };
    const cases = [
        { name: "defaults disabled", env: {} },
        { name: "enabled via 1", env: { BILI_SESSION_GC: "1" } },
        { name: "enabled via TRUE", env: { BILI_SESSION_GC: "TRUE" } },
        { name: "not enabled via yes", env: { BILI_SESSION_GC: "yes" } },
        { name: "custom windows", env: { BILI_SESSION_GC: "on", BILI_SESSION_GC_MAX_AGE_DAYS: "3", BILI_SESSION_GC_MAX_TOKENS: "500000", BILI_SESSION_GC_INTERVAL_MS: "60000" } },
        { name: "invalid windows fall back", env: { BILI_SESSION_GC: "1", BILI_SESSION_GC_MAX_AGE_DAYS: "0", BILI_SESSION_GC_MAX_TOKENS: "-4", BILI_SESSION_GC_INTERVAL_MS: "abc" } },
    ];
    return cases.map((testCase) => ({ name: testCase.name, config: run(testCase.env) }));
})();

const gcSweep = (() => {
    const dir = "/tmp/relay-aggregator-gc-fixture/sessions";
    const imgRoot = "/tmp/relay-aggregator-gc-fixture/img";
    const DAY = 86_400_000;
    fs.rmSync("/tmp/relay-aggregator-gc-fixture", { recursive: true, force: true });
    fs.mkdirSync(nodePath.join(dir, "anthropic"), { recursive: true });
    fs.mkdirSync(nodePath.join(imgRoot), { recursive: true });
    const old = new Date(FIXED_NOW - 30 * DAY);
    const write = (relPath, value, mtime = old) => {
        const full = nodePath.join(dir, relPath);
        fs.mkdirSync(nodePath.dirname(full), { recursive: true });
        fs.writeFileSync(full, JSON.stringify(value));
        fs.utimesSync(full, mtime, mtime);
        return full;
    };
    write("anthropic/old-small.json", { id: "sess-old-small", savedAt: FIXED_NOW - 30 * DAY, state: { blocks: [] }, metadata: { rawInputTokens: 100 } });
    write("anthropic/old-compressed.json", { savedAt: FIXED_NOW - 30 * DAY, state: { blocks: [{ blockId: "b1" }] } });
    write("anthropic/old-with-store.json", { savedAt: FIXED_NOW - 30 * DAY, state: { blocks: [] }, metadata: { rawInputTokens: 100 } });
    write("anthropic/old-with-store.content-store.json", { version: 1, byHash: { h1: "hello" }, byRef: { m1: { hash: "h1" } } });
    write("anthropic/young.json", { savedAt: FIXED_NOW - DAY, state: { blocks: [] } }, new Date(FIXED_NOW - DAY));
    write("anthropic/orphan.content-store.json", { version: 1, byHash: { h1: "orphan" }, byRef: { m1: { hash: "h1" } } });
    write("anthropic/referenced.content-store.json", { version: 1, byHash: { h1: "referenced" }, byRef: { m1: { hash: "h1" } } });
    write("anthropic/referenced.json", { savedAt: FIXED_NOW - 30 * DAY, state: { blocks: [{ blockId: "b9" }] } });
    write("anthropic/unreadable.json", "not-json-object");
    write(".hidden.json", { savedAt: FIXED_NOW - 30 * DAY });
    fs.mkdirSync(nodePath.join(imgRoot, imageRestore.restoreExportDirName("sess-old-small")), { recursive: true });
    fs.mkdirSync(nodePath.join(imgRoot, "stale-dir"), { recursive: true });
    fs.utimesSync(nodePath.join(imgRoot, "stale-dir"), old, old);

    const store = {
        enabled: true,
        readRawFile: (file) => {
            try {
                return JSON.parse(fs.readFileSync(file, "utf8"));
            } catch {
                return null;
            }
        },
        hasPending: () => false,
    };
    process.env.BILI_SESSION_GC = "1";
    async function gcSessionFilesResult() {
        return gcModule.gcSessionFiles({ dir, store, now: FIXED_NOW, imgRoot });
    }
    // gcSessionFiles is async; the caller awaits this IIFE at the bottom.
    return gcSessionFilesResult().then((value) => {
        delete process.env.BILI_SESSION_GC;
        const remainingFiles = [];
        const walk = (current) => {
            for (const entry of fs.readdirSync(current, { withFileTypes: true })) {
                const full = nodePath.join(current, entry.name);
                if (entry.isDirectory()) walk(full);
                else remainingFiles.push(nodePath.relative(dir, full));
            }
        };
        walk(dir);
        const imageDirs = fs.existsSync(imgRoot) ? fs.readdirSync(imgRoot).sort() : [];
        return { result: value, remainingFiles: remainingFiles.sort(), imageDirs };
    });
})();

// --- persistence snapshots ------------------------------------------------

const affinityPersistence = (() => {
    const entries = [
        { sessionId: "pfa-a", hv: 2, depth: 3, tailHash: "tail-a", itemHashes: ["i1", "i2", "i3"], lastSeen: 10, identified: false, normTailHash: "norm-a", tailFrags: ["f1"] },
        { sessionId: "pfa-b", depth: 1, tailHash: "tail-b", itemHashes: ["i1"], lastSeen: 20, identified: true },
    ];
    const resolver = new affinity.PrefixAffinityResolver();
    const imported = resolver.importSnapshot(entries);
    const exported = resolver.exportSnapshot();

    const malformed = new affinity.PrefixAffinityResolver().importSnapshot([
        { sessionId: 5, depth: 1, tailHash: "t", itemHashes: [] },
        { sessionId: "ok", depth: 1, tailHash: "t", itemHashes: [] },
        { sessionId: "bad-items", depth: 1, tailHash: "t", itemHashes: [5] },
        { sessionId: "no-depth", tailHash: "t", itemHashes: [] },
    ]);

    const capped = new affinity.PrefixAffinityResolver();
    const many = Array.from({ length: affinity.MAX_TRACKED_SESSIONS + 2 }, (_, index) => ({
        sessionId: `pfa-${String(index).padStart(4, "0")}`,
        depth: 1,
        tailHash: `tail-${index}`,
        itemHashes: [`i${index}`],
        lastSeen: index,
    }));
    capped.importSnapshot(many);
    const cappedExport = capped.exportSnapshot();
    const cappedKept = cappedExport.map((entry) => entry.sessionId).sort();
    return {
        entries,
        imported,
        exported,
        malformedEntries: [
            { sessionId: 5, depth: 1, tailHash: "t", itemHashes: [] },
            { sessionId: "ok", depth: 1, tailHash: "t", itemHashes: [] },
            { sessionId: "bad-items", depth: 1, tailHash: "t", itemHashes: [5] },
            { sessionId: "no-depth", tailHash: "t", itemHashes: [] },
        ],
        malformed,
        capped: {
            count: cappedExport.length,
            containsOldest: cappedKept.includes("pfa-0000"),
            firstKept: cappedKept.slice(0, 2),
            lastKept: cappedKept.slice(-2),
        },
    };
})();

const orderPersistence = (() => {
    resolveModule.resetSessionOrderForTest();
    const entries = [
        { id: "conv-1", kinds: ["user", "assistant"], frags: ["f1", "f2"], tagHash: "t1", lastSeen: 10 },
        { id: "conv-2", kinds: ["user"], frags: ["f1"], tagHash: "", model: "m1", lastSeen: 20 },
    ];
    const applied = resolveModule.applyOrderSnapshot(entries);
    const snapshot = resolveModule.orderSnapshot().sort((a, b) => (a.id < b.id ? -1 : 1));
    const reappliedOlder = resolveModule.applyOrderSnapshot([{ id: "conv-1", kinds: ["tool"], frags: ["z"], tagHash: "t9", lastSeen: 5 }]);
    const afterOlder = resolveModule.sessionOrderSkeletonOf("conv-1");
    const newer = resolveModule.applyOrderSnapshot([{ id: "conv-1", kinds: ["tool"], frags: ["z"], tagHash: "t9", lastSeen: 30 }]);
    return {
        entries,
        applied,
        snapshot,
        reappliedOlder,
        afterOlder,
        newer,
        afterNewer: resolveModule.sessionOrderSkeletonOf("conv-1"),
    };
})();

process.stdout.write(JSON.stringify({
    configResolution,
    baselineCases,
    bestCases,
    nudgeStamps,
    postRebuildAnchor,
    transientNotes,
    diagnostics,
    selfHealCases,
    selfHealRecovery,
    selfHealProbes,
    headerCases,
    zcodeCases,
    claudeSubagentCases,
    codexTurnCases,
    bodyIdentityCases,
    firstUserFragCases,
    laneTokenCases,
    identityTransforms,
    pckCases,
    resolveScenarios,
    orderSkeleton,
    subagentCases,
    subagentSync,
    gcViews,
    storeDocs,
    gcEligibility,
    gcConfigs,
    gcSweep: await gcSweep,
    affinityPersistence,
    orderPersistence,
}, null, 2) + "\n");

Date.now = realNow;

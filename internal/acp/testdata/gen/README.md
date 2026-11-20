# TypeScript golden-fixture generators

Each `*.mts` file in this directory runs real `kernel/src` code from the
[billion-context](https://github.com/ranxianglei/billion-context) checkout with
`node --import tsx` and prints a JSON fixture to stdout. The Go golden tests in
`internal/acp` decode those fixtures and compare Go output.

Regeneration (from the billion-context checkout, so `tsx` resolves out of
`kernel/node_modules`):

```bash
cd /path/to/billion-context/kernel
KERNEL_SRC=$PWD/src node --import tsx \
  /path/to/relay-aggregator/internal/acp/testdata/gen/<name>.mts \
  > /path/to/relay-aggregator/internal/acp/testdata/<name>.json
```

The pinned upstream version is `acp-kernel` v0.0.200 (`kernel/package.json`).

| generator | fixture | Go golden test |
| --- | --- | --- |
| `sync.mts` | `sync.json` | `sync_golden_test.go` |
| `block_ops.mts` | `block_ops.json` | `block_ops_golden_test.go` |
| `decompress.mts` | `decompress.json` | `decompress_golden_test.go` |
| `search.mts` | `search.json` | `search_golden_test.go` |
| `search_tokenize.mts` | `search_tokenize.json` | `search_tokenize_golden_test.go` |
| `js_json.mts` | `js_json.json` | `js_json_segment_golden_test.go` |
| `segment.mts` | `segment.json` | `js_json_segment_golden_test.go` |
| `hide_consumed.mts` | `hide_consumed.json` | `hide_consumed_golden_test.go` |
| `process_turn.mts` | `process_turn.json` | `compress_golden_test.go` |
| `parse_tools.mts` | `parse_tools.json` | `parse_tools_golden_test.go` |
| `crush.mts` | `crush.json` | `crush_golden_test.go` |
| `absorb.mts` | `absorb.json` | `absorb_golden_test.go` |
| `report.mts` | `report.json` | `report_golden_test.go` |
| `cache_report.mts` | `cache_report.json` | `cache_report_golden_test.go` |
| `rebuild.mts` | `rebuild.json` | `rebuild_golden_test.go` |
| `handoff.mts` | `handoff.json` | `handoff_golden_test.go` |
| `packs.mts` | `packs.json` | `packs_golden_test.go` |
| `rules.mts` | `rules.json` | `rules_golden_test.go` |
| `refold.mts` | `refold.json` | `refold_golden_test.go` |
| `surface_config.mts` | `surface_config.json` | `surface_config_golden_test.go` |
| `wire.mts` | `wire.json` | `wire_golden_test.go`, `wire_codecs_golden_test.go` |
| `preflight.mts` | `preflight.json` | `preflight_golden_test.go` |
| `compress_settings.mts` | `compress_settings.json` | `compress_settings_golden_test.go` |
| `session_layer.mts` | `session_layer.json` | `session_layer_golden_test.go`, `session_identity_golden_test.go` |

Determinism notes:

- `block_ops.mts` overrides `Date.now` so `rewrittenAt` is pinned; the Go test
  calls `RewriteBlockSummaryAt` with the same value.
- `search.mts` limits ranking corpora to Latin text. CJK documents are exercised
  only through the substring algorithm, because multi-word CJK tokenization needs
  `Intl.Segmenter` (a documented parity gap in `internal/acp/doc.go`).
- `search.mts` registers host-style algorithms (`semantic-test`,
  `semantic-mismatch`) to pin the async entry point; the Go test registers the
  same algorithms with `CreateSemanticAlgorithm`.
- `process_turn.mts` overrides `Date.now` so compression block `createdAt` is
  pinned; the Go test passes the same value through `Ports.Now`. It writes its
  fixture directly (the table above still lists the target path).
- `parse_tools.mts` writes directly too; it covers the lenient compress parser,
  the three prompt builders, and output steering.
- `crush.mts`, `absorb.mts`, `rebuild.mts` and `report.mts` count tokens with
  upstream `defaultCountTokens`; `absorb.mts`/`rebuild.mts` pin `Date.now`
  (the Go tests pass the same value through `AbsorbInput.Now` /
  `RebuildPorts.Now`).
- `packs.mts` must run from the repository root with `FIXTURE_CWD` pointing at
  `internal/acp`, because it reads the committed `testdata/packs/` directory
  (relative source paths are part of the expected pack JSON). Its directory
  listing is pinned in sorted order; Node's `readdirSync` order is
  host-dependent while the Go port sorts.
- `cache_report.mts` must run with `TZ=UTC`; the Go test pins `time.Local` to
  UTC while replaying the rendered clock strings.
- `wire.mts` covers all four wire codecs plus identity/message-id,
  demoted-thinking, mirror, compress detection and format detection. Several
  sections carry a `*Text` raw JSON string alongside the decoded value
  (`bodyText`, `viewText`, `callText`, `itemText`): object key insertion
  order and JavaScript number formatting feed hashes and rendered tool-call
  text, so the Go test re-parses those raw bodies with `ParseWireJSON` instead
  of accepting encoding/json's orderless maps. Fixtures are emitted in
  insertion order (not sorted). The generator temporarily sets
  `ACP_REASONING_KEEP=none` for the dropped-reasoning projection; the Go test
  uses `t.Setenv` with the same value. Rebuild/inject/heal/patch cases also
  carry `outputText` (the exact `JSON.stringify` bytes), which the Go byte-parity
  tests compare against `StringifyWireJSON` of the Go output.

Upstream unit tests covering these modules:

```bash
cd /path/to/billion-context/kernel
node --import tsx --test tests/{sync-config,issue5765-retire-rewrite,decompress-report,search,doc-cache,segment,hide-consumed-stub,hide-consumed-mcp}.test.ts
# compression slice
node --import tsx --test tests/{compress,recommend,recommend-merge,recommend-range-integrity,refold,nudge,nudge-text,parse-compress-input,output-steering,compress-tools,issue3236-recommend-apply-consistency,issue684-turn-integrity,tool-pair-integrity,issue2886-recent-pair-integrity,issue4289-failed-compress-fold}.test.ts
# wire codecs + identity/mirror/compress detection
node --import tsx --test tests/{wire-formats,wire-proxy-message-id,wire-demoted-thinking,wire-conversation-signal,wire-bili-message-roundtrip,wire-google,wire-mirror,wire-reasoning-echo,wire-subagent-namespace,wire-tool-result-toolname,compress-detect,cross-protocol-identity,issue3410-wire-passthrough,issue3939-wire-byte-stability,issue3939-wire-unknown-parts-pins,issue4570-system-position-final-wire}.test.ts

# crush/absorb/report/cache-report/rebuild/handoff/packs/rules
node --import tsx --test tests/{crush,absorb,cache-report,handoff,packs,rules,refold,surface-config,status-surface-meta,hide-merge-rebuild,decompress-report,report-accounting,report-tool-accounting,report-truncation}.test.ts
```

Session-layer regeneration (run from the billion-context `kernel` checkout):

```bash
KERNEL_SRC=$PWD/src node --import tsx \
  /path/to/relay-aggregator/internal/acp/testdata/gen/{compress_settings,session_layer}.mts \
  > /path/to/relay-aggregator/internal/acp/testdata/<name>.json
```

`compress_settings.mts` writes to `<name>.json` per invocation, so run the two
generators separately when scripting.

Regeneration commands for the non-default-cwd generators (run from the
billion-context `kernel` checkout so `tsx` resolves):

```bash
KERNEL_SRC=$PWD/src node --import tsx \
  /path/to/relay-aggregator/internal/acp/testdata/gen/{crush,absorb,report,rebuild,handoff,rules,refold,surface_config}.mts \
  > /path/to/relay-aggregator/internal/acp/testdata/<name>.json

KERNEL_SRC=$PWD/src TZ=UTC node --import tsx \
  /path/to/relay-aggregator/internal/acp/testdata/gen/cache_report.mts \
  > /path/to/relay-aggregator/internal/acp/testdata/cache_report.json

FIXTURE_CWD=/path/to/relay-aggregator/internal/acp KERNEL_SRC=$PWD/src \
  node --import tsx /path/to/relay-aggregator/internal/acp/testdata/gen/packs.mts \
  > /path/to/relay-aggregator/internal/acp/testdata/packs.json
```

The two session-layer generators import `../src/*.ts` (the proxy sources), so
they run from the checkout's `kernel/` directory like `preflight.mts` and need
the same local stubs for `undici`, `jsonc-parser`, `node-forge`, `fzstd`, `ws`,
`semver` and `tar`, plus `node_modules/acp-kernel -> ../kernel`. They pin
`Date.now` and set `BILI_CONFIG_FILE` / `BILI_STATE_DIR` to nonexistent paths so
the host config file can never leak into the fixture.

`preflight.mts` covers the PROXY preflight slice (`src/preflight.ts` plus the
`src/external-summary*.ts` modules). It imports the proxy source directly, so it
needs the checkout's runtime deps; when `node_modules` is not installed, create
local stubs for `undici`, `jsonc-parser`, `node-forge`, `fzstd`, `ws`, `semver`
and `tar` (named/default exports only — the preflight import graph never calls
into them) plus a global-fetch shim that strips undici's `dispatcher` option:

```bash
cd /path/to/billion-context/kernel
cat > /tmp/preload-undici-shim.mjs <<'EOF'
const realFetch = globalThis.fetch;
globalThis.fetch = (url, opts = {}) => {
  const { dispatcher, ...rest } = opts ?? {};
  return realFetch(url, rest);
};
EOF
KERNEL_SRC=$PWD/src PROXY_SRC=../src \
  node --import tsx --import /tmp/preload-undici-shim.mjs \
  /path/to/relay-aggregator/internal/acp/testdata/gen/preflight.mts \
  > /path/to/relay-aggregator/internal/acp/testdata/preflight.json
```

The generator pins `BILI_REPLAY_RETRY_BASE_MS=1` (preflight replay backoff) and
zeroes the summary-candidate retry delay through its documented test seam, so
retry fixtures record scheduled delays rather than wall-clock time. `preflight`
scenarios sanitize the nondeterministic block fields (`createdAt`,
`compressCallId`, rewrite markers) and the cache-ledger metadata; requests,
results, state and the deterministic session metadata are compared exactly.

`packs_text.go` (the LEAN_HOW_TO_COMPRESS and lean-surface constants) is
generated from the same upstream `packs.ts` exports; the extraction snippet is
the `node --import tsx -e` block recorded in this file's appendix below.

<details>
<summary>packs_text.go extraction snippet</summary>

```bash
cd <billion-context>/kernel
node --import tsx -e '
import { pathToFileURL } from "node:url";
const m = await import(pathToFileURL(process.env.PWD + "/src/packs.ts").href);
console.log(JSON.stringify({
  leanHowToCompress: m.leanHowToCompress(),
  leanHowToCompressLanguage: m.leanHowToCompress(true),
  timelineRuleLine: m.TIMELINE_RULE_LINE,
  leanHowToCompressTimestamped: m.LEAN_HOW_TO_COMPRESS_TIMESTAMPED,
  leanPack: m.leanPack,
  defaultPack: m.defaultPack,
}, null, 2));
'
```

Then render each value with Go-compatible quoting (JSON with `ensure_ascii=False`)
into `packs_text.go`.
</details>

Upstream preflight/external-summary test files (run from the kernel checkout;
the same node_modules stubs and fetch shim apply):

```bash
cd /path/to/billion-context/kernel
node --import tsx --import /tmp/preload-undici-shim.mjs --test \
  tests/{external-summary,external-summary-settings,external-summary-http,external-summary-runtime,external-summary-batch,external-summary-executor-parallel}.test.ts
```

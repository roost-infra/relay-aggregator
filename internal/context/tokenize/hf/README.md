# HF tokenizer.json counter (`internal/context/tokenize/hf`)

Pure-Go token counting for the **DeepSeek / Qwen / GLM** families, implementing
the HF family counter from `tokenizer-unification-plan.md` §4.2. It parses a
HuggingFace `tokenizer.json` (byte-level BPE), applies its normalizer and
pre-tokenizer, and returns the number of tokens — no cgo, Rust, Python or
network access at runtime.

## Usage

```go
import "github.com/JingxuanC/relay-aggregator/internal/context/tokenize/hf"

tok := hf.New() // embedded DeepSeek/Qwen/GLM files
n, err := tok.Count(ctx, "deepseek-chat", prompt)
if err != nil {
    // ErrUnsupportedModel, ErrTextTooLarge or a load/parse error: fall back
}

tok.Source()     // hf.SourceHF ("hf")
tok.Confidence() // hf.ConfidenceMedium (plan §3 assigns Medium to HF families)
```

* `New()` — embedded model set.
* `NewWithModels(map[string]string)` — per-family `tokenizer.json` path
  overrides for tests/custom deployments. Keys are family names (`deepseek`,
  `qwen`, `glm`) or model prefixes that route to a family (`deepseek-v3`,
  `Qwen3-8B`); unknown keys are ignored. Files are read lazily on first `Count`.
* The zero value is usable and equivalent to `New()` for routing/source, but
  `New()` is recommended.
* `Count` is safe for concurrent use. Tokenizers are parsed lazily per family
  and cached in a per-family mutex slot; a failed parse is retried on the next
  call (so a replaced file can recover).
* `CountText` and `CountModel` are aliases for `Count`. `Source`/`Confidence`
  use the shared `tokenize` types, so `*hf.Tokenizer` satisfies
  `tokenize/registry.FamilyCounter` directly. (`CountModel` also matches
  `tokenize.ModelCounter`.)

### Routing

Case-insensitive prefix matching, per plan §3:

| model prefix | family | embedded file |
|---|---|---|
| `deepseek*` | deepseek | `models/deepseek/tokenizer.json` |
| `qwen*` | qwen | `models/qwen/tokenizer.json` |
| `glm*` | glm | `models/glm/tokenizer.json` |
| anything else | — | `ErrUnsupportedModel` |

Model ids such as `deepseek-ai/DeepSeek-V3`, `Qwen/Qwen3-8B` and `glm-4.6` route
correctly because their prefixes match.

### Count semantics

* Number of encoded BPE tokens for `text`; empty text is `0`.
* **No special tokens are added** (no BOS/EOS), and literal special-token
  strings are encoded as ordinary text. This matches the registry's rule that
  special tokens are not user text; post-processors are intentionally ignored.
* UTF-8 is mapped through the GPT-2 byte-level alphabet, so unknown/non-ASCII
  characters always have a byte-level fallback rather than being dropped. A byte
  missing from a malformed vocab still counts as one token.
* Input larger than `DefaultMaxTextBytes` (8 MiB) returns `ErrTextTooLarge`
  before parsing/encoding, bounding CPU and memory on hostile input.
* A cancelled context returns its error; cancellation is checked before work and
  every 1024 pre-tokens during encoding.
* Errors are designed for fail-open integration: the registry should fall back
  to its calibrated heuristic on any `Count` error.

## Embedded model files

| family | file | bytes | sha256 | upstream revision | license |
|---|---|---:|---|---|---|
| deepseek | `models/deepseek/tokenizer.json` | 7,847,652 | `621ac2e3…b517fb41` | `deepseek-ai/DeepSeek-V3@e815299b0bcbac849fa540c768ef21845365c9eb` | DeepSeek Model License |
| qwen | `models/qwen/tokenizer.json` | 11,422,654 | `aeb13307…492dae4` | `Qwen/Qwen3-8B@b968826d9c46dd6066d109eabc6255188de91218` | Apache-2.0 |
| glm | `models/glm/tokenizer.json` | 19,966,496 | `76ebeac0…6cc664a8c` | `THUDM/GLM-4-9B-0414@645b8482494e31b6b752272bf7f7f273ef0f3caf` | MIT |

Total embedded source JSON: **39,236,802 bytes (~37.4 MiB)**. Full checksums,
download URLs (including the `hf-mirror.com` mirror used because
`huggingface.co` was unreachable from the build host), per-model license files
and update instructions are in [`models/README.md`](models/README.md).

The license texts are redistributed next to each tokenizer:
`models/<family>/LICENSE` (DeepSeek's is `LICENSE-MODEL` from the upstream repo;
Qwen's is Apache-2.0; GLM's is MIT).

## Supported tokenizer.json subset

Implemented:

* `model.type = "BPE"` with `vocab` and `merges` in both HF shapes:
  `["a b", …]` (DeepSeek/Qwen) and `[["a","b"], …]` (GLM).
* `model.ignore_merges` (GLM): a pre-token that is already a vocab token is
  returned as one token without running merges, matching HF.
* Normalizers: `NFC`, `NFD`, `NFKC`, `NFKD`, `Lowercase`, `Replace` (string or
  regex pattern), `Prepend`, `Strip`, `Sequence`, and `null`.
* Pre-tokenizers: `ByteLevel` (including `use_regex`/GPT-2 split),
  `Split` (regex or string pattern, all four behaviors, `invert`) and
  `Sequence`.
* Unicode normalization uses `golang.org/x/text/unicode/norm` (pure Go).
  Lookahead/inline-flag regexes (used by Qwen/GLM/DeepSeek split patterns) use
  `github.com/dlclark/regexp2` (pure Go, already a tiktoken-go dependency) with
  a 5 s match timeout.

Not supported (returns `ErrInvalidTokenizer` rather than an inexact count):
WordPiece/Unigram models, `model.byte_fallback`, byte-level models without a
`ByteLevel` pre-tokenizer, and normalizer/pre-tokenizer component types not
listed above. `post_processor` and `decoder` are ignored by design (no special
tokens). `ByteLevel.add_prefix_space` is applied per segment; none of the
embedded models use it in the pre-tokenizer.

All embedded files were validated against the official Python `tokenizers`
0.22.2 implementation (the same Rust code used by `transformers`) on 713
generated/structured strings plus per-family golden sets; see below.

## Tests

```sh
go test ./internal/context/tokenize/hf/... -count=1
go test ./internal/context/tokenize/hf/... -count=1 -race
```

Coverage:

* `golden_<family>.json` — 18 curated strings per family (English, CJK,
  mixed text, code, JSON, emoji, precomposed/decomposed accents, long repeated
  text) plus three GLM `ignore_merges` cases; counts produced by Python
  `tokenizers==0.22.2` with `add_special_tokens=False`.
* `golden_corpus.json` — 713 generated/structured strings with per-family
  counts (CJK, code, contractions, emoji, combining marks, CRLF, random vocab
  tokens, 0–1000 chars); catches pre-tokenizer/merge regressions.
* Synthetic BPE fixtures (`synthetic_simple.json`, `synthetic_split_nfc.json`)
  with known counts, byte fallback, NFC+Lowercase, Split behaviors, malformed
  JSON, missing file, unknown model, empty input, 8 MiB guard, context
  cancellation, nil/zero-value safety and a 32-goroutine race test.

### Regenerating goldens

From `internal/context/tokenize/hf`:

```sh
python3 - <<'PY'
from tokenizers import Tokenizer
for family, path in [
    ("deepseek", "models/deepseek/tokenizer.json"),
    ("qwen", "models/qwen/tokenizer.json"),
    ("glm", "models/glm/tokenizer.json"),
]:
    t = Tokenizer.from_file(path)
    cases = [...]  # same strings as testdata/golden_<family>.json
    out = [{"text": s, "tokens": len(t.encode(s, add_special_tokens=False).ids)} for s in cases]
    import json; json.dump(out, open(f"testdata/golden_{family}.json", "w"), ensure_ascii=False, indent=2)
PY
```

The corpus was generated the same way over 713 strings.

## Binary size

All three tokenizer files are embedded uncompressed because `go:embed` has no
transparent compression and a runtime decompressor would add complexity on the
hot path. This adds roughly **39.2 MB** to any binary that imports this package
(the plan's 1–7 MB estimate did not hold for Qwen3/GLM-4; GLM alone is ~20 MB
because it ships 318k merges). Mitigations if size becomes a problem:

* build tags per family (`hf_deepseek`, `hf_qwen`, `hf_glm`) to embed a subset;
* gzip the JSON and decompress once at load (shrinks the embedded payload
  substantially at the cost of a decompressor and a different on-disk layout);
* runtime download + cache instead of embedding (loses the offline guarantee).

No decision was made to switch away from the required
`models/<family>/tokenizer.json` + `go:embed` layout.

## Adding or replacing a model

1. Download the upstream `tokenizer.json` (exact URLs are in
   `models/README.md`), verify its sha256, and place it at
   `models/<family>/tokenizer.json` (or pass a path via `NewWithModels`).
2. Rebuild; `go:embed` picks up the file. No code change is needed for an
   existing family.
3. Add/replace the golden files and corpus counts (see above) and run
   `go test -race`.
4. Keep the upstream license text in `models/<family>/LICENSE` and update the
   provenance table in `models/README.md`.

For a **new family**, add an `//go:embed` variable + map entry in `models.go`,
extend `ModelFamily` in `tokenizer.go`, and document it here.

## Attribution

Tokenizer files are redistributed from the public model repositories listed
above under their respective model licenses. This package's Go code is part of
relay-aggregator. `github.com/dlclark/regexp2` (MIT) and
`golang.org/x/text` (BSD-3-Clause) are pure-Go dependencies.

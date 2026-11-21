# Embedded HF tokenizer files — sources, checksums, licenses

These files are embedded with `go:embed` by `internal/context/tokenize/hf` and
are used for billing/context token counts for the DeepSeek, Qwen and GLM
families. They are unmodified upstream `tokenizer.json` files (no trimming).
Downloaded **2026-11-18** from the Hugging Face mirror `hf-mirror.com` because
`huggingface.co` was not reachable from the build host; the canonical
`huggingface.co` URLs are equivalent.

## Provenance

### DeepSeek — `deepseek/tokenizer.json`

| field | value |
|---|---|
| upstream repo | `deepseek-ai/DeepSeek-V3` |
| revision | `e815299b0bcbac849fa540c768ef21845365c9eb` |
| canonical URL | `https://huggingface.co/deepseek-ai/DeepSeek-V3/resolve/e815299b0bcbac849fa540c768ef21845365c9eb/tokenizer.json` |
| mirror URL used | `https://hf-mirror.com/deepseek-ai/DeepSeek-V3/resolve/main/tokenizer.json` |
| bytes | `7,847,652` |
| sha256 | `621ac2e32d0dba658404412318818aaa8ce8cda492e59830109d8da6b517fb41` |
| license | DeepSeek Model License Agreement (see `deepseek/LICENSE`, upstream `LICENSE-MODEL`; upstream code is MIT under `LICENSE-CODE`) |
| notes | `model.type=BPE`, 128,000 vocab, 127,741 merges, no normalizer, Sequence of three Split regexes + ByteLevel, 818 added tokens (not matched during counting) |

DeepSeek-V3.1 (`deepseek-ai/DeepSeek-V3.1@c0781d039fb7a1ba2abc4add0bdc293e92d2b8db`,
7,847,578 bytes) ships essentially the same tokenizer family; V3 was chosen as
the reference file. If routing must distinguish a future incompatible
DeepSeek tokenizer, add a separate family/file rather than silently reusing V3.

### Qwen — `qwen/tokenizer.json`

| field | value |
|---|---|
| upstream repo | `Qwen/Qwen3-8B` |
| revision | `b968826d9c46dd6066d109eabc6255188de91218` |
| canonical URL | `https://huggingface.co/Qwen/Qwen3-8B/resolve/b968826d9c46dd6066d109eabc6255188de91218/tokenizer.json` |
| mirror URL used | `https://hf-mirror.com/Qwen/Qwen3-8B/resolve/main/tokenizer.json` |
| bytes | `11,422,654` |
| sha256 | `aeb13307a71acd8fe81861d94ad54ab689df773318809eed3cbe794b4492dae4` |
| license | Apache-2.0 (see `qwen/LICENSE`) |
| notes | `model.type=BPE`, 151,643 vocab, 151,387 merges, NFC normalizer, Split + ByteLevel, 26 added tokens (not matched) |

The Qwen3-0.6B tokenizer file is byte-identical (same sha256); the 8B repo was
used for the revision pin.

### GLM — `glm/tokenizer.json`

| field | value |
|---|---|
| upstream repo | `THUDM/GLM-4-9B-0414` |
| revision | `645b8482494e31b6b752272bf7f7f273ef0f3caf` |
| canonical URL | `https://huggingface.co/THUDM/GLM-4-9B-0414/resolve/645b8482494e31b6b752272bf7f7f273ef0f3caf/tokenizer.json` |
| mirror URL used | `https://hf-mirror.com/THUDM/GLM-4-9B-0414/resolve/main/tokenizer.json` |
| bytes | `19,966,496` |
| sha256 | `76ebeac0d8bd7879ead7b43c16b44981f277e47225de2bd7de9ae1a6cc664a8c` |
| license | MIT (see `glm/LICENSE`, © 2025 Zhipu AI) |
| notes | `model.type=BPE`, 151,329 vocab, 318,088 merges in `[["a","b"], …]` form, no normalizer, `ignore_merges=true` (whole-vocab-token shortcut implemented), Split + ByteLevel, 14 added tokens (not matched) |

## Directory layout

```
models/
  deepseek/tokenizer.json   embedded DeepSeek tokenizer
  deepseek/LICENSE          upstream LICENSE-MODEL
  qwen/tokenizer.json       embedded Qwen tokenizer
  qwen/LICENSE              upstream Apache-2.0 text
  glm/tokenizer.json        embedded GLM tokenizer
  glm/LICENSE               upstream MIT text
  README.md                 this file
```

## Verify a file

```sh
cd internal/context/tokenize/hf/models
shasum -a 256 */tokenizer.json
# expected:
# 621ac2e32d0dba658404412318818aaa8ce8cda492e59830109d8da6b517fb41  deepseek/tokenizer.json
# aeb13307a71acd8fe81861d94ad54ab689df773318809eed3cbe794b4492dae4  qwen/tokenizer.json
# 76ebeac0d8bd7879ead7b43c16b44981f277e47225de2bd7de9ae1a6cc664a8c  glm/tokenizer.json
```

Optional sanity check with the official implementation:

```sh
python3 - <<'PY'
from tokenizers import Tokenizer
for path in ["deepseek/tokenizer.json", "qwen/tokenizer.json", "glm/tokenizer.json"]:
    t = Tokenizer.from_file(path)
    print(path, len(t.encode("hello world", add_special_tokens=False).ids))
PY
# deepseek 2, qwen 2, glm 2
```

## Re-download / update

```sh
# DeepSeek
curl -L --fail -o deepseek/tokenizer.json \
  https://huggingface.co/deepseek-ai/DeepSeek-V3/resolve/main/tokenizer.json
# Qwen
curl -L --fail -o qwen/tokenizer.json \
  https://huggingface.co/Qwen/Qwen3-8B/resolve/main/tokenizer.json
# GLM
curl -L --fail -o glm/tokenizer.json \
  https://huggingface.co/THUDM/GLM-4-9B-0414/resolve/main/tokenizer.json
```

(On hosts where `huggingface.co` is unreachable, replace the host with
`hf-mirror.com`; the files are served from the same repository snapshots.)

After replacing a file:

1. Update the revision/sha256/bytes table above.
2. Drop the corresponding upstream `LICENSE` file next to it if the license
   changed.
3. Regenerate `testdata/golden_<family>.json` and `testdata/golden_corpus.json`
   with Python `tokenizers` (see the package README) and run
   `go test ./internal/context/tokenize/hf/... -race`.
4. Note that a tokenizer revision change can invalidate billing calibration;
   the registry's confidence/fallback policy (Medium for HF) is the guard.

## License and attribution notes

The tokenizer JSON files are model artifacts redistributed under their
upstream model licenses:

* **DeepSeek-V3**: DeepSeek License Agreement (model), MIT (code). The license
  text is included as `deepseek/LICENSE` (`LICENSE-MODEL` upstream). Review the
  agreement before redistributing model artifacts beyond this internal use.
* **Qwen3-8B**: Apache License 2.0; full text in `qwen/LICENSE`.
* **GLM-4-9B-0414**: MIT; full text in `glm/LICENSE`.

The Go implementation in the parent directory is original code; its only
third-party runtime dependencies are `github.com/dlclark/regexp2` (MIT) and
`golang.org/x/text` (BSD-3-Clause).

package hf

import _ "embed"

// The embedded production tokenizers. Sources, revision hashes, checksums and
// licenses are documented in models/README.md. Keeping the files under
// models/<family>/tokenizer.json is deliberate: replacing a file is a drop-in
// operation and the go:embed directive needs no code change.
//
//go:embed models/deepseek/tokenizer.json
var embeddedDeepSeek []byte

//go:embed models/qwen/tokenizer.json
var embeddedQwen []byte

//go:embed models/glm/tokenizer.json
var embeddedGLM []byte

// embeddedModels maps a routing family to its embedded tokenizer.json bytes.
var embeddedModels = map[string][]byte{
	FamilyDeepSeek: embeddedDeepSeek,
	FamilyQwen:     embeddedQwen,
	FamilyGLM:      embeddedGLM,
}

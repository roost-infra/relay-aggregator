package acp

// This file ports only the pipeline surface that kernel/src/ccr.ts imports:
// PipelineContext, PipelineNode and the NodeIO shape. The full pipeline module
// (makeIO/runPipeline and every other node) is out of this slice.
//
// NodeIO.messages/state are values upstream and the nodes return new objects;
// Go uses pointers to *CompressionState and map[string]any for NodeEffects so
// ccrStoreNode can spread effects exactly like the TypeScript object spread.
// Effects["ccr"] holds a *CcrEffect (the NodeIO.effects.ccr key upstream).

// PipelineContext mirrors PipelineContext in kernel/src/pipeline.ts, limited to
// the fields CCR reads. TokenCountSource is "usage", "estimate", or "" for
// unset.
type PipelineContext struct {
	Config           *Config
	TokenCount       int
	TokenCountSource string
	CountTokens      TokenCountFn
	ContentStore     *MessageContentStore
}

// NodeIO mirrors NodeIO.
type NodeIO struct {
	Messages []CoreMessage
	State    *CompressionState
	Effects  map[string]any
}

// PipelineNode mirrors PipelineNode.
type PipelineNode struct {
	Name    string
	Run     func(io *NodeIO, ctx *PipelineContext) *NodeIO
	Enabled func(io *NodeIO, ctx *PipelineContext) bool
}

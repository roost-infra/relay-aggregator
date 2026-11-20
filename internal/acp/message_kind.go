package acp

// IsToolMessage is the single "tool message" definition for all accounting
// surfaces (status report, compressible ranges, context breakdown), from
// kernel/src/message-kind.ts.
//
// A message is a tool message when it is a tool call OR its result — never by
// toolName presence: wire converters only set toolName on the call side, so a
// toolName-based check silently classifies every tool-result as text (#390).
func IsToolMessage(message CoreMessage) bool {
	return message.ContentType == ContentTypeToolCall || message.ContentType == ContentTypeToolResult
}

package core

import "strings"

func refTag(ref string) string { return "[ref=" + ref + "]" }

// stripOwnRefTag removes a leading ref tag that belongs to the message's own
// ref, making renderRefs idempotent. Foreign tags are content and are kept.
func stripOwnRefTag(text, ref string) string {
	if !strings.HasPrefix(text, "[ref=") {
		return text
	}
	end := strings.IndexByte(text, ']')
	if end < 0 {
		return text
	}
	inside := text[len("[ref="):end]
	if NormalizeRef(inside) != ref {
		return text
	}
	rest := text[end+1:]
	rest = strings.TrimPrefix(rest, "\n")
	rest = strings.TrimPrefix(rest, " ")
	return rest
}

// renderRefs adds [ref=mNNNNN] to every non-assistant visible message.
// Assistant messages are intentionally left untagged so the model does not
// echo a citation it would then treat as its own output.
func renderRefs(messages []Message, state State) []Message {
	out := make([]Message, len(messages))
	for i := range messages {
		m := messages[i]
		out[i] = m
		if isRenderedSummary(m) {
			continue
		}
		ref := refForMessage(m, state)
		if ref == "" {
			continue
		}
		out[i].Ref = ref
		if strings.EqualFold(m.Role, "assistant") {
			continue
		}
		text := stripOwnRefTag(m.Text, ref)
		if text == "" {
			out[i].Text = refTag(ref)
			continue
		}
		out[i].Text = refTag(ref) + " " + text
	}
	return out
}

// stripAllRefTags removes leading core ref tags regardless of owner. It is
// used by the emergency fold when it needs clean snippets.
func stripAllRefTags(text string) string {
	for strings.HasPrefix(text, "[ref=") {
		end := strings.IndexByte(text, ']')
		if end < 0 {
			return text
		}
		text = text[end+1:]
		text = strings.TrimPrefix(text, "\n")
		text = strings.TrimPrefix(text, " ")
	}
	return text
}

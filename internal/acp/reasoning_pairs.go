package acp

// AdjustBoundariesForReasoningPairs mirrors adjustBoundariesForReasoningPairs:
// pull the orphan half of an adjacency-paired reasoning run / assistant burst
// into the range. Only message-boundary ranges are adjusted upstream; callers
// handle block boundaries.
func AdjustBoundariesForReasoningPairs(startIndex, endIndex int, messages []CoreMessage) (int, int) {
	if startIndex > endIndex {
		return startIndex, endIndex
	}
	newStartIndex := startIndex
	newEndIndex := endIndex

	for i := startIndex; i <= endIndex && i < len(messages); i++ {
		message := messages[i]

		if message.ContentType == ContentTypeReasoning {
			j := i
			for j+1 < len(messages) && messages[j+1].ContentType == ContentTypeReasoning {
				j++
			}
			if j+1 < len(messages) {
				companion := messages[j+1]
				if companion.Role == RoleAssistant &&
					(companion.ContentType == ContentTypeText || companion.ContentType == ContentTypeToolCall) {
					e := j + 1
					for e+1 < len(messages) &&
						messages[e+1].Role == RoleAssistant &&
						(messages[e+1].ContentType == ContentTypeText || messages[e+1].ContentType == ContentTypeToolCall) {
						e++
					}
					if e > newEndIndex {
						newEndIndex = e
					}
				}
			}
		}

		if message.Role == RoleAssistant &&
			(message.ContentType == ContentTypeText || message.ContentType == ContentTypeToolCall) {
			k := i - 1
			for k >= 0 && messages[k].ContentType == ContentTypeReasoning {
				k--
			}
			runStart := k + 1
			if runStart < i && runStart >= 0 &&
				messages[runStart].ContentType == ContentTypeReasoning &&
				runStart < newStartIndex {
				newStartIndex = runStart
			}
		}
	}

	return newStartIndex, newEndIndex
}

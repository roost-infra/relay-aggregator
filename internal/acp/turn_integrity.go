package acp

// This file ports kernel/src/turn-integrity.ts: atomic turn grouping and the
// fold-integrity gate (#684).

func isAssistantAct(message CoreMessage) bool {
	return message.Role == RoleAssistant &&
		(message.ContentType == ContentTypeText || message.ContentType == ContentTypeToolCall)
}

// ComputeTurnGroups mirrors computeTurnGroups: disjoint member-id arrays for
// reasoning runs + their assistant burst + paired tool results.
func ComputeTurnGroups(messages []CoreMessage) [][]string {
	resultIDByCallID := make(map[string]string)
	for _, message := range messages {
		if message.ContentType == ContentTypeToolResult && message.ToolCallID != nil && message.ID != "" {
			if _, exists := resultIDByCallID[*message.ToolCallID]; !exists {
				resultIDByCallID[*message.ToolCallID] = message.ID
			}
		}
	}

	grouped := make(map[string]struct{})
	groups := make([][]string, 0)
	for i := 0; i < len(messages); i++ {
		message := messages[i]
		if message.ID == "" {
			continue
		}
		if _, exists := grouped[message.ID]; exists {
			continue
		}
		if message.ContentType != ContentTypeReasoning && !isAssistantAct(message) {
			continue
		}

		reasoningStart := i
		if message.ContentType == ContentTypeReasoning {
			for reasoningStart > 0 && messages[reasoningStart-1].ContentType == ContentTypeReasoning {
				reasoningStart--
			}
		} else {
			s := i
			for s > 0 && isAssistantAct(messages[s-1]) {
				s--
			}
			reasoningStart = s
			for reasoningStart > 0 && messages[reasoningStart-1].ContentType == ContentTypeReasoning {
				reasoningStart--
			}
		}
		burstStart := reasoningStart
		for burstStart < len(messages) && messages[burstStart].ContentType == ContentTypeReasoning {
			burstStart++
		}
		if burstStart >= len(messages) || !isAssistantAct(messages[burstStart]) {
			// Orphan reasoning run (no companion burst): no pairing constraint.
			continue
		}
		burstEnd := burstStart
		for burstEnd+1 < len(messages) && isAssistantAct(messages[burstEnd+1]) {
			burstEnd++
		}

		members := make(map[string]struct{})
		order := make([]string, 0, burstEnd-reasoningStart+1)
		addMember := func(id string) {
			if id == "" {
				return
			}
			if _, exists := members[id]; exists {
				return
			}
			members[id] = struct{}{}
			order = append(order, id)
		}
		for k := reasoningStart; k <= burstEnd; k++ {
			m := messages[k]
			if m.ID == "" {
				continue
			}
			addMember(m.ID)
			if m.Role == RoleAssistant && m.ContentType == ContentTypeToolCall && m.ToolCallID != nil {
				addMember(resultIDByCallID[*m.ToolCallID])
			}
		}
		for _, id := range order {
			grouped[id] = struct{}{}
		}
		groups = append(groups, order)
	}
	return groups
}

// IntegrityWithdrawals mirrors the IntegrityWithdrawals interface.
type IntegrityWithdrawals struct {
	Withdrawn      *orderedSet
	SplitTurnCount int
	SplitPairCount int
}

// IntegrityPre mirrors the IntegrityPre interface (#5337 option A).
type IntegrityPre struct {
	ReasoningIDs    map[string]struct{}
	CallIDs         map[string]struct{}
	CallMessages    []CoreMessage
	CallIDByMessage map[string]string
	ResultIDByCall  map[string]string
	Groups          [][]string
}

// BuildIntegrityPre mirrors buildIntegrityPre: the one-pass per-message inputs
// of ComputeIntegrityWithdrawals.
func BuildIntegrityPre(messages []CoreMessage) *IntegrityPre {
	pre := &IntegrityPre{
		ReasoningIDs:    make(map[string]struct{}),
		CallIDs:         make(map[string]struct{}),
		CallMessages:    make([]CoreMessage, 0),
		CallIDByMessage: make(map[string]string),
		ResultIDByCall:  make(map[string]string),
	}
	for _, m := range messages {
		if m.ID == "" {
			continue
		}
		if m.ContentType == ContentTypeReasoning {
			pre.ReasoningIDs[m.ID] = struct{}{}
		}
		if m.Role == RoleAssistant && m.ContentType == ContentTypeToolCall {
			pre.CallIDs[m.ID] = struct{}{}
			pre.CallMessages = append(pre.CallMessages, m)
			if m.ToolCallID != nil {
				pre.CallIDByMessage[m.ID] = *m.ToolCallID
			}
		}
		if m.ContentType == ContentTypeToolResult && m.ToolCallID != nil {
			if _, exists := pre.ResultIDByCall[*m.ToolCallID]; !exists {
				pre.ResultIDByCall[*m.ToolCallID] = m.ID
			}
		}
	}
	pre.Groups = ComputeTurnGroups(messages)
	return pre
}

// ComputeIntegrityWithdrawals mirrors computeIntegrityWithdrawals. pre may be
// nil (build inline); invisibleIDs may be nil (legacy visible model).
func ComputeIntegrityWithdrawals(messages []CoreMessage, foldedIDs map[string]struct{}, pre *IntegrityPre, invisibleIDs map[string]struct{}) IntegrityWithdrawals {
	remaining := make(map[string]struct{}, len(foldedIDs))
	for id := range foldedIDs {
		remaining[id] = struct{}{}
	}
	withdrawn := newOrderedSet()
	handledTurns := make(map[int]struct{})
	handledPairs := make(map[string]struct{})

	if pre == nil {
		pre = BuildIntegrityPre(messages)
	}
	for {
		changed := false
		for g, group := range pre.Groups {
			if _, handled := handledTurns[g]; handled {
				continue
			}
			foldHasReasoning := false
			for _, id := range group {
				if _, folded := remaining[id]; folded {
					if _, reasoning := pre.ReasoningIDs[id]; reasoning {
						foldHasReasoning = true
						break
					}
				}
			}
			if !foldHasReasoning {
				continue
			}
			keptHasCall := false
			for _, id := range group {
				if _, folded := remaining[id]; folded {
					continue
				}
				if _, isCall := pre.CallIDs[id]; !isCall {
					continue
				}
				if _, invisible := invisibleIDs[id]; invisible {
					continue
				}
				keptHasCall = true
				break
			}
			if !keptHasCall {
				continue
			}
			handledTurns[g] = struct{}{}
			for _, id := range group {
				delete(remaining, id)
				withdrawn.Add(id)
			}
			changed = true
		}

		for _, m := range pre.CallMessages {
			callID, ok := pre.CallIDByMessage[m.ID]
			if !ok {
				continue
			}
			if _, handled := handledPairs[callID]; handled {
				continue
			}
			resultID, ok := pre.ResultIDByCall[callID]
			if !ok {
				continue
			}
			_, callFolded := remaining[m.ID]
			_, resultFolded := remaining[resultID]
			if callFolded == resultFolded {
				continue
			}
			handledPairs[callID] = struct{}{}
			delete(remaining, m.ID)
			delete(remaining, resultID)
			withdrawn.Add(m.ID)
			withdrawn.Add(resultID)
			changed = true
		}

		if !changed {
			break
		}
	}

	return IntegrityWithdrawals{
		Withdrawn:      withdrawn,
		SplitTurnCount: len(handledTurns),
		SplitPairCount: len(handledPairs),
	}
}

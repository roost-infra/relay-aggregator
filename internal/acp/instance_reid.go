package acp

import (
	"regexp"
	"strconv"
)

// This file ports kernel/src/instance-reid.ts: re-mint live messages whose id
// collides with an already-folded copy of the same content (#1476/#462).

var contentHashRootPattern = regexp.MustCompile(`^h_([0-9a-f]{16})(?:_\d+)?(?:#.*)?$`)

func clusterRoot(id string) (string, bool) {
	match := contentHashRootPattern.FindStringSubmatch(id)
	if match == nil {
		return "", false
	}
	return "h_" + match[1], true
}

// RemintCoveredLiveIDs mirrors remintCoveredLiveIds.
func RemintCoveredLiveIDs(messages []CoreMessage, state *CompressionState) []CoreMessage {
	coveredBases := make(map[string]struct{})
	for id := range CoveredMessageIDs(state) {
		coveredBases[BaseIDOf(id)] = struct{}{}
	}
	inactiveBases := make(map[string]struct{})
	for _, block := range state.Blocks {
		if block.Active {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			inactiveBases[BaseIDOf(id)] = struct{}{}
		}
	}
	if len(coveredBases) == 0 && len(inactiveBases) == 0 {
		return messages
	}
	if state.LastPassIDs == nil {
		return messages
	}
	prior := make(map[string]struct{}, len(state.LastPassIDs))
	for _, id := range state.LastPassIDs {
		prior[id] = struct{}{}
	}

	type indexList []int
	groups := make(map[string]indexList)
	rootOrder := make([]string, 0)
	for i, message := range messages {
		root, ok := clusterRoot(message.ID)
		if !ok {
			continue
		}
		if _, exists := groups[root]; !exists {
			rootOrder = append(rootOrder, root)
		}
		groups[root] = append(groups[root], i)
	}

	next := make([]CoreMessage, len(messages))
	copy(next, messages)
	changed := false
	for _, root := range rootOrder {
		idxs := groups[root]
		conflict := false
		for _, i := range idxs {
			base := BaseIDOf(messages[i].ID)
			if _, ok := coveredBases[base]; ok {
				conflict = true
				break
			}
			if _, ok := inactiveBases[base]; ok {
				conflict = true
				break
			}
		}
		if !conflict {
			continue
		}
		rootContinues := false
		for _, i := range idxs {
			if _, ok := prior[messages[i].ID]; ok {
				rootContinues = true
				break
			}
		}
		liveIDs := make(map[string]struct{}, len(idxs))
		for _, i := range idxs {
			liveIDs[BaseIDOf(messages[i].ID)] = struct{}{}
		}
		k := 1
		for _, i := range idxs {
			id := messages[i].ID
			base := BaseIDOf(id)
			_, exactCovered := coveredBases[base]
			_, exactCoveredInactive := inactiveBases[base]
			if _, ok := prior[id]; ok {
				continue
			}
			if !exactCovered && !(exactCoveredInactive && rootContinues) {
				continue
			}
			for {
				candidate := root + "_" + strconv.Itoa(k)
				_, covered := coveredBases[candidate]
				_, inactive := inactiveBases[candidate]
				_, live := liveIDs[candidate]
				_, inPrior := prior[candidate]
				if !covered && !inactive && !live && !inPrior {
					break
				}
				k++
			}
			hash := -1
			for pos := 0; pos < len(id); pos++ {
				if id[pos] == '#' {
					hash = pos
					break
				}
			}
			tail := ""
			if hash > 0 {
				tail = id[hash:]
			}
			minted := root + "_" + strconv.Itoa(k) + tail
			liveIDs[BaseIDOf(minted)] = struct{}{}
			next[i] = messages[i]
			next[i].ID = minted
			k++
			changed = true
		}
	}
	if !changed {
		return messages
	}
	return next
}

package core

// Fold-state reconciliation (billion-context src/fold-reconcile.ts, #1921).
//
// The kernel identifies a message by the hash of its content. That identity is
// exact-match only: when a client re-serializes unchanged history (agent
// restart/resume, tool_result re-encoding, whitespace churn, an id re-mint
// across builds) every churned message's key changes, the fold's covered ids
// stop matching, and the ORIGINALS silently re-enter the wire unfolded while the
// summaries stay — the #1908 death spiral.
//
// This pass repairs that on every resent history:
//
//  1. anchor the old and new pass on exact-id prefix/suffix runs,
//  2. match each MISSING covered id against an inbound candidate via
//     a) positional identity (order-carried, fingerprint-gated), or
//     b) its protocol-stable tool-call id,
//     c) its no-toolCallId twin (a host that rewrote the authoritative id),
//     d) its normalized identity (NFC + whitespace-collapsed text equality,
//        k-th occurrence to k-th occurrence inside the churn region),
//     e) its assistant-turn key (a reasoning+text pair vs one merged core),
//     f) simhash + word-bag corroboration inside a positional gap, or
//     g) an order bracket between verified positional claims,
//  3. in repair mode rewrites the fold blocks' effective/direct ids old→new (and
//     the transcript rows that carry them), so syncBlocks/prune see the churned
//     messages as covered again.
//
// Anything that does not match (real edits, deletions, new content) stays
// unmatched and honestly re-enters the wire unfolded. Matching is deliberately
// conservative: a claim requires a protocol-unique tool id, full normalized-text
// equality, or verified positional evidence — never fuzzy similarity.
//
// The pass also produces the coverage evidence the drift verdicts need (per
// block present/reclaimed/total + zombie streak), reaps blocks whose substrate
// has demonstrably been destroyed, and detects the two client-side compaction
// shapes:
//
//   - announced/landed native compaction: the resent history carries the
//     checkpoint framing and a majority of covered ids is gone → mark the
//     boundary and rebase;
//   - silent rewrite: the pre-turn ref-map overlap collapses with no framing
//     (and no reconciliation explanation) → mark a compaction boundary so the
//     post-turn archive step prunes the dead lineage.

import (
	"sort"
	"strings"
)

// ReconcileMode selects what the reconciliation pass may do.
type ReconcileMode string

const (
	// ReconcileOff disables the pass (pre-#1921 behavior).
	ReconcileOff ReconcileMode = "off"
	// ReconcileWarn computes and records the outcome but never rewrites ids.
	ReconcileWarn ReconcileMode = "warn"
	// ReconcileRepair rewrites block/transcript ids (the default).
	ReconcileRepair ReconcileMode = "repair"
)

// ResolveReconcileMode maps a configured value onto a mode, defaulting to
// repair (billion-context resolveFoldReconcileMode).
func ResolveReconcileMode(configured string) ReconcileMode {
	switch ReconcileMode(strings.ToLower(strings.TrimSpace(configured))) {
	case ReconcileOff:
		return ReconcileOff
	case ReconcileWarn:
		return ReconcileWarn
	case ReconcileRepair:
		return ReconcileRepair
	default:
		return ReconcileRepair
	}
}

// ReconcileKind classifies one reconciliation pass.
type ReconcileKind string

const (
	ReconcileKindOff              ReconcileKind = "off"
	ReconcileKindNoop             ReconcileKind = "noop"
	ReconcileKindResend           ReconcileKind = "resend"
	ReconcileKindReanchored       ReconcileKind = "reanchored"
	ReconcileKindUnmatched        ReconcileKind = "unmatched"
	ReconcileKindNativeCompaction ReconcileKind = "native-compaction"
)

// ReconcileResult is the outcome of one reconciliation pass
// (billion-context FoldReconcileResult).
type ReconcileResult struct {
	Kind ReconcileKind
	// Expected is the fold's real-history coverage when the pass started;
	// Matched counts covered ids present verbatim; Missing counts
	// present-or-reclaimed plus truly absent.
	Expected  int
	Matched   int
	Missing   int
	Claims    int
	Unmatched int
	// Claim channels, in evidence order.
	ByPos   int
	ByTool  int
	ByTwin  int
	ByNorm  int
	ByTurn  int
	BySim   int
	ByOrder int
	ByShape int
	// IDRewriteSuspects counts unmatched ids whose normalized content has an
	// inbound twin under a different authoritative tool-call id (detection
	// only — never repaired; billion-context #2396).
	IDRewriteSuspects int
	Resyncs           int
	// Reaped counts fold blocks removed as destroyed substrate.
	Reaped int
	// Rewrite is this pass's silent-rewrite verdict.
	Rewrite RewriteDetection
	// EpochConfirmPending reports that folding is paused for the session until
	// the histories realign (billion-context #3641).
	EpochConfirmPending bool
}

// Ported thresholds (billion-context fold-reconcile.ts / session.ts).
const (
	rewriteMinKnownRefs           = 20
	rewriteMaxKnownRatio          = 0.5
	rewriteMinIncomingTotal       = 10
	sideRequestMaxMsgs            = 10
	foldDriftEscalatePasses       = 3
	foldDriftEscalateMinUnmatched = 10
	minResyncRun                  = 3
	maxResyncGaps                 = 8
	gapSimhashMaxHamming          = 8
	shapeMassMin                  = 4
	maxAnchors                    = 2048
	maxOrder                      = 4096
	localCompactionMinMissing     = 8
	orphanThreshold               = 3
)

// anchorEvidence is the per-covered-id evidence recorded from the last pass in
// which the id was seen (billion-context FoldAnchor). Here it is derived from
// the persisted transcript rows, which are the canonical copy of exactly those
// message bytes — no separate anchor map has to be persisted.
type anchorEvidence struct {
	key         string
	role        string
	contentType string
	toolCallID  string
	bytes       int
	norm        string
	normNoTool  string
	fingerprint string
	simhash     string
	wordBag     uint64
	hasText     bool
	turn        turnKey
}

// anchorFrom ports anchorFrom: the identity evidence of one message.
func anchorFrom(message Message, turn *turnKey) anchorEvidence {
	anchor := anchorEvidence{
		key:         messageKey(message),
		role:        strings.ToLower(message.Role),
		contentType: strings.ToLower(message.ContentType),
		toolCallID:  message.ToolCallID,
		bytes:       len(message.Text),
		norm:        NormalizedIdentity(message),
		fingerprint: positionalFingerprint(message),
	}
	if message.ToolCallID != "" {
		anchor.normNoTool = NormalizedIdentityNoToolCallID(message)
	}
	if message.Text != "" && !strings.EqualFold(message.ContentType, "reasoning") {
		canonical := CanonicalTextOf(message.Text)
		anchor.simhash = SimhashHex(canonical)
		anchor.wordBag = WordBagDigest(canonical)
		anchor.hasText = true
	}
	if turn != nil {
		anchor.turn = *turn
	}
	return anchor
}

// coverageAnchors builds the evidence map for every covered id whose bytes are
// still in the transcript.
func coverageAnchors(state State, covered []string) map[string]anchorEvidence {
	anchors := make(map[string]anchorEvidence, len(covered))
	if state.Transcript == nil || len(state.Transcript.Messages) == 0 {
		return anchors
	}
	rows := state.Transcript.Messages
	byKey := make(map[string]int, len(rows))
	for i := range rows {
		byKey[transcriptRowKey(rows[i])] = i
	}
	var turns map[string]turnKey
	for _, id := range covered {
		idx, ok := byKey[id]
		if !ok {
			continue
		}
		if turns == nil {
			turns = turnContexts(rows)
		}
		message := rows[idx]
		var turn *turnKey
		if evidence, ok := turns[id]; ok {
			copied := evidence
			turn = &copied
		}
		anchors[id] = anchorFrom(message, turn)
	}
	return anchors
}

// positionCopy is the positional identity copy (billion-context foldPositions).
type positionCopy struct {
	ids   []string
	canon []string
}

// evidence turns the copy into the id→fingerprint lookup.
func (p *positionCopy) evidence() map[string]string {
	out := make(map[string]string, len(p.ids))
	for i := 0; i < len(p.ids) && i < len(p.canon); i++ {
		out[p.ids[i]] = p.canon[i]
	}
	return out
}

// reconcilePlan is the pure output of planReconciliation.
type reconcilePlan struct {
	claims            map[string][]string
	byPos             int
	byTool            int
	byTwin            int
	byNorm            int
	byTurn            int
	bySim             int
	byOrder           int
	byShape           int
	resyncs           int
	unmatched         []string
	absentEverywhere  []string
	nearDupResidual   []string
	idRewriteSuspects int
	newOrder          []string
	nextCanon         []string
}

// reconcileCandidate is one inbound message inside the churn region.
type reconcileCandidate struct {
	id      string
	message Message
	pos     int
	norm    string
	hasNorm bool
}

// planReconciliation is the ported claim ladder. It is pure and deterministic.
func planReconciliation(
	oldOrder []string,
	anchors map[string]anchorEvidence,
	messages []Message,
	covered map[string]bool,
	positions *positionCopy,
	expectedAbsent map[string]bool,
) reconcilePlan {
	plan := reconcilePlan{claims: make(map[string][]string)}

	// The positional copy's old side is only valid when its ids align 1:1 with
	// the order backbone; otherwise Pass 0 is disabled rather than misaligned.
	canonByID := make(map[string]string)
	var stored []string
	if positions != nil {
		canonByID = positions.evidence()
		if len(positions.ids) == len(oldOrder) && len(positions.canon) == len(oldOrder) {
			aligned := true
			for i := range positions.ids {
				if positions.ids[i] != oldOrder[i] {
					aligned = false
					break
				}
			}
			if aligned {
				stored = positions.canon
			}
		}
	}

	newOrder := make([]string, 0, len(messages))
	canon := make([]string, 0, len(messages))
	byID := make(map[string]Message, len(messages))
	for _, message := range messages {
		key := messageKey(message)
		if key == "" {
			continue
		}
		newOrder = append(newOrder, key)
		byID[key] = message
		if prior, ok := canonByID[key]; ok {
			canon = append(canon, prior)
			continue
		}
		canon = append(canon, positionalFingerprint(message))
	}
	plan.newOrder = newOrder
	plan.nextCanon = canon

	missing := make([]string, 0)
	missingSet := make(map[string]bool)
	for _, id := range keysOfSet(covered) {
		if _, present := byID[id]; present {
			continue
		}
		if expectedAbsent[id] {
			continue
		}
		missing = append(missing, id)
		missingSet[id] = true
	}
	if len(missing) == 0 {
		return plan
	}

	// Anchor the neighborhoods: the longest exact-id run from the head and from
	// the tail. Churn is local in practice; appended turns simply fail suffix
	// matching at their first element.
	prefix := 0
	for prefix < len(oldOrder) && prefix < len(newOrder) && oldOrder[prefix] == newOrder[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldOrder)-prefix && suffix < len(newOrder)-prefix &&
		oldOrder[len(oldOrder)-1-suffix] == newOrder[len(newOrder)-1-suffix] {
		suffix++
	}

	candidates := make([]reconcileCandidate, 0)
	for i := prefix; i < len(newOrder)-suffix; i++ {
		id := newOrder[i]
		if covered[id] {
			continue
		}
		message, ok := byID[id]
		if !ok {
			continue
		}
		candidates = append(candidates, reconcileCandidate{id: id, message: message, pos: i})
	}
	claimedCandidates := make(map[string]bool)

	missingMiddle := make([]string, 0)
	for i := prefix; i < len(oldOrder)-suffix; i++ {
		id := oldOrder[i]
		if missingSet[id] {
			missingMiddle = append(missingMiddle, id)
		}
	}

	type gapPair struct {
		oldIdx int
		oldID  string
		newID  string
	}
	gapPairs := make([]gapPair, 0)
	minClaimed := int(^uint(0) >> 1)
	maxClaimed := -1
	recordGap := func(oldIdx int, oldID, newID string) {
		if oldID == newID || !missingSet[oldID] || covered[newID] || claimedCandidates[newID] {
			return
		}
		gapPairs = append(gapPairs, gapPair{oldIdx: oldIdx, oldID: oldID, newID: newID})
	}

	// Pass 0 — positional identity (order-centric). Scan head-aligned from the
	// exact-prefix run and tail-aligned from the exact-suffix run; claim a
	// missing covered id onto the inbound id at the SAME index only while the
	// canonical fingerprints agree. An order break is a GAP, not a wall: each
	// scan resyncs at the next run of minResyncRun consecutive agreements and
	// keeps claiming verified spans.
	if stored != nil {
		head := len(oldOrder)
		if len(newOrder) < head {
			head = len(newOrder)
		}
		head -= suffix
		gaps := 0
		for i := prefix; i < head; {
			if canon[i] != stored[i] {
				recordGap(i, oldOrder[i], newOrder[i])
				resync := -1
				for k := i + 1; k+minResyncRun <= head; k++ {
					if canon[k] == stored[k] && canon[k+1] == stored[k+1] && canon[k+2] == stored[k+2] {
						resync = k
						break
					}
				}
				gaps++
				if resync == -1 || gaps > maxResyncGaps {
					break
				}
				plan.resyncs++
				i = resync
				continue
			}
			oldID := oldOrder[i]
			newID := newOrder[i]
			if oldID != newID && missingSet[oldID] && !covered[newID] && !claimedCandidates[newID] {
				plan.claims[oldID] = []string{newID}
				claimedCandidates[newID] = true
				plan.byPos++
				if i < minClaimed {
					minClaimed = i
				}
				if i > maxClaimed {
					maxClaimed = i
				}
			}
			i++
		}
		tail := len(oldOrder)
		if len(newOrder) < tail {
			tail = len(newOrder)
		}
		tail -= prefix
		gaps = 0
		for j := 1; j <= tail; {
			iOld := len(oldOrder) - j
			iNew := len(newOrder) - j
			if stored[iOld] != canon[iNew] {
				recordGap(iOld, oldOrder[iOld], newOrder[iNew])
				resync := -1
				for k := j + 1; k+minResyncRun-1 <= tail; k++ {
					ok := true
					for u := 0; u < minResyncRun; u++ {
						if stored[len(oldOrder)-(k+u)] != canon[len(newOrder)-(k+u)] {
							ok = false
							break
						}
					}
					if ok {
						resync = k
						break
					}
				}
				gaps++
				if resync == -1 || gaps > maxResyncGaps {
					break
				}
				plan.resyncs++
				j = resync
				continue
			}
			oldID := oldOrder[iOld]
			newID := newOrder[iNew]
			_, already := plan.claims[oldID]
			if oldID != newID && missingSet[oldID] && !covered[newID] &&
				!claimedCandidates[newID] && !already {
				plan.claims[oldID] = []string{newID}
				claimedCandidates[newID] = true
				plan.byPos++
				if iOld < minClaimed {
					minClaimed = iOld
				}
				if iOld > maxClaimed {
					maxClaimed = iOld
				}
			}
			j++
		}
	}

	// Pass 1 — tool anchors. tool_use.id / tool_call_id are protocol-unique per
	// conversation and survive re-serialization verbatim, so a unique unclaimed
	// candidate with the same tool id and role is the same message with
	// rewritten bytes.
	if len(missingMiddle) > 0 && len(candidates) > 0 {
		byTool := make(map[string][]*reconcileCandidate)
		for i := range candidates {
			candidate := &candidates[i]
			if candidate.message.ToolCallID == "" {
				continue
			}
			byTool[candidate.message.ToolCallID] = append(byTool[candidate.message.ToolCallID], candidate)
		}
		for _, oldID := range missingMiddle {
			anchor, ok := anchors[oldID]
			if !ok || anchor.toolCallID == "" || anchor.role == "" {
				continue
			}
			bucket := byTool[anchor.toolCallID]
			if len(bucket) == 0 {
				continue
			}
			usable := make([]*reconcileCandidate, 0, 1)
			for _, candidate := range bucket {
				if claimedCandidates[candidate.id] {
					continue
				}
				if candidate.message.Role != anchor.role {
					continue
				}
				usable = append(usable, candidate)
			}
			if len(usable) != 1 {
				continue
			}
			plan.claims[oldID] = []string{usable[0].id}
			claimedCandidates[usable[0].id] = true
			plan.byTool++
		}
	}

	// Pass 1.5 — tool-id twins: exact normalized content equality under a
	// rewritten tool-call id, k-th occurrence to k-th occurrence, length-guarded.
	if len(missingMiddle) > 0 && len(candidates) > 0 {
		type twinBucket struct {
			used int
			ids  []string
			msgs []Message
		}
		twins := make(map[string]*twinBucket)
		for _, candidate := range candidates {
			if claimedCandidates[candidate.id] || candidate.message.ToolCallID == "" {
				continue
			}
			norm := NormalizedIdentityNoToolCallID(candidate.message)
			bucket := twins[norm]
			if bucket == nil {
				bucket = &twinBucket{}
				twins[norm] = bucket
			}
			bucket.ids = append(bucket.ids, candidate.id)
			bucket.msgs = append(bucket.msgs, candidate.message)
		}
		for _, oldID := range missingMiddle {
			if _, claimed := plan.claims[oldID]; claimed {
				continue
			}
			anchor, ok := anchors[oldID]
			if !ok || anchor.toolCallID == "" || anchor.normNoTool == "" {
				continue
			}
			bucket := twins[anchor.normNoTool]
			if bucket == nil || bucket.used >= len(bucket.ids) {
				continue
			}
			length := len(bucket.msgs[bucket.used].Text)
			limit := anchor.bytes >> 2
			if limit < 256 {
				limit = 256
			}
			if absInt(length-anchor.bytes) > limit {
				continue
			}
			plan.claims[oldID] = []string{bucket.ids[bucket.used]}
			claimedCandidates[bucket.ids[bucket.used]] = true
			bucket.used++
			plan.byTwin++
		}
	}

	// Pass 2 — normalized identity, k-th occurrence to k-th occurrence inside
	// the churn region (duplicate-cluster discipline at the normalized level).
	type normGroup struct {
		ids    []string
		claims int
	}
	normGroups := make(map[string]*normGroup)
	for i := range candidates {
		candidate := &candidates[i]
		if claimedCandidates[candidate.id] {
			continue
		}
		if !candidate.hasNorm {
			candidate.norm = NormalizedIdentity(candidate.message)
			candidate.hasNorm = true
		}
		group := normGroups[candidate.norm]
		if group == nil {
			group = &normGroup{}
			normGroups[candidate.norm] = group
		}
		group.ids = append(group.ids, candidate.id)
	}
	for _, oldID := range missingMiddle {
		if _, claimed := plan.claims[oldID]; claimed {
			continue
		}
		anchor, ok := anchors[oldID]
		if !ok || anchor.norm == "" {
			continue
		}
		group := normGroups[anchor.norm]
		if group == nil || group.claims >= len(group.ids) {
			continue
		}
		newID := group.ids[group.claims]
		message, ok := byID[newID]
		if !ok {
			continue
		}
		length := len(message.Text)
		limit := anchor.bytes >> 2
		if limit < 256 {
			limit = 256
		}
		if absInt(length-anchor.bytes) > limit {
			continue
		}
		group.claims++
		plan.claims[oldID] = []string{newID}
		claimedCandidates[newID] = true
		plan.byNorm++
	}

	// Pass 3 — assistant-turn key: both wire forms carry the same turn bytes, so
	// the normalized turn key matches them in either direction (pair→merged and
	// merged→pair). Exact normalized equality of the FULL turn — never fuzzy.
	if len(missingMiddle) > 0 && len(candidates) > 0 {
		posToCandidate := make(map[int]*reconcileCandidate, len(candidates))
		for i := range candidates {
			posToCandidate[candidates[i].pos] = &candidates[i]
		}
		singleKeys := make(map[string][]string)
		type pairKey struct {
			ids []string
		}
		pairKeys := make(map[string][]*pairKey)
		bareAssistant := func(m Message) bool {
			return strings.EqualFold(m.Role, "assistant") && m.ToolCallID == ""
		}
		for i := range candidates {
			candidate := &candidates[i]
			if claimedCandidates[candidate.id] || !bareAssistant(candidate.message) {
				continue
			}
			switch strings.ToLower(candidate.message.ContentType) {
			case "text":
				keys := []string{turnKeyOf("", candidate.message.Text)}
				if reasoning, rest, ok := ExtractThinkingMerge(candidate.message.Text); ok {
					keys = append(keys, turnKeyOf(reasoning, rest), turnKeyOfSeamless(reasoning, rest))
				}
				seen := make(map[string]bool, len(keys))
				for _, key := range keys {
					if seen[key] {
						continue
					}
					seen[key] = true
					singleKeys[key] = append(singleKeys[key], candidate.id)
				}
			case "reasoning":
				next := posToCandidate[candidate.pos+1]
				if next != nil && !claimedCandidates[next.id] && bareAssistant(next.message) &&
					strings.EqualFold(next.message.ContentType, "text") {
					pair := []string{candidate.id, next.id}
					for _, key := range dedupeStrings([]string{
						turnKeyOf(candidate.message.Text, next.message.Text),
						turnKeyOfSeamless(candidate.message.Text, next.message.Text),
					}) {
						same := false
						for _, existing := range pairKeys[key] {
							if len(existing.ids) == 2 && existing.ids[0] == pair[0] && existing.ids[1] == pair[1] {
								same = true
								break
							}
						}
						if same {
							continue
						}
						pairKeys[key] = append(pairKeys[key], &pairKey{ids: pair})
					}
				} else {
					key := turnKeyOf(candidate.message.Text, "")
					singleKeys[key] = append(singleKeys[key], candidate.id)
				}
			}
		}
		if len(singleKeys) > 0 || len(pairKeys) > 0 {
			candidateByID := make(map[string]*reconcileCandidate, len(candidates))
			for i := range candidates {
				candidateByID[candidates[i].id] = &candidates[i]
			}
			for _, oldID := range missingMiddle {
				if _, claimed := plan.claims[oldID]; claimed {
					continue
				}
				anchor, ok := anchors[oldID]
				if !ok || anchor.turn.primary == "" {
					continue
				}
				probeKeys := []string{anchor.turn.primary}
				if anchor.turn.seamless != "" && anchor.turn.seamless != anchor.turn.primary {
					probeKeys = append(probeKeys, anchor.turn.seamless)
				}
				singles := make([]string, 0, 1)
				pairs := make([][]string, 0, 1)
				for _, key := range probeKeys {
					for _, id := range singleKeys[key] {
						candidate := candidateByID[id]
						if candidate == nil || claimedCandidates[id] {
							continue
						}
						if containsString(singles, id) {
							continue
						}
						if len(candidate.message.Text)+64 < anchor.bytes {
							continue
						}
						singles = append(singles, id)
					}
					for _, pair := range pairKeys[key] {
						if claimedCandidates[pair.ids[0]] || claimedCandidates[pair.ids[1]] {
							continue
						}
						first := candidateByID[pair.ids[0]]
						second := candidateByID[pair.ids[1]]
						if first == nil || second == nil {
							continue
						}
						joined := len(first.message.Text) + len(second.message.Text) + 1
						limit := anchor.bytes >> 2
						if limit < 256 {
							limit = 256
						}
						if absInt(joined-anchor.bytes) > limit {
							continue
						}
						duplicate := false
						for _, existing := range pairs {
							if existing[0] == pair.ids[0] && existing[1] == pair.ids[1] {
								duplicate = true
								break
							}
						}
						if !duplicate {
							pairs = append(pairs, pair.ids)
						}
					}
				}
				if len(singles)+len(pairs) != 1 {
					continue
				}
				claimSibling := func(targets []string) {
					sibling := anchor.turn.sibling
					if sibling == "" || !missingSet[sibling] {
						return
					}
					if _, claimed := plan.claims[sibling]; claimed {
						return
					}
					plan.claims[sibling] = append([]string(nil), targets...)
				}
				if len(singles) == 1 {
					plan.claims[oldID] = []string{singles[0]}
					claimedCandidates[singles[0]] = true
					claimSibling([]string{singles[0]})
				} else {
					targets := pairs[0]
					plan.claims[oldID] = append([]string(nil), targets...)
					claimedCandidates[targets[0]] = true
					claimedCandidates[targets[1]] = true
					claimSibling(targets)
				}
				plan.byTurn++
			}
		}
	}

	// Gap resolution for the cells that fell out of Pass 0. The exact content
	// passes above have had their bite, so what remains is tiered corroboration:
	// (a) simhash + word-bag (word-preserving churn only), then (b) an order
	// bracket between verified positional claims.
	if len(gapPairs) > 0 {
		fenced := plan.byPos > 0 || plan.resyncs > 0
		for _, gap := range gapPairs {
			if _, claimed := plan.claims[gap.oldID]; claimed {
				continue
			}
			if claimedCandidates[gap.newID] {
				continue
			}
			anchor, ok := anchors[gap.oldID]
			message, present := byID[gap.newID]
			if !ok || !present {
				continue
			}
			// Changed user instructions must reach the model, even between
			// unchanged neighbors.
			if anchor.role == "user" {
				continue
			}
			if anchor.role != "" && anchor.role != strings.ToLower(message.Role) {
				continue
			}
			length := len(message.Text)
			limit := anchor.bytes >> 2
			if limit < 256 {
				limit = 256
			}
			if absInt(length-anchor.bytes) > limit {
				continue
			}
			if anchor.simhash != "" {
				sketch := SimhashHex(CanonicalTextOf(message.Text))
				if distance := HammingHex(anchor.simhash, sketch); distance >= 0 && distance <= gapSimhashMaxHamming {
					// Edit-honesty gate: near is not equal. Only word-preserving
					// churn may claim; any prose change falls through.
					if !anchor.hasText || anchor.wordBag == WordBagDigest(CanonicalTextOf(message.Text)) {
						plan.claims[gap.oldID] = []string{gap.newID}
						claimedCandidates[gap.newID] = true
						plan.bySim++
						continue
					}
				}
			}
			if fenced && gap.oldIdx > minClaimed && gap.oldIdx < maxClaimed {
				loose := anchor.bytes
				if loose < 1024 {
					loose = 1024
				}
				if absInt(length-anchor.bytes) > loose {
					continue
				}
				if anchor.toolCallID != "" && message.ToolCallID == "" {
					continue
				}
				plan.claims[gap.oldID] = []string{gap.newID}
				claimedCandidates[gap.newID] = true
				plan.byOrder++
			}
		}
	}

	for _, id := range missing {
		if _, claimed := plan.claims[id]; !claimed {
			plan.unmatched = append(plan.unmatched, id)
		}
	}

	// Shape census (#3641): mass churn (a protocol switch or an image offload)
	// defeats every exact channel at once while the words are still on the wire.
	// Pair residuals in order instead of diagnosing destruction — but only on a
	// mass event, and only on evidence: exact unwrapped identity for user text,
	// word-bag + simhash for other prose, and flank-bracketed k-th pairing for
	// textless cells.
	residualMiddle := make([]string, 0)
	for _, id := range missingMiddle {
		if _, claimed := plan.claims[id]; !claimed {
			residualMiddle = append(residualMiddle, id)
		}
	}
	if len(residualMiddle) >= shapeMassMin {
		looseProse := func(anchor anchorEvidence, message Message) bool {
			if anchor.role != "" && anchor.role != strings.ToLower(message.Role) {
				return false
			}
			length := len(message.Text)
			limit := anchor.bytes >> 2
			if limit < 256 {
				limit = 256
			}
			if absInt(length-anchor.bytes) > limit {
				return false
			}
			if anchor.role == "user" {
				if anchor.contentType != "text" || !strings.EqualFold(message.ContentType, "text") {
					return false
				}
				unwrapped := message
				unwrapped.Text = strings.NewReplacer("\r\n", " ", "\n", " ").Replace(message.Text)
				return NormalizedIdentity(unwrapped) == anchor.norm
			}
			if !anchor.hasText {
				return false
			}
			canonical := CanonicalTextOf(message.Text)
			if WordBagDigest(canonical) != anchor.wordBag {
				return false
			}
			distance := HammingHex(anchor.simhash, SimhashHex(canonical))
			return distance >= 0 && distance <= gapSimhashMaxHamming
		}
		for _, oldID := range residualMiddle {
			anchor, ok := anchors[oldID]
			if !ok || !anchor.hasText {
				continue
			}
			for i := range candidates {
				candidate := &candidates[i]
				if claimedCandidates[candidate.id] || !looseProse(anchor, candidate.message) {
					continue
				}
				plan.claims[oldID] = []string{candidate.id}
				claimedCandidates[candidate.id] = true
				plan.byShape++
				break
			}
		}
		// Textless family pairing: empty-text cells carry no word evidence, so
		// the only admissible evidence is positional. Bracket the family by
		// stable flanks on both sides and pair k-th to k-th — counts must match
		// exactly.
		textless := make([]string, 0)
		for _, id := range residualMiddle {
			anchor, ok := anchors[id]
			if ok && !anchor.hasText {
				textless = append(textless, id)
			}
		}
		if len(textless) > 0 {
			posInOld := make(map[string]int, len(oldOrder))
			for i, id := range oldOrder {
				posInOld[id] = i
			}
			newIndex := make(map[string]int, len(newOrder))
			for i, id := range newOrder {
				newIndex[id] = i
			}
			candidateByID := make(map[string]*reconcileCandidate, len(candidates))
			for i := range candidates {
				candidateByID[candidates[i].id] = &candidates[i]
			}
			type placedAnchor struct {
				id string
				at int
			}
			placed := make([]placedAnchor, 0, len(textless))
			for _, id := range textless {
				if at, ok := posInOld[id]; ok {
					placed = append(placed, placedAnchor{id: id, at: at})
				}
			}
			sort.Slice(placed, func(i, j int) bool { return placed[i].at < placed[j].at })
			runs := make([][]placedAnchor, 0)
			for _, item := range placed {
				last := len(runs) - 1
				if last >= 0 && runs[last][len(runs[last])-1].at+1 == item.at {
					runs[last] = append(runs[last], item)
					continue
				}
				runs = append(runs, []placedAnchor{item})
			}
			wireIndexOf := func(id string) int {
				if at, ok := newIndex[id]; ok {
					return at
				}
				for _, target := range plan.claims[id] {
					if at, ok := newIndex[target]; ok {
						return at
					}
				}
				return -1
			}
			for _, run := range runs {
				lo, hi := run[0].at, run[len(run)-1].at
				left := -1
				for j := lo - 1; j >= 0; j-- {
					if at := wireIndexOf(oldOrder[j]); at >= 0 {
						left = at
						break
					}
				}
				right := -1
				for j := hi + 1; j < len(oldOrder); j++ {
					if at := wireIndexOf(oldOrder[j]); at >= 0 {
						right = at
						break
					}
				}
				// Both flanks are mandatory: a run touching either end of the
				// previous wire has no fence on that side, and pairing into open
				// space is guessing, not evidence.
				if left < 0 || right < 0 || left >= right {
					continue
				}
				family := make([]*reconcileCandidate, 0, right-left-1)
				for at := left + 1; at < right; at++ {
					id := newOrder[at]
					candidate := candidateByID[id]
					if candidate == nil || claimedCandidates[id] || covered[id] {
						continue
					}
					family = append(family, candidate)
				}
				if len(family) != len(run) {
					continue
				}
				for k := range run {
					plan.claims[run[k].id] = []string{family[k].id}
					claimedCandidates[family[k].id] = true
					plan.byShape++
				}
			}
		}
	}

	// Census of what still did not claim: absentEverywhere (the content is
	// truly off the wire — truncation / sanctioned deletion) vs nearDupResidual
	// (word evidence exists but stayed unclaimable).
	for _, id := range plan.unmatched {
		anchor, ok := anchors[id]
		if !ok || anchor.contentType == "" || anchor.contentType == "reasoning" {
			continue
		}
		loose := false
		for _, candidate := range candidates {
			if claimedCandidates[candidate.id] {
				continue
			}
			if anchor.role != "" && anchor.role != strings.ToLower(candidate.message.Role) {
				continue
			}
			if !anchor.hasText {
				continue
			}
			canonical := CanonicalTextOf(candidate.message.Text)
			if WordBagDigest(canonical) != anchor.wordBag {
				continue
			}
			if distance := HammingHex(anchor.simhash, SimhashHex(canonical)); distance >= 0 && distance <= gapSimhashMaxHamming {
				loose = true
				break
			}
		}
		if loose {
			plan.nearDupResidual = append(plan.nearDupResidual, id)
		} else {
			plan.absentEverywhere = append(plan.absentEverywhere, id)
		}
	}

	// Residual rewrite suspects (#2396): an unclaimed candidate whose normalized
	// content (no tool id) equals the anchor's under a DIFFERENT tool id is
	// evidence of a host-side authoritative id rewrite. Detection only.
	if len(plan.unmatched) > 0 {
		type witness struct {
			toolIDs []string
		}
		witnesses := make(map[string]*witness)
		for _, candidate := range candidates {
			if claimedCandidates[candidate.id] || candidate.message.ToolCallID == "" {
				continue
			}
			norm := NormalizedIdentityNoToolCallID(candidate.message)
			entry := witnesses[norm]
			if entry == nil {
				entry = &witness{}
				witnesses[norm] = entry
			}
			entry.toolIDs = append(entry.toolIDs, candidate.message.ToolCallID)
		}
		for _, id := range plan.unmatched {
			anchor, ok := anchors[id]
			if !ok || anchor.normNoTool == "" || anchor.toolCallID == "" {
				continue
			}
			entry := witnesses[anchor.normNoTool]
			if entry == nil {
				continue
			}
			for _, toolID := range entry.toolIDs {
				if toolID != anchor.toolCallID {
					plan.idRewriteSuspects++
					break
				}
			}
		}
	}
	return plan
}

// rewriteBlocks ports rewriteBlocks: apply old→new claims to every block's
// effective and direct id lists. Claims map 1→N (a merged core stands in for a
// reasoning+text pair) and N→1 (both pair members claim one witness); a block
// must never list the same id twice.
func rewriteBlocks(blocks []Block, claims map[string][]string) bool {
	if len(claims) == 0 {
		return false
	}
	touched := false
	for i := range blocks {
		if rewritten, changed := rewriteIDList(blocks[i].EffectiveMessageIDs, claims); changed {
			blocks[i].EffectiveMessageIDs = rewritten
			touched = true
		}
		if rewritten, changed := rewriteIDList(blocks[i].DirectMessageIDs, claims); changed {
			blocks[i].DirectMessageIDs = rewritten
			touched = true
		}
	}
	return touched
}

// rewriteIDList returns the rewritten list and whether anything changed.
func rewriteIDList(list []string, claims map[string][]string) ([]string, bool) {
	if len(list) == 0 {
		return list, false
	}
	changed := false
	for _, id := range list {
		if len(claims[id]) > 0 {
			changed = true
			break
		}
	}
	if !changed {
		return list, false
	}
	present := make(map[string]int, len(list))
	for _, id := range list {
		present[id]++
	}
	rewritten := make([]string, 0, len(list))
	for _, id := range list {
		replacement, claimed := claims[id]
		if !claimed || len(replacement) == 0 {
			rewritten = append(rewritten, id)
			continue
		}
		if present[id]--; present[id] <= 0 {
			delete(present, id)
		}
		for _, target := range replacement {
			if present[target] > 0 {
				continue
			}
			rewritten = append(rewritten, target)
			present[target]++
		}
	}
	return rewritten, true
}

// ReconcileTurn runs the reconciliation pass and returns the updated state plus
// its outcome. It is pure: state is cloned.
//
// The pass covers, in the reference's order:
//
//  1. native-compaction detection (checkpoint framing + decimated coverage) →
//     rebase;
//  2. the fold-coverage claim ladder (repair/warn);
//  3. per-block coverage evidence + destroyed-substrate reaping;
//  4. silent-rewrite detection → compaction boundary for the archive step.
func ReconcileTurn(messages []Message, state State, mode ReconcileMode, cfg Config) (State, ReconcileResult) {
	state = cloneState(state)
	ensureState(&state)
	result := ReconcileResult{Kind: ReconcileKindNoop}
	if mode == ReconcileOff {
		resetFoldDriftState(&state)
		result.Kind = ReconcileKindOff
		return state, result
	}
	// cfg is part of the kernel's config surface; the reconciliation thresholds
	// are ported constants (billion-context exposes no knobs for them).
	_ = cfg
	activeCovered := CoveredRealHistoryIDs(state)
	covered := make(map[string]bool, len(activeCovered)*2)
	for _, id := range activeCovered {
		covered[id] = true
	}
	for _, id := range recoveryCandidateIDs(state) {
		covered[id] = true
	}
	if len(covered) == 0 {
		// Nothing folded yet, but the alignment backbone must still be recorded:
		// the fold happens later in THIS request (the compression tool round), and
		// the next request's drift detection needs the pre-fold wire order as its
		// coordinate system. Writing it here (rather than waiting for the first
		// pass with coverage) removes the reference's one-turn claim delay.
		// Side requests stay excluded: their few ids would replace the backbone.
		if len(messages) >= sideRequestMaxMsgs {
			state.Lineage.Order, state.Lineage.Positions = alignmentBackbone(messages, nil)
		}
		resetFoldDriftState(&state)
		return state, result
	}

	incoming := incomingByKey(messages)
	knownIDs := make(map[string]bool, len(incoming))
	for _, message := range messages {
		knownIDs[messageKey(message)] = true
	}

	// 1. Native compaction detection (#2432/#2658/#3733): a landed checkpoint
	// carries the framing AND replaces a decimated region of the fold's covered
	// ids. Runs BEFORE reconciliation; either signal alone stays on the normal
	// paths (framing with intact history has no gap; a gap without framing falls
	// through to the silent-rewrite detector below).
	result.Expected = len(activeCovered)
	for _, id := range activeCovered {
		if knownIDs[id] {
			result.Matched++
		}
	}
	if result.Expected > 0 && result.Matched < result.Expected {
		missing := result.Expected - result.Matched
		// The reference passes no known-id set at this site: the novelty
		// discipline belongs to the refusal gate, while here the decimated
		// coverage gap is the second (and load-bearing) signal.
		if CarriesLocalCompactionSummary(messages, nil) &&
			missing >= localCompactionMinMissing && missing*2 >= result.Expected {
			knownBefore := len(knownRawKeys(state))
			MarkNativeCompactionBoundary(&state, "client-native compaction framing replaced covered history")
			reconcileNativeCompactionBoundary(&state)
			result.Kind = ReconcileKindNativeCompaction
			result.Missing = missing
			result.Rewrite = RewriteDetection{KnownBefore: knownBefore, IncomingTotal: len(messages)}
			state.Lineage.LastReconcile = &ReconcileSummary{
				Kind:     string(result.Kind),
				Expected: result.Expected,
				Matched:  result.Matched,
				Missing:  result.Missing,
				At:       nowUnix(),
			}
			state.Lineage.LastRewrite = nil
			return state, result
		}
	}

	// Auxiliary side-requests (title generation, query refinement) share the
	// session id but do not carry the conversation: reconciling one would roll
	// the order backbone onto their few ids. No evidence is taken and no episode
	// state is touched. Native-compaction detection above is exempt: a landed
	// checkpoint legitimately arrives as a tiny replacement history.
	if len(messages) < sideRequestMaxMsgs {
		resetFoldDriftState(&state)
		return state, result
	}

	// Steady-state fast path: every covered id is present verbatim, so there is
	// nothing to claim and no evidence to take. The reference keeps this path
	// near-free on large histories; without it every stateless resend would pay
	// a normalization + simhash pass per covered message.
	missingCovered := 0
	for _, id := range activeCovered {
		if !knownIDs[id] {
			missingCovered++
		}
	}
	if missingCovered == 0 {
		result.Kind = ReconcileKindResend
		result.Expected = len(activeCovered)
		result.Matched = len(activeCovered)
		resetFoldDriftState(&state)
		state.Lineage.Coverage = coverageEvidence(state, knownIDs, nil)
		state.Lineage.Order, state.Lineage.Positions = alignmentBackboneWithPrior(messages, state.Lineage.Order, state.Lineage.Positions)
		// The fold substrate is intact, but the REF MAP can still show a silent
		// rewrite of uncovered history; the detector is cheap and must keep its
		// semantics on this path too.
		liveKeys := make([]string, 0, len(incoming))
		for key := range incoming {
			liveKeys = append(liveKeys, key)
		}
		sort.Strings(liveKeys)
		result.Rewrite = DetectUnannouncedHistoryRewrite(state, knownRawKeys(state), liveKeys, result)
		if result.Rewrite.Detected {
			MarkCompactionBoundary(&state, "unannounced client history rewrite")
			result.Kind = ReconcileKindUnmatched
		}
		state.Lineage.LastReconcile = &ReconcileSummary{
			Kind:     string(result.Kind),
			Expected: result.Expected,
			Matched:  result.Matched,
			At:       nowUnix(),
		}
		state.Lineage.LastRewrite = nil
		if result.Rewrite.Detected || result.Rewrite.ChurnExplained {
			rewrite := result.Rewrite
			state.Lineage.LastRewrite = &rewrite
		}
		return state, result
	}

	// 2. The claim ladder.
	oldOrder := append([]string(nil), state.Lineage.Order...)
	var positions *positionCopy
	if len(state.Lineage.Positions) == len(oldOrder) && len(oldOrder) > 0 {
		positions = &positionCopy{ids: oldOrder, canon: state.Lineage.Positions}
	}
	expectedAbsent := make(map[string]bool, len(state.Lineage.ExpectedRebase))
	for id := range state.Lineage.ExpectedRebase {
		expectedAbsent[id] = true
	}
	anchors := coverageAnchors(state, keysOfSet(covered))
	plan := planReconciliation(oldOrder, anchors, messages, covered, positions, expectedAbsent)

	liveKeys := make([]string, 0, len(incoming))
	for key := range incoming {
		liveKeys = append(liveKeys, key)
	}
	sort.Strings(liveKeys)

	if len(plan.claims) > 0 && mode == ReconcileRepair {
		rewriteBlocks(state.Blocks, plan.claims)
		if state.Transcript != nil {
			rekeyTranscript(state.Transcript, plan.claims, incoming)
		}
	}

	// 3. Coverage evidence + destroyed-substrate reaping.
	absentSet := make(map[string]bool, len(plan.absentEverywhere))
	for _, id := range plan.absentEverywhere {
		absentSet[id] = true
	}
	coveredReal := make(map[string]bool, len(activeCovered))
	for _, id := range activeCovered {
		coveredReal[id] = true
	}
	prevCoverage := state.Lineage.Coverage
	nextCoverage := make(map[string]BlockCoverage, len(state.Blocks))
	covCount := 0
	for _, block := range state.Blocks {
		if block.BlockID == "" {
			continue
		}
		ids := make([]string, 0, len(block.EffectiveMessageIDs))
		for _, id := range block.EffectiveMessageIDs {
			if expectedAbsent[id] {
				continue
			}
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			continue
		}
		present := 0
		reclaimed := 0
		for _, id := range ids {
			if _, ok := incoming[id]; ok {
				present++
			} else if len(plan.claims[id]) > 0 {
				reclaimed++
			}
		}
		record := BlockCoverage{Present: present, Reanchored: reclaimed, Total: len(ids)}
		prior := prevCoverage[block.BlockID]
		if prior.EverPresent || present+reclaimed > 0 {
			record.EverPresent = true
		}
		hard := make([]string, 0, len(ids))
		for _, id := range ids {
			anchor, ok := anchors[id]
			if ok && anchor.contentType == "reasoning" {
				continue
			}
			hard = append(hard, id)
		}
		gone := len(hard) > 0 && 2*(present+reclaimed) < len(hard)
		absentHard := make([]string, 0)
		for _, id := range hard {
			if _, ok := incoming[id]; ok {
				continue
			}
			if len(plan.claims[id]) > 0 {
				continue
			}
			absentHard = append(absentHard, id)
		}
		structurallyAbsent := len(absentHard) > 0
		for _, id := range absentHard {
			if !absentSet[id] {
				structurallyAbsent = false
				break
			}
		}
		if gone && !structurallyAbsent {
			if record.EverPresent {
				record.ZombieStreak = prior.ZombieStreak + 1
			}
		}
		if covCount < maxAnchors {
			nextCoverage[block.BlockID] = record
			covCount++
		}
	}
	state.Lineage.Coverage = nextCoverage

	// Reap blocks whose covered substrate stayed majority-absent for
	// foldDriftEscalatePasses consecutive passes. REMOVAL, not deactivation:
	// syncBlocks re-activates any block whose id set still intersects the wire.
	epochProtected := state.Lineage.Drift.EpochConfirmPending
	if mode == ReconcileRepair && !epochProtected {
		ripe := make(map[string]bool)
		for _, block := range state.Blocks {
			if nextCoverage[block.BlockID].ZombieStreak >= foldDriftEscalatePasses {
				ripe[block.BlockID] = true
			}
		}
		if len(ripe) > 0 {
			result.Reaped = reapDestroyedSubstrate(&state, ripe, liveKeys)
		}
	}

	// 4. Silent-rewrite detection (#1001/#4131) and the drift verdict.
	//
	// Result accounting first: the churn-explained branch of the rewrite
	// detector consumes this pass's claim/unmatched counts, so they have to be
	// final before the verdict is computed.
	result.Claims = len(plan.claims)
	result.ByPos = plan.byPos
	result.ByTool = plan.byTool
	result.ByTwin = plan.byTwin
	result.ByNorm = plan.byNorm
	result.ByTurn = plan.byTurn
	result.BySim = plan.bySim
	result.ByOrder = plan.byOrder
	result.ByShape = plan.byShape
	result.IDRewriteSuspects = plan.idRewriteSuspects
	result.Resyncs = plan.resyncs
	result.Unmatched = len(plan.unmatched)
	result.Missing = len(plan.claims) + len(plan.unmatched)
	switch {
	case mode == ReconcileRepair && len(plan.claims) > 0:
		result.Kind = ReconcileKindReanchored
	case mode == ReconcileRepair && len(plan.claims) == 0 && len(plan.unmatched) == 0:
		result.Kind = ReconcileKindResend
	default:
		result.Kind = ReconcileKindUnmatched
	}
	knownBefore := knownRawKeys(state)
	result.Rewrite = DetectUnannouncedHistoryRewrite(state, knownBefore, liveKeys, result)
	if result.Rewrite.Detected {
		MarkCompactionBoundary(&state, "unannounced client history rewrite")
		result.Kind = ReconcileKindUnmatched
	} else if result.Rewrite.ChurnExplained {
		result.Kind = ReconcileKindReanchored
	}

	// Roll the alignment backbone forward, bounded.
	nextOrder := plan.newOrder
	nextCanon := plan.nextCanon
	if len(nextOrder) > maxOrder {
		nextOrder = nextOrder[len(nextOrder)-maxOrder:]
		nextCanon = nextCanon[len(nextCanon)-maxOrder:]
	}
	state.Lineage.Order = append([]string(nil), nextOrder...)
	state.Lineage.Positions = append([]string(nil), nextCanon...)
	state.Lineage.ExpectedRebase = pruneExpectedRebase(state.Lineage.ExpectedRebase, covered, knownIDs)

	updateDriftState(&state, plan, anchors, absentSet, oldOrder, expectedAbsent)

	epoch := state.Lineage.Drift.EpochConfirmPending
	result.EpochConfirmPending = epoch
	switch {
	case result.Rewrite.Detected || len(plan.unmatched) > 0:
		if result.Kind != ReconcileKindNativeCompaction {
			result.Kind = ReconcileKindUnmatched
		}
	case len(plan.claims) > 0:
		if mode == ReconcileRepair {
			result.Kind = ReconcileKindReanchored
		} else {
			result.Kind = ReconcileKindUnmatched
		}
	default:
		result.Kind = ReconcileKindResend
	}
	state.Lineage.LastReconcile = &ReconcileSummary{
		Kind:      string(result.Kind),
		Expected:  result.Expected,
		Matched:   result.Matched,
		Missing:   result.Missing,
		Claims:    result.Claims,
		Unmatched: result.Unmatched,
		Reaped:    result.Reaped,
		At:        nowUnix(),
	}
	if result.Rewrite.Detected || result.Rewrite.ChurnExplained {
		rewrite := result.Rewrite
		state.Lineage.LastRewrite = &rewrite
	} else {
		state.Lineage.LastRewrite = nil
	}
	return state, result
}

// alignmentBackboneWithPrior is alignmentBackbone over an already-stored
// backbone, reusing every fingerprint whose id survives (same id ⇒ same bytes).
func alignmentBackboneWithPrior(messages []Message, order []string, fingerprints []string) ([]string, []string) {
	var prior *positionCopy
	if len(order) > 0 && len(fingerprints) == len(order) {
		prior = &positionCopy{ids: order, canon: fingerprints}
	}
	return alignmentBackbone(messages, prior)
}

// coverageEvidence computes the per-block coverage record against a live key
// set. claims may be nil (no drift).
func coverageEvidence(state State, live map[string]bool, claims map[string][]string) map[string]BlockCoverage {
	prev := state.Lineage.Coverage
	next := make(map[string]BlockCoverage, len(state.Blocks))
	count := 0
	for _, block := range state.Blocks {
		if block.BlockID == "" || len(block.EffectiveMessageIDs) == 0 {
			continue
		}
		present := 0
		reclaimed := 0
		for _, id := range block.EffectiveMessageIDs {
			if live[id] {
				present++
			} else if len(claims[id]) > 0 {
				reclaimed++
			}
		}
		record := BlockCoverage{Present: present, Reanchored: reclaimed, Total: len(block.EffectiveMessageIDs)}
		if prev[block.BlockID].EverPresent || present+reclaimed > 0 {
			record.EverPresent = true
		}
		if count < maxAnchors {
			next[block.BlockID] = record
			count++
		}
	}
	return next
}

// alignmentBackbone records the wire order and its aligned positional
// fingerprints (billion-context foldAnchorOrder / foldPositions), reusing a
// stored fingerprint when the id is unchanged (same id ⇒ same bytes).
func alignmentBackbone(messages []Message, prior *positionCopy) (order []string, fingerprints []string) {
	order = make([]string, 0, len(messages))
	fingerprints = make([]string, 0, len(messages))
	priorEvidence := map[string]string(nil)
	if prior != nil {
		priorEvidence = prior.evidence()
	}
	for _, message := range messages {
		key := messageKey(message)
		if key == "" {
			continue
		}
		order = append(order, key)
		if fingerprint, ok := priorEvidence[key]; ok {
			fingerprints = append(fingerprints, fingerprint)
			continue
		}
		fingerprints = append(fingerprints, positionalFingerprint(message))
	}
	if len(order) > maxOrder {
		order = order[len(order)-maxOrder:]
		fingerprints = fingerprints[len(fingerprints)-maxOrder:]
	}
	return order, fingerprints
}

// updateDriftState ports the #2193/#3641 drift verdict: a pass with claims or
// unmatched ids is drift; total loss (no claims, no explanation) accrues the
// streak, and three consecutive total-loss passes latch the epoch confirmation
// that pauses folding until the histories realign.
func updateDriftState(state *State, plan reconcilePlan, anchors map[string]anchorEvidence, absentSet map[string]bool, oldOrder []string, expectedAbsent map[string]bool) {
	realUnmatched := make([]string, 0, len(plan.unmatched))
	for _, id := range plan.unmatched {
		if expectedAbsent[id] {
			continue
		}
		realUnmatched = append(realUnmatched, id)
	}
	reasoningOnly := len(plan.claims) == 0 && len(realUnmatched) > 0
	for _, id := range realUnmatched {
		anchor, ok := anchors[id]
		if !ok || anchor.contentType != "reasoning" {
			reasoningOnly = false
			break
		}
	}
	nonReasoning := 0
	for _, id := range realUnmatched {
		anchor, ok := anchors[id]
		if ok && anchor.contentType != "" && anchor.contentType != "reasoning" {
			nonReasoning++
		}
	}
	classCarrying := make([]string, 0, len(realUnmatched))
	for _, id := range realUnmatched {
		anchor, ok := anchors[id]
		if ok && anchor.contentType != "" && anchor.contentType != "reasoning" {
			classCarrying = append(classCarrying, id)
		}
	}
	truncationExplained := len(classCarrying) > 0 && len(plan.nearDupResidual) == 0
	for _, id := range classCarrying {
		if !absentSet[id] {
			truncationExplained = false
			break
		}
	}
	totalDrift := len(plan.claims) == 0 && len(realUnmatched) > 0 && !reasoningOnly
	if totalDrift && truncationExplained {
		totalDrift = false
	}
	drift := &state.Lineage.Drift
	if !totalDrift {
		if drift.Streak != 0 || drift.Escalated || drift.EpochConfirmPending {
			resetFoldDriftState(state)
		}
		drift = &state.Lineage.Drift
		if plan.byShape > 0 && !drift.ShapeNoted {
			drift.ShapeNoted = true
		}
		if truncationExplained && !drift.TruncationNoted {
			drift.TruncationNoted = true
		}
		return
	}
	if drift.Streak == 0 {
		drift.Since = nowUnix()
		if len(oldOrder) > 0 && state.Lineage.Drift.EpisodeOrder == nil {
			episodeOrder := append([]string(nil), oldOrder...)
			if len(episodeOrder) > maxOrder {
				episodeOrder = episodeOrder[len(episodeOrder)-maxOrder:]
			}
			drift.EpisodeOrder = episodeOrder
		}
	}
	drift.Streak++
	if drift.Streak >= foldDriftEscalatePasses && nonReasoning >= foldDriftEscalateMinUnmatched && !drift.Escalated {
		drift.Escalated = true
		drift.EpochConfirmPending = true
	}
}

// DetectUnannouncedHistoryRewrite ports detectUnannouncedHistoryRewrite: a
// silent client rewrite collapses the pre-turn ref-map overlap ratio. Clients
// stamp auxiliary side-requests with the same session id but carry only a
// handful of brand-new messages, so the test also requires a minimum incoming
// total, at least one shared id, and a collapsed ratio on the PRIOR side (a
// resume that inherited only an old ancestor's refs dilutes the incoming ratio
// without rewriting anything).
//
// The destructive boundary is suppressed when this pass's reconciliation found
// EVERY covered id on the wire (present or re-anchored, zero unmatched): that
// ratio collapse is sanctioned cross-build id churn, not a client rewrite.
func DetectUnannouncedHistoryRewrite(state State, knownBefore []string, liveKeys []string, reconcile ReconcileResult) RewriteDetection {
	known := make(map[string]bool, len(knownBefore))
	for _, id := range knownBefore {
		if id == RefFloorRawID {
			continue
		}
		known[id] = true
	}
	detection := RewriteDetection{
		KnownBefore:   len(known),
		IncomingTotal: len(liveKeys),
	}
	for _, id := range liveKeys {
		if known[id] {
			detection.KnownIncoming++
		}
	}
	hasCompression := false
	for _, block := range state.Blocks {
		if block.Active {
			hasCompression = true
			break
		}
	}
	if !hasCompression {
		hasCompression = len(state.Blocks) > 0
	}
	incomingRatio := safeRatio(detection.KnownIncoming, detection.IncomingTotal)
	knownRatio := safeRatio(detection.KnownIncoming, detection.KnownBefore)
	raw := detection.KnownBefore >= rewriteMinKnownRefs &&
		hasCompression &&
		detection.IncomingTotal >= rewriteMinIncomingTotal &&
		detection.KnownIncoming > 0 &&
		incomingRatio < rewriteMaxKnownRatio &&
		knownRatio < rewriteMaxKnownRatio
	detection.ChurnExplained = raw &&
		(reconcile.Kind == ReconcileKindReanchored || reconcile.Kind == ReconcileKindResend) &&
		reconcile.Unmatched == 0
	detection.Detected = raw && !detection.ChurnExplained
	return detection
}

func safeRatio(numerator, denominator int) float64 {
	if denominator <= 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

// FoldCoverageOf ports foldCoverage (#1195): how many of the covered ids are
// present in the live history. ok is false when coverage is complete (or
// nothing was covered) — i.e. nothing is missing.
func FoldCoverageOf(coveredBefore []string, liveKeys []string) (expected, matched int, ok bool) {
	if len(coveredBefore) == 0 {
		return 0, 0, false
	}
	incoming := make(map[string]bool, len(liveKeys))
	for _, id := range liveKeys {
		incoming[id] = true
	}
	for _, id := range coveredBefore {
		if incoming[id] {
			matched++
		}
	}
	return len(coveredBefore), matched, matched < len(coveredBefore)
}

// Local compaction framing (billion-context dsh-compaction-guard.ts /
// dsh-authored-compaction.ts): a landed checkpoint is ONE user-role plain-text
// message whose text OPENS with the checkpoint framing, and — for the authored
// form — carries our own snapshot identity tag.
const (
	localCompactionPreamblePrefix = "This is an automatically generated checkpoint condensing an earlier span of the conversation"
	localCompactionOpenTag        = "<compacted-summary>"
	snapshotCheckpointTagPrefix   = "<bili-snapshot v1 "
)

// CarriesLocalCompactionSummary ports carriesDshLocalCompactionSummary: only a
// user-role plain-text message can be a checkpoint, a fresh checkpoint is a NEW
// id (a quoted or replayed mention is an old id already in the pre-turn map),
// and the framing must open the message.
func CarriesLocalCompactionSummary(messages []Message, knownIDs map[string]bool) bool {
	for _, message := range messages {
		if !strings.EqualFold(message.Role, "user") {
			continue
		}
		if message.ContentType != "" && !strings.EqualFold(message.ContentType, "text") {
			continue
		}
		if knownIDs != nil && knownIDs[messageKey(message)] {
			continue
		}
		head := strings.TrimLeft(message.Text, " \t\n\r")
		if head == "" {
			continue
		}
		if strings.HasPrefix(head, localCompactionPreamblePrefix) ||
			strings.HasPrefix(head, localCompactionOpenTag) ||
			strings.HasPrefix(head, snapshotCheckpointTagPrefix) {
			return true
		}
	}
	return false
}

// MarkCompactionBoundary ports markCompactionBoundary: an announced/landed
// client compaction. The sid does not rotate on in-session compaction, so the
// next turn consumes this boundary via ApplyCompactionArchive.
func MarkCompactionBoundary(state *State, reason string) {
	if state.Compaction != nil && state.Compaction.Pending {
		return
	}
	state.Compaction = &CompactionBoundary{At: nowUnix(), Pending: true, Reason: reason}
}

// MarkNativeCompactionBoundary ports markNativeCompactionBoundary: a native
// compaction that must REBASE the state (the compacted resend starts a fresh
// generation) instead of archiving blocks.
func MarkNativeCompactionBoundary(state *State, reason string) {
	state.NativeCompaction = &CompactionBoundary{
		At:            nowUnix(),
		PendingRebase: true,
		Reason:        reason,
	}
	state.Compaction = nil
}

// ResetSessionCompression ports resetSessionCompression: wipe the compression
// state (blocks, refs, coverage, lineage, transcript, usage meter) while
// preserving the ref high-water mark. Callers that must not reuse ref numbers
// rebase through reconcileNativeCompactionBoundary, which pins the floor.
func resetSessionCompression(state *State) {
	highWater := highestUsedIndex(state.Refs)
	state.Blocks = nil
	state.Refs = RefMap{ByRaw: map[string]string{}, ByRef: map[string]string{}}
	state.Nudge = NudgeState{Anchors: map[string]string{}}
	state.NextBlockID = 1
	state.NextRunID = 1
	state.Lineage = Lineage{}
	state.Transcript = nil
	state.Compaction = nil
	state.DeadRefs = nil
	if state.PreCompactionArchive == nil {
		state.PreCompactionArchive = map[string]ArchiveEntry{}
	}
	if state.Usage != nil {
		state.Usage.InputTokens = 0
		state.Usage.InputSource = ""
		state.Usage.LocalEstimate = 0
		state.Usage.CacheReadTokens = 0
		state.Usage.CacheWriteTokens = 0
	}
	if highWater > 0 {
		reserveRefsThrough(state, highWater)
	}
}

// reconcileNativeCompactionBoundary ports reconcileNativeCompactionBoundary: if
// a native compaction boundary is pending, rebase the compression state and pin
// the pre-rebase ref high-water mark so a ref the model still remembers is
// never re-allocated onto different content.
func reconcileNativeCompactionBoundary(state *State) bool {
	boundary := state.NativeCompaction
	if boundary == nil || !boundary.PendingRebase {
		return false
	}
	highWater := highestUsedIndex(state.Refs)
	resetSessionCompression(state)
	if highWater > 0 {
		reserveRefsThrough(state, highWater)
	}
	boundary.PendingRebase = false
	boundary.RebasedAt = nowUnix()
	state.NativeCompaction = boundary
	return true
}

// ReconcileNativeCompactionBoundary is the exported form used by the engine and
// by pre-turn hooks (billion-context #6061).
func ReconcileNativeCompactionBoundary(state State) (State, bool) {
	state = cloneState(state)
	return state, reconcileNativeCompactionBoundary(&state)
}

// ApplyCompactionArchive ports applyCompactionArchive: it MUST run after the
// processTurn that followed the boundary (so syncBlocks has deactivated the
// blocks whose raw ids left the shortened history). Blocks active in
// activeBefore but inactive now are archived; the ref maps are pruned to the
// live raw ids while the ref high-water mark stays pinned, and freed refs are
// tombstoned so a later citation classifies as "content gone" rather than
// "typo".
func ApplyCompactionArchive(state State, activeBefore []string, liveKeys []string) State {
	state = cloneState(state)
	if state.Compaction == nil || !state.Compaction.Pending {
		return state
	}
	activeAfter := make(map[string]bool, len(state.Blocks))
	for _, block := range state.Blocks {
		if block.Active {
			activeAfter[block.BlockID] = true
		}
	}
	deactivated := make([]string, 0)
	for _, id := range activeBefore {
		if !activeAfter[id] {
			deactivated = append(deactivated, id)
		}
	}
	if len(deactivated) > 0 {
		if state.PreCompactionArchive == nil {
			state.PreCompactionArchive = make(map[string]ArchiveEntry)
		}
		at := nowUnix()
		for _, id := range deactivated {
			state.PreCompactionArchive[id] = ArchiveEntry{At: at, Reason: "content replaced by client native compaction summary"}
		}
		// The archived blocks' covered ids are absent by design from now on, so
		// they must not feed the drift/coverage accounting.
		if state.Lineage.ExpectedRebase == nil {
			state.Lineage.ExpectedRebase = make(map[string]string)
		}
		live := incomingSet(liveKeys)
		for _, block := range state.Blocks {
			if activeAfter[block.BlockID] {
				continue
			}
			for _, id := range block.EffectiveMessageIDs {
				if !live[id] {
					state.Lineage.ExpectedRebase[id] = "archived-by-compaction"
				}
			}
		}
	}
	pruneRefsToLiveKeys(&state, liveKeys)
	state.Compaction.Pending = false
	state.Compaction.ArchivedAt = nowUnix()
	state.Compaction.ArchivedBlocks = append([]string(nil), deactivated...)
	return state
}

// pruneRefsToLiveKeys ports pruneRefsToLiveIds: keep only refs whose raw key is
// still live, re-pin the high-water mark, tombstone the freed numbers.
func pruneRefsToLiveKeys(state *State, liveKeys []string) {
	live := incomingSet(liveKeys)
	highWater := highestUsedIndex(state.Refs)
	prunedRaw := make(map[string]string, len(state.Refs.ByRaw))
	for rawID, ref := range state.Refs.ByRaw {
		if live[rawID] || rawID == RefFloorRawID {
			prunedRaw[rawID] = ref
		}
	}
	if highWater > 0 {
		if ref, err := IndexToRef(highWater); err == nil {
			prunedRaw[RefFloorRawID] = ref
		}
	}
	prunedRef := make(map[string]string, len(state.Refs.ByRef))
	dropped := make([]string, 0)
	for ref, rawID := range state.Refs.ByRef {
		if live[rawID] {
			prunedRef[ref] = rawID
			continue
		}
		dropped = append(dropped, ref)
	}
	state.Refs.ByRaw = prunedRaw
	state.Refs.ByRef = prunedRef
	if len(dropped) > 0 {
		merged := make(map[string]bool, len(state.DeadRefs)+len(dropped))
		for _, ref := range state.DeadRefs {
			merged[ref] = true
		}
		for _, ref := range dropped {
			merged[ref] = true
		}
		state.DeadRefs = sortRefs(keysOfSet(merged))
	}
}

// sortRefs sorts m-refs numerically ascending (billion-context #3302 invariant).
func sortRefs(refs []string) []string {
	sort.SliceStable(refs, func(i, j int) bool {
		left, leftOK := RefIndex(refs[i])
		right, rightOK := RefIndex(refs[j])
		if leftOK && rightOK {
			return left < right
		}
		if leftOK != rightOK {
			return leftOK
		}
		return refs[i] < refs[j]
	})
	return refs
}

// reapDestroyedSubstrate ports reapDestroyedSubstrate (#2695): remove blocks
// whose covered substrate the client demonstrably destroyed. REMOVAL, not
// deactivation — syncBlocks re-activates any block whose id set still intersects
// the wire, which is how a zombie carrier keeps rendering. Refs are pruned to
// live ids with the same high-water pin as the archive path.
func reapDestroyedSubstrate(state *State, blockIDs map[string]bool, liveKeys []string) int {
	if len(blockIDs) == 0 || len(state.Blocks) == 0 {
		return 0
	}
	reaped := make([]string, 0, len(blockIDs))
	if state.PreCompactionArchive == nil {
		state.PreCompactionArchive = make(map[string]ArchiveEntry)
	}
	at := nowUnix()
	kept := make([]Block, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		if !blockIDs[block.BlockID] {
			kept = append(kept, block)
			continue
		}
		reaped = append(reaped, block.BlockID)
		state.PreCompactionArchive[block.BlockID] = ArchiveEntry{
			At:     at,
			Reason: "covered substrate destroyed by an unannounced client history rewrite",
		}
	}
	state.Blocks = kept
	pruneRefsToLiveKeys(state, liveKeys)
	return len(reaped)
}

// ReapOrphans ports reapOrphanBlocks + reapOrphansLogged (#1206): a block whose
// effective ids ALL left the visible view for orphanThreshold consecutive turns
// is deactivated. Partial orphans are left alone (still meaningfully anchored).
//
// It is a second, slower deactivation layer than syncBlocks: syncBlocks decides
// per-turn presence on the raw inbound array, while this one asks whether the
// block's substrate survived into the view the model actually saw.
func ReapOrphans(state State, visible []Message, viewKeys []string) (State, []string) {
	state = cloneState(state)
	if len(state.Blocks) == 0 {
		return state, nil
	}
	if state.Lineage.OrphanStreak == nil {
		state.Lineage.OrphanStreak = make(map[string]int)
	}
	present := make(map[string]bool, len(visible)+len(viewKeys))
	for _, key := range viewKeys {
		present[BaseID(key)] = true
	}
	for _, message := range visible {
		present[BaseID(messageKey(message))] = true
	}
	reaped := make([]string, 0)
	for i := range state.Blocks {
		block := &state.Blocks[i]
		if !block.Active {
			delete(state.Lineage.OrphanStreak, block.BlockID)
			continue
		}
		hit := false
		for _, id := range block.EffectiveMessageIDs {
			if present[BaseID(id)] {
				hit = true
				break
			}
		}
		if hit {
			delete(state.Lineage.OrphanStreak, block.BlockID)
			continue
		}
		streak := state.Lineage.OrphanStreak[block.BlockID] + 1
		state.Lineage.OrphanStreak[block.BlockID] = streak
		if streak >= orphanThreshold {
			reaped = append(reaped, block.BlockID)
		}
	}
	if len(reaped) == 0 {
		return state, nil
	}
	for i := range state.Blocks {
		for _, id := range reaped {
			if state.Blocks[i].BlockID == id {
				state.Blocks[i].Active = false
				delete(state.Lineage.OrphanStreak, id)
			}
		}
	}
	return state, reaped
}

// resetFoldDriftState ports resetFoldDriftState: clear the drift episode (a
// clean pass is the confirmation).
func resetFoldDriftState(state *State) {
	state.Lineage.Drift = DriftState{}
	state.Lineage.LastRewrite = nil
}

// pruneExpectedRebase drops expected-rebase records for ids that are no longer
// covered or that are back on the wire.
func pruneExpectedRebase(expected map[string]string, covered map[string]bool, present map[string]bool) map[string]string {
	if len(expected) == 0 {
		return expected
	}
	out := make(map[string]string, len(expected))
	for id, reason := range expected {
		if present[id] {
			continue
		}
		if !covered[id] {
			continue
		}
		out[id] = reason
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// incomingSet builds a set from a key slice.
func incomingSet(keys []string) map[string]bool {
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		out[key] = true
	}
	return out
}

// keysOfSet returns the members of a set, sorted for determinism.
func keysOfSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func containsString(list []string, value string) bool {
	for _, entry := range list {
		if entry == value {
			return true
		}
	}
	return false
}

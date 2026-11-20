// Package acp is a faithful Go port of the model-agnostic context-compression
// kernel (npm name acp-kernel) that powers billion-context's compression
// pipeline.
//
// Source of truth: the billion-context repository, kernel/src/, at acp-kernel
// v0.0.200 (kernel/package.json). This package ports the foundation
// ({types,state,refs,prune,tokenize,block-map}.ts), the config/ccr/boundaries
// slice (config.ts, content-store.ts, ccr.ts, boundaries.ts), and the
// reconcile/search/decompress slice: sync.ts, block-ops.ts, decompress.ts,
// search.ts + search/*, message-kind.ts, segment.ts and hide-consumed.ts.
// The ccr port also carries the parts of protected.ts and compress-tools.ts it
// imports, a minimal pipeline.ts type surface for ccrStoreNode, and the
// complete filter/* runtime needed by Config.MessageFilters. The compression
// slice adds compress.ts (createCore/processTurn/applyCompression plus every
// pipeline node), recommend.ts, viable.ts, the rest of protected.ts,
// unit-projection.ts, turn-integrity.ts, reasoning-pairs.ts, refold.ts,
// tool-pairs.ts, instance-reid.ts, render-refs.ts, truncate-tools.ts,
// view-latch.ts, media-refs.ts, absorb.ts (pipeline face and host lane),
// crush.ts (config face, deterministic crushers, plugin registry and
// applyCrushToMessages), parse-compress-input.ts, the functional surface of
// compress-tools.ts, nudge-text.ts, output-steering.ts, prompts.ts,
// compression-rules.ts, surface-config.ts, report.ts, cache-report.ts,
// rebuild.ts, handoff.ts, packs.ts and rules.ts. The wire slice adds
// kernel/src/wire/*: the four request codecs (anthropic.ts, openai.ts,
// responses.ts, google.ts) with their wire rebuilds and heals, the lossless
// BiliMessage sidecars (bili-message.ts), identity/message ids (identity.ts,
// message-id.ts, util.ts), format detection (formats.ts), demoted-thinking
// normalization, the persisted-view mirrors (mirror.ts), compress-call
// detection and the replay guard (compress-detect.ts). It performs no IO,
// calls no model, and imports only the standard library.
//
// Three small supporting ports exist because the decompress/search/hide-consumed
// slice imports them: truncate.ts (clampPrefix, clampWindow), js_string.go
// (JavaScript trim/split/indexOf semantics) and js_json.go (an ordered JSON
// model plus a byte-exact JSON.stringify writer for hide-consumed's compression
// of tool-call arguments).
//
// # Exported API (TypeScript -> Go)
//
//	createInitialState        CreateInitialState
//	allocateBlockId           AllocateBlockID
//	allocateRunId             AllocateRunID
//	blockById                 BlockByID
//	activeBlocks              ActiveBlocks
//	coveredMessageIds         CoveredMessageIDs
//	isLiveCheckpointCarrier   IsLiveCheckpointCarrier
//	highestActiveTier         HighestActiveTier
//	advanceSurvival           AdvanceSurvival
//	indexToRef                IndexToRef
//	refToIndex                RefToIndex
//	refForRaw                 RefForRaw
//	rawForRef                 RawForRef
//	orderedRefPair            OrderedRefPair
//	emptyRefMap               EmptyRefMap
//	assignRefs                AssignRefs
//	rebuildRefIndex           RebuildRefIndex
//	restampRefsToLedger       RestampRefsToLedger
//	highestUsedIndex          HighestUsedIndex
//	BLOCKED_REF               BlockedRef
//	prune                     Prune
//	baseIdOf                  BaseIDOf
//	isCovered                 IsCovered
//	coveredSeqIntervals       CoveredSeqIntervals
//	isCoveredBySeq            IsCoveredBySeq
//	SUMMARY_HEADER            SummaryHeader
//	summaryMessageId          SummaryMessageID
//	isSummaryMessageId        IsSummaryMessageID
//	isRenderedSummaryMessage  IsRenderedSummaryMessage
//	defaultCountTokens        DefaultCountTokens
//	estimateMessageTokens     EstimateMessageTokens
//	thinkingTokenValue        ThinkingTokenValue
//	countMessageTokens        CountMessageTokens
//	estimateTokensFast        EstimateTokensFast
//	createBpeTokenizer        CreateBPETokenizer
//	resolveBlockSpan          ResolveBlockSpan
//	activeBlockSpans          ActiveBlockSpans
//	formatCreatedBlocks       FormatCreatedBlocks
//
//	defaultConfig             DefaultConfig (+ ConfigOverrides graph)
//	validateConfig            ValidateConfig
//	registerMessageFilter     RegisterMessageFilter
//	getMessageFilter          GetMessageFilter
//	listMessageFilters        ListMessageFilters
//	clearMessageFilters       ClearMessageFilters
//	applyMessageFilters       ApplyMessageFilters
//	createContentStore        CreateContentStore
//	hashContent               HashContent
//	storeOriginal             StoreOriginal
//	restampContentStore       RestampContentStore
//	retrieveByRef             RetrieveByRef
//	hasStoredRef              HasStoredRef
//	contentStoreStats         ComputeContentStoreStats
//	RETRIEVE_TOOL_NAME        RetrieveToolName
//	RETRIEVE_INLINE_TOKENS_DEFAULT RetrieveInlineTokensDefault
//	DEFAULT_CCR_CONFIG        DefaultCcrConfig
//	resolveCcrConfig          ResolveCcrConfig
//	STORED_PLACEHOLDER_MARKER StoredPlaceholderMarker
//	RETRIEVED_ID_PREFIX       RetrievedIDPrefix
//	classifyKind              ClassifyKind
//	normalizeHead             NormalizeHead
//	extractCommand            ExtractCommand
//	buildStoredPlaceholder    BuildStoredPlaceholder
//	stripLeadingTag           StripLeadingTag
//	parseStoredPlaceholder    ParseStoredPlaceholder
//	isStoredPlaceholderText   IsStoredPlaceholderText
//	retrievedMessageId        RetrievedMessageID
//	isRetrievedMessage        IsRetrievedMessage
//	frameRetrievedOriginal    FrameRetrievedOriginal
//	buildRetrievalPointer     BuildRetrievalPointer
//	restoreStoredPlaceholderText RestoreStoredPlaceholderText
//	applyRetrieve             ApplyRetrieve
//	storeLargeResults         StoreLargeResults
//	storeCoveredOriginals     StoreCoveredOriginals
//	noteRetrieval             NoteRetrieval
//	ccrStoreNode              CcrStoreNode
//	parseBoundary             ParseBoundary
//	BoundaryNotFoundError     BoundaryNotFoundError
//	buildIndexByMessageId     BuildIndexByMessageID
//	resolveBoundaries         ResolveBoundaries
//	visibleBlockAnchor        VisibleBlockAnchor
//	blockVisibleInRange       BlockVisibleInRange
//	earliestIndexOfIds        EarliestIndexOfIDs
//	toResolvedBoundary        ToResolvedBoundary
//
//	// sync.ts
//	syncBlocks                SyncBlocks
//	SyncResult                SyncResult
//
//	// block-ops.ts
//	retireBlocks              RetireBlocks
//	restoreBlocks             RestoreBlocks
//	rewriteBlockSummary       RewriteBlockSummary (+ RewriteBlockSummaryAt)
//	BlockOpOutcome            BlockOpOutcome
//	(failed entry)            BlockOpFailure
//
//	// decompress.ts
//	parseBlockIdArg           ParseBlockIDArg
//	findBlocksOverlappingMessages FindBlocksOverlappingMessages
//	findActiveAncestor        FindActiveAncestor
//	deactivateBlock           DeactivateBlock (+ DeactivateOptions)
//	buildRestoredContentPreview BuildRestoredContentPreview
//	RestoredPreviewResult     RestoredPreviewResult
//	collectBlockContent       CollectBlockContent (+ CollectContentOptions)
//	CollectedContentResult    CollectedContentResult
//	markBlockRestoredInline   MarkBlockRestoredInline
//	InlineRestoreResult       InlineRestoreResult
//	activeAncestorIds         ActiveAncestorIDs
//
//	// search.ts + search/*
//	searchBlocks              SearchBlocks
//	searchBlocksAsync         SearchBlocksAsync
//	blockDocs                 BlockDocs
//	messageDocs               MessageDocs
//	clearDocFeatures          ClearDocFeatures
//	docCacheInfo              DocCacheInfo (+ DocCacheStats)
//	docFeatures               ComputeDocFeatures
//	setDocCacheCap            SetDocCacheCap
//	DocFeatures               DocFeatures
//	SearchResult              SearchResult
//	SearchOptions             SearchOptions
//	SearchAlgorithm           SearchAlgorithm
//	AsyncSearchAlgorithm      AsyncSearchAlgorithm
//	AnySearchAlgorithm        AnySearchAlgorithm (+ SyncAlgorithm, AsyncAlgorithm)
//	SearchDoc                 SearchDoc
//	SearchDocKind             SearchDocKind
//	ScoredBlock               ScoredBlock
//	RoleWeights               RoleWeights
//	MessageInput              MessageInput
//	DEFAULT_ALGORITHM         DefaultSearchAlgorithm
//	DEFAULT_ROLE_WEIGHTS      DefaultRoleWeights
//	registerSearchAlgorithm   RegisterSearchAlgorithm
//	getSearchAlgorithm        GetSearchAlgorithm
//	listSearchAlgorithms      ListSearchAlgorithms
//	tokenize                  Tokenize (+ TokenizeOptions)
//	charBigrams               CharBigrams
//	tfMap                     TFMap
//	stem                      Stem
//	CJK                       IsSearchCJK
//	createSemanticAlgorithm   CreateSemanticAlgorithm (+ SemanticOptions, EmbedFunc)
//
//	// message-kind.ts, segment.ts
//	isToolMessage             IsToolMessage
//	segmentGroups             SegmentGroups (+ SegmentGroupsBy)
//	SegmentItem               SegmentItem
//
//	// hide-consumed.ts
//	hideConsumedCompressCalls HideConsumedCompressCalls
//	HideConsumedResult        HideConsumedResult
//	refNum                    RefNum
//	COMPRESS_TOOL_NAME        CompressToolName
//
//	// truncate.ts (supporting helpers)
//	clampPrefix               ClampPrefix
//	clampWindow               ClampWindow
//
// Go-only renames forced by the language: `contentStoreStats` cannot coexist
// with the ContentStoreStats type in one namespace, so the function is
// ComputeContentStoreStats; likewise `docFeatures` cannot coexist with the
// DocFeatures type, so it is ComputeDocFeatures. DEFAULT_ALGORITHM is
// DefaultSearchAlgorithm (DefaultAlgorithm would be too generic in this
// package), and the exported `CJK` regex is a predicate, IsSearchCJK.
// Boundary helpers are exported with a capitalized wrapper over the
// upstream-named unexported function (VisibleBlockAnchor over
// visibleBlockAnchor, BlockVisibleInRange over blockVisibleInRange,
// EarliestIndexOfIDs over earliestIndexOfIds). leanHowToCompress is
// LeanHowToCompressFor because the LEAN_HOW_TO_COMPRESS constant already owns
// the LeanHowToCompress identifier.
//
//	// compress.ts
//	createCore                CreateCore (+ Ports, CompressionCore)
//	processTurn               (*core).ProcessTurn (+ ProcessTurnInput/Result)
//	applyCompression          (*core).ApplyCompression (+ ApplyCompressionInput)
//	retrieve/decompress/search/status/defaultNodes  the remaining CompressionCore methods
//	createInitialState        CreateInitialState (exported alias lives in state.go)
//	STALL_HARVEST_RATIO       StalledHarvestRatio
//
//	// recommend.ts
//	computeProtectedRefs      ComputeProtectedRefs
//	buildCompressibleRanges   BuildCompressibleRanges
//	mergeRangesToThreshold    MergeRangesToThreshold
//	screenRecommendedUnits    ScreenRecommendedUnits
//	CompressibleRange/ProtectedRange/ContextRanges/Recommendation
//
//	// viable.ts
//	VIABLE_RANGE_MIN_TOKENS   ViableRangeMinTokens
//	viableRanges              ViableRanges
//
//	// protected.ts (remaining exports)
//	isFailedCompressResult    (unexported, as in the CCR slice)
//	collectFailedCompressCallIds CollectFailedCompressCallIDs
//	collectAgedCompressCallIds CollectAgedCompressCallIDs
//	isNeverPreserveRecent     IsNeverPreserveRecent
//	collectLatestProtected    CollectLatestProtected (+ LatestProtected)
//	isMessageLatestProtected  IsMessageLatestProtected
//	hasMediaPayload           HasMediaPayload
//	hasUnrecoverableMediaPayload HasUnrecoverableMediaPayload
//	isPlainTextSystemMessage  IsPlainTextSystemMessage
//	lastUserAnchor            LastUserAnchor
//
//	// unit-projection.ts
//	projectUnit               ProjectUnit (+ UnitProjectionInput/UnitProjection)
//	buildProjectionShared     BuildProjectionShared (+ ProjectionShared)
//	collectCoverage           CollectCoverage
//
//	// turn-integrity.ts, reasoning-pairs.ts, refold.ts, tool-pairs.ts
//	computeTurnGroups         ComputeTurnGroups
//	buildIntegrityPre         BuildIntegrityPre (+ IntegrityPre)
//	computeIntegrityWithdrawals ComputeIntegrityWithdrawals (+ IntegrityWithdrawals)
//	adjustBoundariesForReasoningPairs AdjustBoundariesForReasoningPairs
//	evaluateRefold            EvaluateRefold (+ RefoldDecision)
//	requestedRefoldSpan       RequestedRefoldSpan
//	buildToolPairExtremes     BuildToolPairExtremes
//	adjustBoundariesForToolPairs AdjustBoundariesForToolPairs
//
//	// instance-reid.ts, render-refs.ts, truncate-tools.ts, view-latch.ts
//	remintCoveredLiveIds      RemintCoveredLiveIDs
//	renderVisibleRefs         RenderVisibleRefs
//	renderWithSnapshot        RenderWithSnapshot
//	createRenderRefsNode      CreateRenderRefsNode (+ RenderStrategy)
//	formatTagTime             FormatTagTime
//	truncateLargeToolOutputs  TruncateLargeToolOutputs
//	preTransformSnapshotNode  PreTransformSnapshotNode
//	viewLatchNode             ViewLatchNode
//	applyViewLatch            ApplyViewLatch
//	viewLatchConfigDigest     ViewLatchConfigDigest
//	resetViewLatches          ResetViewLatches
//
//	// absorb.ts
//	ABSORB_PROMPT_MARKER      AbsorbPromptMarker
//	DEFAULT_ABSORB_CONFIG     DefaultAbsorbConfig
//	resolveAbsorbConfig       ResolveAbsorbConfig
//	isAbsorbCandidate         IsAbsorbCandidate
//	hideAbsorbedMessages      HideAbsorbedMessages
//	appendAbsorbPrompts       AppendAbsorbPrompts
//	buildAbsorbPrompt/SystemPrompt BuildAbsorbPrompt/BuildAbsorbSystemPrompt
//	parseAbsorbInput          ParseAbsorbInput (+ ParsedAbsorb)
//	applyAbsorb               ApplyAbsorb (+ AbsorbInput/AbsorbOutcome)
//
//	// crush.ts
//	DEFAULT_CRUSH_CONFIG      DefaultCrushConfig
//	resolveCrushConfig        ResolveCrushConfig
//	classifyCrushText         ClassifyCrushText (+ CrushKind)
//	crushText                 CrushText (+ CrushOptions/CrushOutput)
//	crushJson/crushCode/crushLog CrushJSON/CrushCode/CrushLog
//	evaluateToolResult        EvaluateToolResult (+ EvaluateCrushInput/CrushEvaluation)
//	applyCrushToMessages      ApplyCrushToMessages (+ ApplyCrushResult)
//	register/unregister/list/resetCrushPlugins Register/Unregister/List/ResetCrushPlugins
//	jsonFold/codeTrim/logSelectPlugin JSONFoldPlugin/CodeTrimPlugin/LogSelectPlugin
//	CrushPluginDef/CrushMeta  CrushPluginDef/CrushMeta/CrushPluginResult
//
//	// report.ts
//	buildStatusReport         BuildStatusReport (+ StatusReportOptions/StatusReportMeta)
//	buildRecap                BuildRecap
//
//	// cache-report.ts
//	decomposeSample           DecomposeSample (+ SampleDecomposition)
//	computeFoldEconomics      ComputeFoldEconomics (+ FoldEconomicsInput/FoldEconomics)
//	summarizeFoldEconomics    SummarizeFoldEconomics (+ EconomicsSummary)
//	buildCacheReport          BuildCacheReport (+ CacheReport/CacheTotals/CacheReportLine)
//	formatCacheReport         FormatCacheReport (+ FormatCacheReportOptions)
//	FOLD_CLAIM_WARM_HIT_PCT   FoldClaimWarmHitPct (+ FoldClaimColdRounds)
//	CacheSample/FoldEvent     CacheSample/FoldEvent/PriceProfile
//
//	// rebuild.ts, handoff.ts
//	rebuildCompressionState   RebuildCompressionState (+ RebuildResult/RebuildPorts)
//	renderMessage/renderHandoff RenderMessage/RenderHandoff (+ HandoffInput/HandoffMeta/HandoffBlockFull)
//	matchSession              MatchSession
//
//	// surface-config.ts (tool-surface helpers)
//	cloneWithDescriptions     CloneWithDescriptions (+ CloneWithDescriptionsOrdered)
//	applyAcpToolOverrides     ApplyACPToolOverrides (+ ToolPromptOverride/ToolPrompts)
//
//	// packs.ts
//	isValidPackName           IsValidPackName
//	sanitizePackSurface       SanitizePackSurface (+ PromptPackFile/PackSurface/Pack)
//	defaultPack/leanPack      DefaultPack/LeanPack
//	LEAN_HOW_TO_COMPRESS      LeanHowToCompress (+ LeanHowToCompressFor, LeanHowToCompressTimestamped)
//	TIMELINE_RULE_LINE        TimelineRuleLine
//	lean surface constants    LeanToolPrompts/LeanPromptSections/LeanPackDescription
//	builtinSource             BuiltinSource (+ PackSource/PackResolver)
//	createDirPackSource       CreateDirPackSource (+ DirPackSource)
//	createPackResolver        CreatePackResolver
//	defaultPackSources        DefaultPackSources
//
//	// rules.ts
//	RULE_TOOL_NAME            RuleToolName
//	DEFAULT_RULE_LIMITS       DefaultRuleLimits (+ RuleLimits/RuleLimitOverrides)
//	RULES_USAGE_PROMPT        RulesUsagePrompt
//	listRules/allocateRuleId  ListRules/AllocateRuleID
//	resolveRuleLimits         ResolveRuleLimits
//	addRule/removeRule/clearRules AddRule/RemoveRule/ClearRules (+ result types)
//	formatRulesForPrompt/List FormatRulesForPrompt/FormatRulesList
//
//	// media-refs.ts
//	extractMediaRefs          ExtractMediaRefs
//	hasRefRecoverableMediaPayload HasRefRecoverableMediaPayload
//	looksEphemeralSignedUrl   LooksEphemeralSignedURL
//	MEDIA_REFS_MARKER         MediaRefsMarker
//	parse/append/strip        ParseMediaRefsSection/AppendMediaRefsSection
//	collectFoldMediaRefs      CollectFoldMediaRefs
//
//	// parse-compress-input.ts
//	parseCompressArgs         ParseCompressArgs (+ ParsedCompressInput/Diagnostics)
//	deriveTopicFromSummary    DeriveTopicFromSummary
//
//	// wire/* (kernel/src/wire)
//	hashId                    HashID
//	WIRE_FORMATS/isWireFormat DetectWireFormat/IsWireFormat (+ WireFormat)
//	CANONICAL_IMAGE_TEXT      CanonicalImageText
//	CANONICAL_REDACTED_THINKING_TEXT CanonicalRedactedThinkingText
//	canonicalToolArgs         CanonicalToolArgs
//	deriveCanonicalMessageId  DeriveCanonicalMessageID (+ CanonicalMessageIDOptions)
//	deriveMessageId           DeriveMessageID (+ MessageIDOptions)
//	ClusterCounter            ClusterCounter/NewClusterCounter
//	imageMediaFingerprint     ImageMediaFingerprint
//	canonicalOpaqueSeed       CanonicalOpaqueSeed
//	toCoreMessages            ToCoreMessages (+ BiliMessage alias)
//	parseDataUrl              ParseDataURL
//	anthropicToCore/coreToAnthropic AnthropicToCore/CoreToAnthropic (+ AnthropicFlat)
//	extractSystem/buildSystem ExtractSystem/BuildSystem
//	insertBeforeTrailingSystemRun InsertBeforeTrailingSystemRun
//	healAnthropicSystemPositions HealAnthropicSystemPositions
//	conversationSignalAnthropic ConversationSignalAnthropic
//	openaiToCore/coreToOpenai OpenAIToCore/CoreToOpenAI (+ OpenAIFlat)
//	injectOpenaiSystem        InjectOpenAISystem
//	conversationSignalOpenai  ConversationSignalOpenai
//	responsesToCore           ResponsesToCore (+ ResponsesProjection/Layout/Flat)
//	patchResponsesInput       PatchResponsesInput
//	coreToResponses           CoreToResponses
//	injectResponsesDeveloperMessage InjectResponsesDeveloperMessage
//	conversationIdentityResponses ConversationIdentityResponses
//	conversationSignalResponses ConversationSignalResponses
//	createSubagentNamespaces/subagentNamespace CreateSubagentNamespaces/SubagentNamespace
//	googleToCore/coreToGoogle GoogleToCore/CoreToGoogle (+ GoogleFlat)
//	googleSystemText          GoogleSystemText
//	normalizeGoogleUserPartOrder NormalizeGoogleUserPartOrder
//	injectGoogleSystem        InjectGoogleSystem
//	conversationSignalGoogle  ConversationSignalGoogle
//	splitDemotedThinking      SplitDemotedThinking (+ DemotedSplit)
//	mirrorOpenaiMessages/mirrorAnthropicMessages/mirrorResponsesInput
//	                          MirrorOpenaiMessages/MirrorAnthropicMessages/MirrorResponsesInput
//	mirror*ToCore             MirrorOpenaiToCore/MirrorAnthropicToCore/MirrorResponsesToCore
//	compressToolArgs          CompressToolArgs (+ CompressArgs/CompressToolCall)
//	toolCallNames/toolResultTextsCore ToolCallNames/ToolResultTextsCore
//	findCompressCallsCore     FindCompressCallsCore (+ StreamCompressCall/Range)
//	corePieceKey              CorePieceKey
//	spanFingerprintCore/Idx   SpanFingerprintCore/SpanFingerprintCoreIdx
//	boundaryRawCore/IndexCore BoundaryRawCore/BoundaryIndexCore
//	refOfPieceCore            RefOfPieceCore
//	staleRangeCore            StaleRangeCore (+ ReplayRangeVerdict)
//	rangeFingerprintsCore/PositionsCore RangeFingerprintsCore/RangePositionsCore
//	parseWireJSON/stringifyWireJSON ParseWireJSON/StringifyWireJSON
//
//	// compress-tools.ts (functional surface)
//	NOTE surface-config.ts' applySectionOverrides lives here as
//	ApplySectionOverrides (+ CompressPromptSections).
//	tool-name constants       CompressToolName … AbsorbToolName
//	text trigger constants    ACPTextOpen … ACPDecompressClose
//	ACP_TOOL_NAMES            ACPToolNames
//	BLOCK_OP_TOOL_NAMES       BlockOpToolNames
//	COMPRESS_PARAMETERS/TOOL  CompressParameters/CompressTool
//	parseCompressInput        ParseCompressInput (legacy helper)
//	build*SystemPrompt        BuildCompressSystemPrompt/BuildCompressTextSystemPrompt/BuildCompressHybridSystemPrompt
//	buildBlockOpsSystemPrompt BuildBlockOpsSystemPrompt
//	applySectionOverrides     ApplySectionOverrides (+ CompressPromptSections)
//
//	// nudge-text.ts, prompts.ts, compression-rules.ts, output-steering.ts
//	formatRanges              FormatRanges
//	renderNudgeText           RenderNudgeText (+ RenderedNudge, NudgeProtocol)
//	ONE_CALL_HINT             OneCallHint
//	defaultPrompts            DefaultPrompts (+ Prompts)
//	resolvePrompts            ResolvePrompts
//	COMPRESS_PHILOSOPHY etc.  CompressPhilosophy … Tier3CondenseRules
//	classifyTurn              ClassifyTurn (+ StructuralMessage/StructuralBlock)
//	verbosityDirective        VerbosityDirective (+ VerbosityLevels)
//	renderSteeringBlock       RenderSteeringBlock
//	applySteeringToPrompt     ApplySteeringToPrompt
//	clampEffortToFloor        ClampEffortToFloor (+ EffortLadder)
//	resolveVerbosityLevel     ResolveVerbosityLevel
//	resolveOutputSteeringConfig ResolveOutputSteeringConfig
//	decideOutputSteering      DecideOutputSteering
//
// Go-only additions that keep exact upstream semantics reachable:
// RewriteBlockSummaryAt takes the epoch-millisecond clock so a caller (and the
// golden fixtures) can pin the value upstream reads from Date.now(); Ports.Now
// does the same for compression block createdAt (nil = wall clock),
// AbsorbInput.Now for absorb records, RebuildPorts.Now for replayed block
// createdAt and CacheReportOptions.Now for CacheReport.GeneratedAt. AddRule
// takes *RuleLimitOverrides (each nil field = upstream Partial absence) so an
// explicit zero limit stays expressible, and MatchSession takes id/label
// accessors because Go generics cannot reach a structural `id` field. Then
// UnitProjection.Fatal carries a prebuilt *ProjectionError so the apply lane
// can throw it verbatim while recommend demotes it. SyncAlgorithm/AsyncAlgorithm
// wrap the two arms of the TS algorithm union;
// SegmentGroupsBy is the generic form of segmentGroups<T extends SegmentItem>;
// RefNum takes a *string to carry the upstream null. ClampPrefix/ClampWindow and
// the js_* helpers are the imported supporting functions, not new behavior.
//
// # Semantic mapping
//
//   - TypeScript `number` token counts, ids and counters map to Go int (int64
//     for epoch-millisecond timestamps). Ratios/percentages map to float64.
//     The kernel only produces integral token counts, so this is exact for
//     kernel-generated values.
//   - TypeScript `T | undefined` maps to a pointer (*T, nil = absent) when
//     absence is observable. Fields whose absence is coalesced to the zero
//     value at every read site map to the plain zero-value type; that is
//     documented on the field.
//   - TypeScript `T | null` map lookups map to Go (T, bool) results or *T.
//   - TypeScript `Set<string>` maps to map[string]struct{}; `Record<K, V>` maps
//     to map[K]V. encoding/json stringifies integer keys exactly as JavaScript
//     object keys do.
//   - TypeScript throws (RangeError/Error) map to (value, error) with the
//     sentinel errors ErrRefIndexOutOfRange / ErrRefCapacityExhausted, or to
//     *BoundaryNotFoundError for BOUNDARY_NOT_FOUND. The Go BoundaryNotFoundError
//     carries Code/Kind/Endpoint/Message fields; Error() returns Message.
//   - TypeScript unions (RetrieveResult, ApplyRetrieveResult) map to a struct
//     with OK bool plus Reason=="not-found"; optional success members are zero.
//   - JavaScript string .length counts UTF-16 code units. The token estimators
//     count UTF-16 units too (see utf16Units), and StoredEntry.Chars /
//     ContentStoreStats.TotalChars use the same measure, so astral-plane text
//     (emoji) scores byte-identically to upstream instead of drifting on rune
//     counts.
//   - TypeScript's Promise-returning algorithms map to AsyncSearchAlgorithm
//     (ScoreAsync returns ([]ScoredBlock, error)); AnySearchAlgorithm is the
//     union, with exactly one field set. SearchBlocks returns an error for an
//     async algorithm (upstream throws), while both entry points keep upstream's
//     early returns: an unknown algorithm name or an empty doc set yields an
//     empty result, never an error.
//   - hide-consumed's JSON.parse/JSON.stringify round trip maps to the ordered
//     jsObject/jsArray model and stringifyJSJSON. That is deliberate: the
//     rewritten tool-call text is a model-visible byte artifact, and
//     encoding/json would reorder keys and escape <, >, &, U+2028/U+2029.
//   - BlockOps' rewrite timestamp comes from Date.now() upstream. Go's
//     RewriteBlockSummary reads the wall clock; RewriteBlockSummaryAt takes the
//     value explicitly (used by the golden fixtures).
//   - defaultConfig takes a ConfigOverrides graph instead of Partial<Config>:
//     nil pointers/slices mean "not supplied". Nested groups (tiers, nudge,
//     truncate, compress, absorb, crush, ccr) merge field-by-field, matching
//     upstream's nested spreads; Rules/BlockOps/MessageFilters replace whole.
//   - Config.Ccr.RetrieveInlineTokens stays nil in DefaultConfig (upstream's
//     defaultConfig omits the property); ResolveCcrConfig fills the 4000
//     default. defaultConfig(..., {ccr: ...}) merges the override fields onto
//     the base ccr group first.
//   - CompressParseArgs accepts any JSON-shaped value: a JSON string, a Go
//     map[string]any / []any, or the ordered jsObject/jsArray model. Passing a
//     plain map loses object key order in the diagnostics `keys` field; pass
//     the raw string (or jsObject) when that diagnostic is compared.
//   - CompressionState.MarshalJSON honors upstream property presence for the
//     two tri-state lists: hiddenOrphanRefs/sweptOrphanCallIds are omitted
//     while nil but emitted as [] when the kernel sets an empty list. All other
//     optional fields keep the documented omitempty behavior.
//   - Set-valued intermediate results (effectiveMessageIds, withdrawn ids,
//     directMessageIds) use orderedSet so iteration/error-text order matches a
//     JavaScript Set; plain Go map iteration is never observable there.
//
// # Iteration order
//
// JavaScript a Map preserves insertion order, so restampRefsToLedger's
// collision outcomes depend on the order of seqByRawId. Go maps do not, so
// RestampRefsToLedger takes an ordered []LedgerSeqStamp; callers must preserve
// the JS insertion order when building it.
//
// RestampContentStore cannot preserve byRef insertion order because
// MessageContentStore is exactly the persisted {version,byHash,byRef} shape.
// It sorts old ref keys before each pass. Valid kernel state holds one ref per
// raw id (one-to-one byRaw), where the result is order-independent; only
// invalid state in which two refs alias the same rawId can observe the
// tie-break (lexicographically smallest old ref wins, upstream keeps the
// first-inserted one). The changed/no-change identity check compares entry
// values rather than JS object identity, so an equal-valued replacement is not
// observable as a new store.
//
// The search algorithm registry keeps an explicit order slice, so
// ListSearchAlgorithms preserves registration order (builtins first:
// substring, bm25, fuzzy, hybrid). Registering an existing name keeps its
// original position, matching Map.set. The doc-feature cache is a module-global
// LRU list keyed by doc text; like upstream it is process-wide and
// unsynchronized.
//
// JSON object key order: jsObject preserves JSON.parse insertion order (and a
// duplicate key keeps the first position, last value), so stringifyJSJSON emits
// the same key sequence as JSON.stringify. encoding/json's map ordering is
// never used for that artifact.
//
// Two other map-order caveats remain: RebuildRefIndex reading a Go map (if
// byRaw holds the SAME ref for two raw ids, invalid state, the surviving byRef
// entry is arbitrary) and snapToNeighborVisible's iteration (ref numbers are
// unique in valid state, so the nearest-by-ref winner is deterministic).
// The message-filter registry keeps an explicit order slice, so
// ListMessageFilters/ApplyMessageFilters preserve registration order exactly.
//
// # JSON
//
// Tags are camelCase, matching the kernel's serialized state and store shapes
// (e.g. messageRefs, nextBlockId, directMessageIds; byHash, byRef, rawId,
// toolName, chars). Optional fields use pointers plus omitempty. One
// serialization-only difference is documented and deliberate: empty optional
// slices/maps marshal as absent rather than as [] / {}, and kernel readers
// coalesce both to the empty value identically.
//
// hide-consumed's tool-call rewriting does NOT use encoding/json: see
// js_json.go and the semantic-mapping note above. Its output matches
// JSON.stringify byte-for-byte for the reachable value space (object key order,
// shortest round-trip numbers with ECMAScript exponent thresholds, minimal
// string escaping).
//
// # Testing
//
// Besides hand-written tests, testdata/*.json holds fixtures generated by
// running kernel/src/{config,content-store,ccr,boundaries,sync,block-ops,
// decompress,search/*,message-kind,segment,hide-consumed}.ts with node
// --import tsx at acp-kernel v0.0.200. testdata/process_turn.json drives
// CreateCore through multi-step processTurn/applyCompression sequences
// (single/multi-turn, protected tail, nudge accept+reject, tier2/tier3,
// merge/refold, batch rejection, media refs, reasoning pairs, estimate hold)
// and compares messages/state/nudge/rendered-nudge/errors byte-exactly.
// testdata/parse_tools.json covers the lenient compress parser (every host
// shape plus truncation/salvage), the three prompt builders, and the
// output-steering decisions. The golden tests decode those fixtures
// and compare Go output byte-for-byte (defaults/merges/validation errors,
// store hashing/dedup/restamp, placeholder build/parse, applyRetrieve framing
// and export pointers, storeLargeResults/storeCoveredOriginals flows, boundary
// parse/resolve/error outcomes, sync clone/activation outcomes, retire/restore/
// rewrite outcomes, every decompress helper, search doc building + ranking +
// previews + async semantic scoring, tokenizer/stemmer/bigram/doc-cache LRU
// behavior, segmentation, tool-message classification, and hide-consumed's
// hiding/sweeping/arg-rewriting). testdata/gen/*.mts are the generators; run
// them from the kernel checkout as documented in testdata/gen/README.md.
//
// Search scores are compared with a 1e-9 relative tolerance rather than exact
// float equality: V8's fdlibm Math.log and Go's libm may differ in the last ULP.
// Every other search field (rank order, refs, titles, previews, tiers, tokens)
// is compared exactly.
//
// # Known parity gaps (documented, not accidental)
//
//   - Partial<Config> is represented by ConfigOverrides. Property present with
//     value undefined and property absent are indistinguishable; explicit
//     `undefined` nested keys therefore keep the base value instead of
//     clearing it. All defined values (including false and zero) override.
//   - validateConfig checks whose TypeScript precondition cannot exist in Go
//     are omitted: ints are always finite/integral, []string holds only
//     strings, and CrushStrategyOverride fields always have their declared Go
//     types. The corresponding error strings therefore cannot fire.
//   - normalizeHead/extractCommand truncate by UTF-16 code units without
//     splitting a surrogate pair. JavaScript slice can return a lone
//     surrogate at the boundary; a Go string cannot, so that astral rune is
//     dropped instead (only reachable when maxChars lands inside an emoji).
//   - parseStoredPlaceholder rejects a canonical token group whose value
//     exceeds Go's int range; upstream's Number would represent it.
//   - Boundary error strings interpolate refs with Go %q quoting. For ordinary
//     mNNNNN/bN refs the bytes are identical; a ref containing quotes,
//     backslashes or newlines would be escaped rather than inserted raw.
//   - CcrStoreNode uses a minimal PipelineContext/NodeIO (only the fields CCR
//     reads; Effects is map[string]any keyed "ccr"). The full pipeline.ts
//     surface is out of scope.
//   - The filter registry is package-global and unsynchronized, exactly like
//     upstream's module-level Map; the kernel assumes a single event loop. The
//     search algorithm registry and doc-feature cache share that contract.
//   - CJK word segmentation is NOT reproduced: upstream tokenizes CJK runs with
//     Intl.Segmenter's CLDR dictionary ("身份验证流程" -> 身份/验证/流程), which a
//     pure-stdlib Go port cannot provide. The port always applies upstream's
//     all-OOV fallback (overlapping bigrams + single chars), so CJK recall is
//     preserved but token granularity (and therefore BM25/fuzzy ranking among
//     CJK docs) differs. Latin tokenization is exact. Single-character CJK
//     queries are identical (one char yields one token either way).
//   - toLowerCase uses Go's simple Unicode case mapping. JavaScript's full
//     mapping expands a few code points (e.g. U+0130 "İ" -> "i" + combining
//     dot) and applies final-sigma rules; those inputs can tokenize differently.
//   - CharBigrams enumerates UTF-16 pairs like upstream, but a pair that is one
//     half of an astral character decodes to U+FFFD (a Go string cannot hold a
//     lone surrogate). Bigrams that align on whole astral characters can
//     therefore differ from JavaScript's survivor-half strings.
//   - hide-consumed's stringifier cannot be fed lone surrogates (invalid JSON
//     for Go) and relies on Go's shortest-round-trip float formatting; both
//     sides agree on the fixture corpus, but an exotic double whose shortest
//     representation ties between two digit strings could format differently.
//   - BlockDocs coalesces an absent block tier with `?? 1` upstream. Go's
//     CompressionBlock.Tier is a required int, so a decoded absent tier is 0
//     rather than 1; no kernel writer emits an absent tier.
//   - SearchBlocks' async-algorithm error interpolates the algorithm name with
//     Go %q quoting. For ordinary algorithm names the bytes are identical to
//     upstream; a name containing quotes or backslashes would be escaped.
//   - semantic cosine reads a[i]/b[i] for a's length upstream, which would
//     produce NaN for mismatched vector lengths. The Go port contributes 0 for
//     missing b entries; hosts must return equal-length vectors.
//   - syncBlocks' explicit clone whitelist omits lastPassIds upstream; the Go
//     clone mirrors that omission (it is dropped, not carried).
//   - JSON input containing lone UTF-16 surrogate escapes (\uD800) cannot be
//     represented in a Go string: encoding/json decodes them to U+FFFD, so the
//     fold's output carries the replacement character where V8 carries the lone
//     surrogate half.
//   - hide-consumed's shared ordered-JSON writer preserves JSON.parse order for
//     array-index property names ("0", "1", …), which JavaScript enumerates
//     numerically first. crush.ts' fold uses a local writer that reproduces
//     JavaScript order, so the crushers are exact; hide-consumed's tool-call
//     argument round trip can reorder such keys (values/structure unchanged).
//   - crush.ts' code scanners index strings by UTF-8 byte. Every character
//     they test structurally is ASCII, so the slice boundaries they produce
//     match JavaScript's UTF-16 offsets; JavaScript `length` gates
//     (MAX_INPUT_CHARS, the code keep ratio, output-size checks) use UTF-16
//     length.
//   - parseAbsorbInput reports a Go nil as typeof "object" (JavaScript's
//     `typeof null`); a host that distinguishes undefined from null cannot be
//     reproduced from one nil. Warning key lists use sorted order for Go maps
//     and parse order for ordered JSON objects.
//   - report.ts' "sort: tool" uses String.prototype.localeCompare upstream;
//     the port uses Go byte order, so mixed-case tool names can order
//     differently.
//   - buildStatusReport/formatCacheReport render clock times in Go's local
//     time zone (time.Local), like the other timestamp renderers; the golden
//     fixtures pin time.Local to UTC. The stored epoch values are exact.
//   - DirPackSource.List sorts file names; Node's readdirSync order is
//     host-dependent, so upstream pack listings are order-unstable across
//     filesystems while the Go port is deterministic.
//   - PackSurface.NudgeSections is map[string]*string (nil = upstream null,
//     absent = keep the default) because NudgePromptSections cannot represent
//     the tri-state. Hosts convert before calling RenderNudgeText.
//   - RebuildCompressionState fails open (returns the input state) when
//     AssignRefs rejects the ref space; upstream would throw a RangeError.
//     The rejection only happens on ref-index exhaustion, which a real fork
//     never reaches.
//   - The view-latch config digest serializes Go maps (filter config,
//     crush strategies) in sorted-key order. Upstream JSON.stringify uses
//     insertion order; the digest is only stored once a transform latches, so
//     sessions without absorb/crush/ccr/filter transforms are unaffected.
//   - Ports.Timestamps renders <acp time=...> from the persisted epoch ms in
//     Go's local time zone. Upstream uses the host's Date methods; a host in a
//     different TZ than the fixture produces different display bytes (the
//     stored value is exact). The default (off) is byte-identical.
//   - parse-compress-input's repairAtParserPositions classifies the parser
//     error by Go's encoding/json message/offset instead of V8's. The repairs
//     are the same two classes (control character in a string, bad escape) and
//     every iteration still requires the result to parse, so output is exact
//     for the shapes exercised by the fixture corpus; an exotic escape shape
//     V8 words differently could need more or fewer iterations before the same
//     repaired text is accepted.
//   - CompressParseDiagnostics.Keys sorts Go map keys; upstream JSON.parse
//     preserves insertion order. Hosts passing a map instead of ordered JSON
//     can therefore see a different key order in the diagnostic (the parser
//     itself preserves order when handed a parsed jsObject or JSON string).
//   - CreateSemanticAlgorithm rejects a nil EmbedFunc up front with
//     ErrSemanticEmbedRequired; upstream would fail later, at the first score
//     call, with a TypeError.
//
// Wire-specific notes:
//   - Wire bodies follow JSON.parse/JSON.stringify semantics: ParseWireJSON
//     returns the ordered model (jsObject/jsArray) so object key insertion
//     order, shortest round-trip numbers and unknown fields survive exactly.
//     BiliMessage sidecars must be stored on CoreMessage as encoding/json
//     values (map[string]any/[]any) to interoperate with the rest of the
//     package; a sidecar that arrives as a plain Go map is re-emitted with
//     sorted keys, while the parse→rebuild path (ordered input) is byte-exact.
//   - JavaScript `undefined` has no Go value. Wire inputs are JSON, so the
//     distinction only matters for malformed shapes: e.g. a
//     function_call_output item whose `output` field is absent yields "" where
//     upstream carries undefined into the seed as "undefined". Valid wire JSON
//     never hits this.
//   - The codecs return an empty projection for a body with no messages/input
//     array where upstream would throw a TypeError; malformed input is
//     tolerated, not rejected.
//   - RefOfPieceCore scans byRef in sorted-key order (upstream Object.entries
//     insertion order). A ref map with more than one ref bound to the same
//     message id could resolve differently; that state is not produced by the
//     kernel.
//   - SubagentNamespace is the upstream convenience singleton: its anchor map
//     has the same process-wide, unsynchronized lifetime as the TS module
//     global. Hosts needing isolation use CreateSubagentNamespaces.
//   - kernel/src/wire has no SSE/stream codec. "Stream" shapes are covered the
//     way upstream covers them: assembled tool-call arguments feeding
//     FindCompressCallsCore / CompressToolArgs, and the mirror constructors
//     that rebuild what a host replays after a restart.
//
// # Deliberate omissions
//
//   - persist/ and panel/ are out of scope. Everything else in kernel/src is
//     ported (not stubbed) — including wire/ (wire_*.go), the absorb host lane,
//     the crush crushers/registry and the
//     report/cache-report/rebuild/handoff/packs/rules modules.
//   - compress-tools.ts' static wire-schema object literals (COMPRESS_TOOL_OPENAI,
//     DECOMPRESS/SEARCH/STATUS/CACHE/BLOCK-OP *_TOOL_* tables and their
//     Responses variants) are adapter-owned presentation data and are omitted;
//     no adapter in this repository consumes them. The tool-name constants,
//     text trigger tags, COMPRESS_PARAMETERS/TOOL, parser and all prompt
//     builders are ported byte-for-byte.
//   - restampRefsToLedger IS ported (not stubbed); it is exercised by tests for
//     kept/restamped/rehomed/BLOCKED/superseded and #5196 slot retirement.
//   - createBpeTokenizer: upstream requires @anthropic-ai/tokenizer lazily,
//     but the kernel package has ZERO runtime dependencies (kernel/package.json
//     has no dependencies field), so that branch is unreachable and the only
//     live upstream behavior is the defaultCountTokens fallback. The Go port
//     returns DefaultCountTokens, which is therefore exact parity, not an
//     approximation. The upstream BPE_SIZE_GUARD (100,000 chars) is dead code
//     until a BPE counter is wired in.
//
// # Preflight slice (proxy src/)
//
// The preflight compression planner is a PROXY module (billion-context src/,
// v0.1.216), not kernel source: it sits above the kernel and drives folds from
// the proxy's request lane. This package ports it as a faithful Go slice:
//
//	src/preflight.ts                 preflight.go, preflight_extract.go,
//	                                 preflight_client.go, preflight_loop.go
//	src/external-summary.ts          external_summary.go
//	src/external-summary-settings.ts external_summary_settings.go
//	                                 (expanded-shape parser + endpoint guards)
//	src/external-summary-credentials.go external_summary_credentials.go
//	src/external-summary-http.ts     external_summary_http.go
//	src/external-summary-runtime.ts  external_summary_runtime.go
//	src/external-summary-surface.ts  external_summary_surface.go
//	                                 (messageTimestampSections subset)
//	src/external-summary-marker.ts   external_summary_marker.go
//	src/{dead-ranges,text-safe,sse-util,image-note,store,util,session,
//	     fold-reconcile,codex-compact,fetch-util,upstream-fail}.ts
//	                                 preflight_support.go (used subset)
//
// Exported API (TS -> Go):
//
//	MAX_PREFLIGHT_ROUNDS            MaxPreflightRounds
//	MAX_SUMMARY_CALLS_PER_PREFLIGHT MaxSummaryCallsPerPreflight
//	NET_SHRINK_TOLERANCE            NetShrinkTolerance
//	BILLING_ATTRIBUTION_PREFIX      BillingAttributionPrefix
//	estimateCoreMessages            EstimateCoreMessages
//	estimateRawBodyTokens           EstimateRawBodyTokens
//	estimateRawBodyBreakdown        EstimateRawBodyBreakdown
//	estimateCoreMessagesUpper       EstimateCoreMessagesUpper
//	estimateCoreMessagesUpperBytes  EstimateCoreMessagesUpperBytes
//	measureCoreTextDuplication      MeasureCoreTextDuplication
//	describeCoreTextDuplication     DescribeCoreTextDuplication
//	splitSummaryContent             SplitSummaryContent
//	summaryPayload                  SummaryPayload
//	extractSummaryFromSse           ExtractSummaryFromSse
//	extractSummaryText              ExtractSummaryText
//	emptySummaryIsSizeDriven        EmptySummaryIsSizeDriven
//	isDeterministicEmptyCompletion  IsDeterministicEmptyCompletion
//	diagnoseEmptySummary            DiagnoseEmptySummary
//	deterministicDigest             DeterministicDigest
//	preflightCompress               PreflightCompress
//	extractBillingAttributionBlock  ExtractBillingAttributionBlock
//	isCredentialShapeRejection      IsCredentialShapeRejection
//	describing external batches     DescribeExternalSummaryFailure
//	summaryLengthBudgetClause       SummaryLengthBudgetClause
//	ExternalSummaryExecutor         ExternalSummaryExecutor (+ New...)
//	execute/executeBatch            Execute / ExecuteBatch
//	SummaryAbortError/source        SummaryAbortError, SummaryAbortSourceOf
//	parseExternalSummarySettings    ParseExternalSummarySettings
//	validSummaryCredentialName      ValidSummaryCredentialName
//	SummaryCredentialStore          SummaryCredentialStore (+ Resolve/Status/Set)
//	createSummaryHttpCandidate      CreateSummaryHTTPCandidate
//	isOpenCodeGoTarget              IsOpenCodeGoTarget
//	ConfiguredSummaryPlan           ConfiguredSummaryPlan
//	configuredSummaryPlan           ConfiguredSummaryPlanFromRail
//	newExternalCallId               NewExternalCallID
//	isExternalSummaryBlock          IsExternalSummaryBlock
//	messageTimestampSections        MessageTimestampSections
//	IMAGE_PLACEHOLDER               ImagePlaceholder
//	imagePlaceholders(ForSummary)   ImagePlaceholders / ImagePlaceholdersForSummary
//	safePrefix/safeSuffix           SafePrefix / SafeSuffix
//	bufferedSseEvents               BufferedSseEvents
//	dead-ranges helpers             ParseStructuralEmptyVerdict / RecordDeadRange /
//	                                DeadSkipKeys / FilterDeadCompressibleRanges
//	applyAbsorbView                 ApplyAbsorbView
//	lastCompressSuffix              LastCompressSuffix
//	epochConfirmPending             EpochConfirmPending
//	isCodexClient                   IsCodexClient
//	fetch verdicts/retry math       IsTransientUpstreamError, ReplayMaxAttempts,
//	                                ReplayBackoffMS, SleepWithContext,
//	                                UpstreamHTTPError, TransportError,
//	                                ClassifyUpstreamFailure, IsFailFastUpstreamKind
//	upstream-fail TLS helpers       TLSTrustCodes, IsTLSTrustCode, TLSTrustRemediation
//	util.ts calibration             ApplyEstimateCalibration, CurrentCalibrationFactor
//	decodeImageDims                 DecodeImageDims
//	peekRegistryOutputLimit         PeekRegistryOutputLimit
//
// # Preflight Go seams (all documented on PreflightDeps)
//
//   - Core is the ported CompressionCore (CreateCore), so processTurn and the
//     preview/applyCompression calls run the real kernel state machine; no wire
//     codec is duplicated.
//   - Session is PreflightSession: the proxy Session fields this slice reads
//     (state, metadata, stats, content store, effective CCR, revision epoch,
//     dirty flag). Persistence is host-owned.
//   - ApplyRanges is the stream.ts fold-commit seam (see the PreflightDeps
//     comment and the golden test's internal-lane implementation). The full
//     stream.ts module (receipts, loop breakers, cache ledger, subagent
//     mirroring, persistence side effects) is out of scope.
//   - HTTP is the egress seam (HTTPDoer): preflight and external-summary
//     candidates build the exact request bytes, and a scripted transport
//     replays them in tests. The default implementation is net/http.
//   - Now/Sleep are deterministic clock/timer seams; DumpSummaryRejection is
//     the error-dump.ts file sink; ReplayMaxAttempts/ReplayBaseDelayMS override
//     the fetch-util knobs without environment variables.
//   - ExternalSummary accepts any ExternalSummaryPlan, so a host (or a golden
//     test) can inject a scripted plan; ConfiguredSummaryPlan is the production
//     implementation built from the expanded request-rail settings.
//   - RegistryOutputLimit is the models.dev snapshot seam: the registry
//     snapshot/loader is not ported, so nil means "no known output ceiling"
//     (the 32k default applies). Hosts may install a host-aware lookup.
//   - Message timestamps: messageTimestampSections reads
//     BILI_MESSAGE_TIMESTAMPS with the upstream default (absent => ON, "0" =>
//     OFF); the proxy's config-file tier is out of scope.
//
// # Preflight parity gaps (documented, not accidental)
//
//   - stream.ts applyRanges is a seam, not a port (see above). Golden tests
//     implement its observable internal-lane contract: kernel apply, #3322
//     coverage monotonicity, #2748 net-shrink gate, state/stat commit. Log
//     lines, receipts, loop-guard ledgers, cache-report metadata, block-content
//     caching and subagent mirrors are host concerns.
//   - The proxy's Session object carries many more fields; only the read/written
//     subset above exists. markDirty is replaced by PreflightSession.Dirty.
//   - config.ts / paths.ts / logger.ts / private-host config-file tiers /
//     upstream-proxy dispatcher are not ported. Credentials default to
//     BILI_SUMMARY_CREDENTIALS_FILE or `~/.bili.json.summary-credentials.json`;
//     private-HTTP admission reads only BILI_ALLOW_PRIVATE_HTTP_PROVIDERS.
//   - external-summary-surface.ts' other exports (external-summary mode notes,
//     auto-fold gating/backoff, tool-surface schema rewriting) belong to the
//     proxy UI/tool lane and are omitted; only messageTimestampSections and
//     EXTERNAL_SUMMARY_NOTE are ported.
//   - external-summary-compress.ts (applyConfiguredCompression, the model-tool
//     path) is NOT ported: it needs stream.ts applyRanges and proxy-tool-result.
//     Preflight's own summary lane does not traverse it.
//   - external-summary-settings.ts' config-file chain parsers
//     (parseExternalSummaryChain / expandExternalSummaryChain[Tolerant]) and
//     credential auditing are omitted; callers supply the expanded settings.
//   - fetchWithTimeout's undici timers, CA bundle, proxy dispatcher and body
//     streaming are replaced by the HTTPDoer contract; the default net/http
//     transport sets no per-request idle timer (ctx cancellation still applies).
//   - The summary-candidate Retry-After parser accepts seconds and RFC-1123
//     HTTP dates only; JavaScript's Date.parse accepts more formats.
//   - preflight's fractional calibrated token values are rounded when passed to
//     processTurn's integer TokenCount field (upstream passes the raw number);
//     result payloadEstimate/savedTokens stay float64, matching JS.
//   - refNum follows block-map.ts' first-number read; TS preflight strips every
//     non-digit. For mNNNNN/bN refs the two agree.
//   - ExternalSummaryExecutor's pool is a mutex-guarded FIFO with abortable
//     waiters and the same dynamic scope sizing; pool waiter wake order is not
//     observable in results.
//   - summaryAbortSource is read from context.Cause (Go) rather than
//     AbortSignal.reason; the three source strings are identical.
//
// # Proxy session layer
//
// The proxy session layer from the billion-context checkout is ported above the
// kernel:
//
//	src/session.ts            session.go, session_pool.go
//	src/compress-settings.ts  compress_settings.go
//	src/session-gc.ts         session_gc.go
//	src/session-id.ts         session_id.go (+ the claude-lane-token and
//	                          wire-client registry slices it imports)
//	src/session-resolve.ts    session_resolve.go, affinity_neutral.go
//	src/session-self-heal.ts  session_self_heal.go
//	src/subagent-sessions.ts  subagent_sessions.go
//	src/affinity-persist.ts   affinity_persist.go, affinity_chain.go
//	src/order-persist.ts      order_persist.go
//	src/prefix-affinity.ts    the chainContinues/importSnapshot/
//	                          exportSnapshot subset in affinity_chain.go
//
// Exported session-layer API (TypeScript -> Go), selected:
//
//	Session / SessionMeta / SessionStats / SessionTransient
//	LazyBlockContents, lazyMetadata, lazyContentStore
//	                           LazyBlockContents, LazyMetadata,
//	                           LazyContentStore (explicit wrappers: Go has no
//	                           transparent Proxy; failures panic like the
//	                           upstream throw)
//	createSession/getSession/... CreateSession, GetSession, PeekSession,
//	                           PublishForkSession, InitSessions, MarkDirty,
//	                           ReleaseInFlight, WithSessionLock, ...
//	sessionWeight/resident*    SessionWeight, ResidentBreakdown,
//	                           MemoryReportOf, ResidentPressureOf
//	storeEffectiveConfig/...   StoreEffectiveConfig, EffectiveConfig
//	staleSmallAnchorFallback/... StaleSmallAnchorFallback,
//	                           UsageAnchorCycleStale, EvidenceInputBaseline,
//	                           StatusInputBaseline, DisplayContextBest
//	nudgeStampsOf/rejectNudge/... NudgeStampsOf, RestoreNudgeStamps,
//	                           RejectNudge, ReleaseNudgeHold
//	postRebuildAnchor family   Set/Tick/ClearPostRebuildAnchor,
//	                           PostRebuildAnchorTokens
//	aborted/truncated notes    NoteAbortedTurn, AbsorbAbortedTurnGrowth,
//	                           NoteTruncatedUpstream, TruncatedUpstreamOf
//	detectUnannouncedHistoryRewrite / foldCoverage / coveredRealHistoryIds
//	                           DetectUnannouncedHistoryRewrite,
//	                           FoldCoverageOf, CoveredRealHistoryIDs
//	compactArchive family      ResetSessionCompression,
//	                           Mark/ReconcileNativeCompactionBoundary,
//	                           MarkCompactionBoundary, ApplyCompactionArchive,
//	                           ReapDestroyedSubstrate, ReserveRefsThrough
//	resolveContextLimitValue/mergeCompress/resolveCompress/
//	applyCompressSettings/resolveRequestConfig ... same Go names
//	gcConfigFromEnv/viewFromParsed/contentStoreTokens/isGcEligible
//	                           GCConfigFromEnv, ViewFromParsed,
//	                           ContentStoreTokens, IsGcEligible (+ a pure
//	                           DecideSessionGc / DecideOrphanCompanion planner)
//	conversationHeaderSource/... ConversationHeaderSource,
//	                           ClientConversationHeader, CodexTurnIdentityOf,
//	                           ResolveRelayAffinityPck, PreferPromptCacheKeyIdentity,
//	                           ClaudeSubagentAgentID/Split, ...
//	resolveSessionOrder/...    ResolveSessionOrder, PersonaConversationOrder,
//	                           OrderSnapshot, ApplyOrderSnapshot
//	evaluateSelfHealRound/...  EvaluateSelfHealRound, NudgeSuppressed,
//	                           PluginLaneDegraded, PluginLaneRestore, ...
//	subagentSessionsOf/...     SubagentSessionsOf, CaptureSubagentSessionIds,
//	                           SyncSubagentSessions, AttachSubagentSessions
//	affinity/order snapshot codecs
//	                           Parse/Merge/Normalize/EncodeAffinitySnapshot*,
//	                           Parse/Merge/Normalize/EncodeOrderSnapshot*
//
// # Session-layer Go seams
//
//   - SessionStore (SetSessionStore) is src/persist.ts: LoadSync/ScheduleSave/
//     FlushSync/FlushAll/PersistForkSession/HasPending, plus the optional
//     SessionBootStore.Boot. A nil store behaves like store.enabled === false.
//   - ConfigFileEpoch / LiveFileOverlayConfig / DurableMessageToolPaths /
//     WithDurableProtection are the config-file and durable-message-guard
//     hooks effectiveConfig consults.
//   - SessionLogger, SessionResolveLog, ScheduleOrderPersist are the log and
//     debounce seams; functions without an explicit LogFunc parameter use them.
//   - SelfHealNowMillis / SessionResolveNowMillis are deterministic clocks;
//     the nudge/truncation/anchor APIs also expose ...At variants.
//   - ExtraPackSources is the host-shipped pack registry slot (#5319 ordering).
//   - PckKeyAbated / RecordPckAblation are the prompt_cache_key ablation table
//     the host's A/B egress seam feeds.
//   - GCConfigFromEnv uses os.LookupEnv; ResolveGCConfig(lookup, settings)
//     accepts a host-provided lookup for the env>file>default tier.
//
// # Session-layer parity gaps (documented, not accidental)
//
//   - persist.ts's store implementation (atomic writes, debounce timers,
//     unified kv_store RMW, migrations, filesystem/DB backends) is host code.
//     The session pool, markDirty and flush all go through SessionStore.
//   - Async twins (getSessionAsync, publishForkSession's DB existence probe,
//     initSessions' boot await, flushAllSessions, withSessionLock_async) are
//     synchronous because the Go store contract is synchronous: no promise
//     single-flight map is needed. WithSessionLock uses a mutex and an
//     error-returning callback (upstream returns a generic value).
//   - Go has no transparent Proxy/WeakSet: lazy block contents/metadata/content
//     store are explicit types whose accessors panic with the upstream
//     "refusing the thinned view" message when re-materialization fails.
//     Session.Metadata stays a plain map, so buildRecord/state persistence can
//     walk it; isDroppedMetadata/contentStore become wrapper methods.
//   - deepSizeOf estimates the Go representation with the upstream constants
//     (string 32+2/UTF-16 unit, object 64+16/field, map entry 32, array item
//     8); it is deterministic and revision-cached but is not V8 heap-byte
//     parity. residentBreakdown's columns still sum to total.
//   - effectiveConfig stores a typed Go Config in session.metadata. The proxy
//     persists a camelCase JSON projection; a host reloading TS-era session
//     files must decode that projection into Config first (the kernel Config
//     carries no JSON tags by design).
//   - The external-summary chain parser/expander (external-summary-settings.ts
//     chain syntax) is out of scope: settings.externalSummary is carried as
//     `any` and ApplyCompressSettingsKeepingExternal preserves a caller-held
//     value. Durable-message-guard defaults (`durable/*`) are host policy in
//     WithDurableProtection.
//   - session-gc.ts's filesystem sweep is not ported: the parsed view, the
//     companion token footprint, the age/size gate, the suffix lookup and the
//     remove/keep decisions ARE ported (the golden test replays the sweep over
//     a temp tree). Image-spill directory naming (image-restore.ts) is host
//     policy.
//   - prefix-affinity.ts's full resolver (adoption rungs, lineage, simhash
//     sketches) is not ported; AffinityChainStore provides chainContinues,
//     import/export and the LRU cap. Neutral fingerprints therefore carry no
//     sketches.
//   - turn-separator.ts: only IsResponsesTurnSeparatorID is ported (the
//     coverage filter); scrub/without helpers belong to the host lane.
//   - order-persist's byte budget measures JSON.stringify length with the
//     port's JS-compatible stringifier; object key order is sorted where JS
//     preserves insertion order (same byte count).
//   - NormalizeUpstreamOriginURL implements util.ts's URL-origin normalization;
//     the older NormalizeUpstreamOrigin in preflight_support.go only trims and
//     is kept for its existing callers. URL parsing differences from the WHATWG
//     URL parser are limited to default-port stripping and IDNA normalization
//     (Go net/url keeps an explicit :443 and does not punycode non-ASCII hosts).
//   - NeutralTurns cannot distinguish an explicit JSON null tool-result
//     content from an absent one (the upstream `content === undefined ? "" :
//     canon(content)` branch); Go nil maps to "".
//   - sessionSuffixLookup reverses runes rather than UTF-16 code units; for
//     ASCII/namespaced session paths (the only shape the store writes) the two
//     are identical.
//
// # Session-layer testing
//
// testdata/compress_settings.json (gen/compress_settings.mts) pins
// resolveContextLimitValue, mergeCompress, resolveCompress, hasCompressSettings,
// applyCompressSettings field mapping, resolveRequestConfig and
// resolveAbsorbSettings. testdata/session_layer.json (gen/session_layer.mts)
// pins effective-config stamping/staleness, status baselines and
// displayContextBest, nudge stamps/reject/release, post-rebuild anchors,
// aborted-turn/truncated notes, diagnostics, the self-heal round matrix and
// wire probes, session-id header precedence and transforms, the resolve rung
// matrix (claim/continue/reanchor/derived-aux/derived-task/derived-persona,
// lane tokens, msgid rescue), subagent capture/sync/attach, GC views/eligibility
// /config/sweep, and the affinity/order snapshot surfaces. The generators pin
// Date.now and point BILI_CONFIG_FILE at a nonexistent path.
//
// # Preflight testing
//
// testdata/preflight.json is generated by testdata/gen/preflight.mts against
// the real proxy modules (see testdata/gen/README.md, including the node_modules
// stubs/fetch shim this checkout needs). It covers: payload bytes for all four
// protocols (stream/max-output/codex/billing/window variants), splitSummaryContent
// including astral boundaries, estimators/duplication, deterministic digests,
// SSE/JSON extraction and empty-summary diagnosis, settings validation,
// summaryLengthBudgetClause/describeExternalSummaryFailure, nine end-to-end
// preflightCompress scenarios (all four protocols, SSE, 400 stream probe,
// transient empty retry, deterministic dead-probe, external batch lane,
// emergency digest) with EXACT request bytes/state/result, the HTTP candidate
// request/retry matrix, and executor outcomes. Go golden tests in
// preflight_golden_test.go compare those byte-for-byte.
package acp

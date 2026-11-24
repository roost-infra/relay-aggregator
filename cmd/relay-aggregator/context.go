package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	contextstore "github.com/JingxuanC/relay-aggregator/internal/context/store"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize/registry"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	storagepostgres "github.com/JingxuanC/relay-aggregator/internal/storage/postgres"
)

// engineConfigFrom maps the YAML configuration onto the engine's resolved
// configuration. The two types are intentionally separate so the engine does
// not depend on the config package.
func engineConfigFrom(c config.ContextCompressionConfig) engine.ContextCompressionConfig {
	// The engine treats a nil savings share as "use the documented default".
	// Copy the scalar so the pointer does not alias the caller's struct.
	savingsShareBPS := c.SavingsShareBPS
	return engine.ContextCompressionConfig{
		Enabled:                  c.Enabled,
		Shadow:                   c.Shadow,
		MinInputTokens:           c.MinInputTokens,
		MaxInputTokens:           c.MaxInputTokens,
		ContextWindow:            c.ContextWindow,
		Models:                   append([]string(nil), c.Models...),
		BillingMode:              c.BillingMode,
		SavingsShareBPS:          &savingsShareBPS,
		CanaryPct:                c.CanaryPct,
		SessionHeader:            c.SessionHeader,
		RedisSecretRef:           c.RedisSecretRef,
		PostgresSecretRef:        c.PostgresSecretRef,
		StoreTTL:                 c.StoreTTL,
		MaxRounds:                c.MaxRounds,
		CompressionModel:         c.CompressionModel,
		GrowthFloorTokens:        c.GrowthFloorTokens,
		GrowthCapTokens:          c.GrowthCapTokens,
		GrowthRatio:              c.GrowthRatio,
		GrowthEffectiveFloor:     c.GrowthEffectiveFloor,
		MinGrowthFloorTokens:     c.MinGrowthFloorTokens,
		FillFloorPct:             c.FillFloorPct,
		MaxContextLimitPct:       c.MaxContextLimitPct,
		EmergencyThresholdPct:    c.EmergencyThresholdPct,
		MinContextLimitPct:       c.MinContextLimitPct,
		MinPressureBenefitTokens: c.MinPressureBenefitTokens,
		MinCompressRangeChars:    c.MinCompressRangeChars,
		IdleSuppressRounds:       c.IdleSuppressRounds,
		IdleSuppressCap:          c.IdleSuppressCap,
		CooldownTurns:            c.CooldownTurns,
		PreserveRecentMessages:   c.PreserveRecentMessages,
		PreserveRecentTokens:     c.PreserveRecentTokens,
		MaxSummaryTokens:         c.MaxSummaryTokens,
		MaxCompressionRatio:      c.MaxCompressionRatio,
		MaxBlocks:                c.MaxBlocks,
		ProtectedTools:           append([]string(nil), c.ProtectedTools...),
		Timezone:                 c.Timezone,
		CacheAware: &engine.CacheAwareConfig{
			Enabled:              c.CacheAware.Enabled,
			CacheReadPriceRatio:  c.CacheAware.CacheReadPriceRatio,
			CacheWritePriceRatio: c.CacheAware.CacheWritePriceRatio,
			OutputPriceRatio:     c.CacheAware.OutputPriceRatio,
			ExpectedTurns:        c.CacheAware.ExpectedTurns,
			MinSavingTokens:      c.CacheAware.MinSavingTokens,
			MinSavingRatio:       c.CacheAware.MinSavingRatio,
			MaxCacheLossRatio:    c.CacheAware.MaxCacheLossRatio,
		},
		NudgeDecision: &engine.NudgeDecisionConfig{
			Enabled:     c.NudgeDecision.Enabled,
			MaxAttempts: c.NudgeDecision.MaxAttempts,
			Timeout:     c.NudgeDecision.Timeout,
			MaxTokens:   c.NudgeDecision.MaxTokens,
			Fallback:    c.NudgeDecision.Fallback,
		},
		SessionAffinity: &engine.SessionAffinityConfig{
			Enabled:  c.SessionAffinity.Enabled,
			ChainTTL: c.SessionAffinity.ChainTTL,
		},
		Preflight: &engine.PreflightConfig{
			Enabled:       c.Preflight.Enabled,
			TargetPct:     c.Preflight.TargetPct,
			WallPct:       c.Preflight.WallPct,
			BatchRanges:   c.Preflight.BatchRanges,
			MinGainTokens: c.Preflight.MinGainTokens,
			MaxRounds:     c.Preflight.MaxRounds,
			Timeout:       c.Preflight.Timeout,
			LatencyBudget: c.Preflight.LatencyBudget,
			SummaryProvider: engine.SummaryProviderConfig{
				Enabled:        c.Preflight.SummaryProvider.Enabled,
				Protocol:       c.Preflight.SummaryProvider.Protocol,
				BaseURL:        c.Preflight.SummaryProvider.BaseURL,
				Model:          c.Preflight.SummaryProvider.Model,
				APIKeyEnv:      c.Preflight.SummaryProvider.APIKeyEnv,
				Timeout:        c.Preflight.SummaryProvider.Timeout,
				FallbackToMain: c.Preflight.SummaryProvider.FallbackToMain,
				Price: engine.SummaryProviderPrice{
					Currency:            c.Preflight.SummaryProvider.Price.Currency,
					InputPerMillion:     c.Preflight.SummaryProvider.Price.InputPerMillion,
					OutputPerMillion:    c.Preflight.SummaryProvider.Price.OutputPerMillion,
					CacheReadPerMillion: c.Preflight.SummaryProvider.Price.CacheReadPerMillion,
				},
			},
		},
	}
}

// initContextCompression wires the optional engine. A store failure is not
// fatal: the process falls back to the in-memory store (with a warning) because
// compression is additive to the relay's core function.
func (s *stack) initContextCompression(ctx context.Context, cfg *config.Config, userPreferences bool, logger observability.Logger) {
	if !cfg.ContextCompression.Enabled && !userPreferences {
		return
	}
	var store session.Store
	// pgDSN is set only when the context store really runs on PostgreSQL; the
	// calibration store must then share the same database so a single migration
	// pass provisions both.
	var pgDSN string
	ref := cfg.ContextCompression.PostgresSecretRef
	if ref == "" && cfg.Storage.Backend == config.StorageBackendPostgres {
		ref = cfg.Storage.PostgresDSNSecretRef
	}
	if ref != "" {
		dsn, err := resolveEnvironmentSecret(ref)
		if err != nil {
			logger.Log(ctx, observability.LevelWarn, "context compression postgres disabled", observability.Fields{
				Status: "context_store_unavailable", ErrorCode: "secret_unavailable",
			})
		} else {
			if cfg.Storage.Backend != config.StorageBackendPostgres || ref != cfg.Storage.PostgresDSNSecretRef {
				// A dedicated context DSN must own its schema migration.
				migrator, migErr := storagepostgres.New(ctx, dsn)
				if migErr == nil {
					migErr = migrator.Migrate(ctx)
					migrator.Close()
				}
				if migErr != nil {
					err = fmt.Errorf("migrate context schema: %w", migErr)
				}
			}
			if err == nil {
				pg, pgErr := contextstore.NewPostgres(ctx, dsn)
				if pgErr != nil {
					err = pgErr
				} else {
					store = pg
					pgDSN = dsn
					s.closeFns = append(s.closeFns, pg.Close)
				}
			}
			if err != nil {
				logger.Log(ctx, observability.LevelWarn, "context compression postgres unavailable", observability.Fields{
					Status: "context_store_unavailable", ErrorCode: "postgres_unavailable",
				})
			}
		}
	}
	if store == nil {
		store = contextstore.NewMemory()
		if cfg.Storage.Backend != config.StorageBackendMemory {
			logger.Log(ctx, observability.LevelWarn, "context compression using in-memory store", observability.Fields{
				Status: "context_store_memory",
			})
		}
	}
	tokenizer := s.initTokenizer(ctx, cfg, logger, pgDSN)
	// The same adapter persists anonymous-affinity chains: both the memory and
	// Postgres stores implement session.ChainStore, so affinity survives with
	// exactly the durability of conversation state.
	var chains session.ChainStore
	if candidate, ok := store.(session.ChainStore); ok {
		chains = candidate
	}
	engineConfig := engineConfigFrom(cfg.ContextCompression)
	engineConfig.Enabled = true
	compressionEngine, err := engine.New(engine.Deps{
		Config:    engineConfig,
		Store:     store,
		Chains:    chains,
		Tokenizer: tokenizer,
		Observer:  contextLogObserver{logger: logger},
	})
	if err != nil {
		logger.Log(ctx, observability.LevelError, "context compression engine disabled", observability.Fields{
			Status: "context_engine_invalid", ErrorCode: "invalid_configuration",
		})
		return
	}
	s.contextEngine = compressionEngine
	logger.Log(ctx, observability.LevelInfo, "context compression enabled", observability.Fields{
		Status: "context_engine_ready",
		Result: cfg.ContextCompression.BillingMode,
	})
}

// initTokenizer builds the model-family tokenizer registry. It is
// best-effort: a bad registry configuration disables model-family counting and
// the engine keeps the legacy heuristic (logged), because tokenizer precision is
// additive to the relay's core function.
//
// A PostgreSQL calibration store is used when the context store is PostgreSQL;
// otherwise (and on any store failure) calibration is in-memory. Nothing here
// contacts the network: tiktoken encodings load lazily and the optional warm-up
// runs in the background.
func (s *stack) initTokenizer(ctx context.Context, cfg *config.Config, logger observability.Logger, pgDSN string) engine.Tokenizer {
	if !cfg.Tokenizer.Enabled {
		logger.Log(ctx, observability.LevelInfo, "tokenizer registry disabled", observability.Fields{
			Status: "tokenizer_disabled",
		})
		return nil
	}
	var calibration registry.CalibrationStore = registry.NewMemoryCalibrationStore()
	if pgDSN != "" {
		pgCalibration, err := registry.NewPostgresCalibrationStore(ctx, pgDSN)
		if err != nil {
			logger.Log(ctx, observability.LevelWarn, "tokenizer calibration store unavailable", observability.Fields{
				Status: "tokenizer_calibration_memory", ErrorCode: "postgres_unavailable",
			})
		} else {
			calibration = pgCalibration
			s.closeFns = append(s.closeFns, pgCalibration.Close)
		}
	}
	compressor, err := buildTokenizerRegistry(ctx, tokenizerDeps{
		Config: cfg.Tokenizer,
		// Persistence is best-effort; the wrapper reports the first write
		// failure so a broken calibration store is visible in logs.
		Calibration:      &loggingCalibrationStore{inner: calibration, logger: logger},
		Logger:           logger,
		GeminiConfigured: geminiConfigured(),
		Warm:             true,
	})
	if err != nil {
		logger.Log(ctx, observability.LevelError, "tokenizer registry disabled", observability.Fields{
			Status: "tokenizer_invalid", ErrorCode: "invalid_configuration",
		})
		return nil
	}
	logger.Log(ctx, observability.LevelInfo, "tokenizer registry enabled", observability.Fields{
		Status: "tokenizer_ready",
		Result: cfg.ContextCompression.BillingMode,
	})
	return compressor
}

// contextLogObserver maps engine events onto the relay's allowlisted logger.
// It emits identifiers and counters only; prompt text and summaries never reach
// this layer.
type contextLogObserver struct {
	logger observability.Logger
}

func (o contextLogObserver) ObserveContextCompression(event engine.Event) {
	if o.logger == nil {
		return
	}
	level := observability.LevelDebug
	switch event.Kind {
	case engine.EventFailOpen:
		level = observability.LevelWarn
	case engine.EventSettled, engine.EventShadow, engine.EventDirective:
		level = observability.LevelInfo
	case engine.EventTool:
		if event.Error != "" {
			level = observability.LevelWarn
		}
	case engine.EventPrepared:
		if strings.HasPrefix(event.Result, "snapshot_") || strings.HasPrefix(event.Result, "reconcile:") || strings.HasPrefix(event.Result, "cache_aware") || strings.HasPrefix(event.Result, "preflight_") || event.Result == "fold_reuse" || event.Result == "fold_skipped_output_budget" {
			level = observability.LevelInfo
		}
		// Prefix diagnostics are opt-in: every rendered main body emits one, and
		// a live session renders several per turn. CONTEXT_DEBUG_PREFIX=1 lifts
		// them from debug to info for the cache-prefix investigation.
		if strings.HasPrefix(event.Result, "prefix_") && os.Getenv("CONTEXT_DEBUG_PREFIX") != "" {
			level = observability.LevelInfo
		}
		if event.Result == "prefix_seam_match" || event.Result == "prefix_seam_mismatch" {
			level = observability.LevelInfo
		}
	}
	errorCode := event.Error
	if event.SnapshotReason != "" {
		errorCode = event.SnapshotReason
	}
	compressionStatus := string(event.Kind)
	if event.ReconcileKind != "" {
		compressionStatus = "reconcile:" + event.ReconcileKind
	}
	if event.SnapshotReason != "" {
		compressionStatus = "snapshot"
	}
	var directivePresent *bool
	directivePlacement := ""
	if event.Kind == engine.EventDirective {
		present := event.DirectivePresent
		directivePresent = &present
		directivePlacement = event.Result
	}
	o.logger.Log(context.Background(), level, "context compression", observability.Fields{
		RequestID:                event.RequestID,
		Model:                    event.Model,
		Status:                   event.Result,
		ErrorCode:                errorCode,
		Result:                   event.Tool,
		BillableInputTokens:      event.BillableInputTokens,
		UpstreamInputTokens:      event.UpstreamInputTokens,
		CompressionRounds:        event.Rounds,
		CompressionSavedTokens:   event.TokensSaved,
		BillingMode:              billingModeForLog(event),
		CompressionStatus:        compressionStatus,
		TokenizerSource:          event.TokenizerSource,
		TokenizerConfidence:      event.TokenizerConfidence,
		TokenizerFactor:          event.TokenizerFactor,
		BillingFallback:          event.BillingFallback,
		DirectivePresent:         directivePresent,
		DirectivePlacement:       directivePlacement,
		ContextBodyBytes:         event.BodyBytes,
		InjectedTools:            event.InjectedToolNames,
		TriggerDecision:          event.TriggerDecision,
		TriggerReason:            event.TriggerReason,
		TriggerGrowth:            event.TriggerGrowth,
		TriggerBaseline:          event.TriggerBaseline,
		TriggerPending:           event.TriggerPending,
		TriggerIdle:              event.TriggerIdleRounds,
		TriggerSuppressed:        event.TriggerSuppressed,
		DecisionLadder:           event.DecisionLadder,
		DecisionFallback:         event.DecisionFallback,
		FoldReused:               event.FoldReused,
		CacheLossUnits:           event.OneTimeCostUnits,
		CacheSavingUnits:         event.ExpectedSavingUnits,
		BreakevenTurns:           event.BreakevenTurns,
		PrefixHash:               event.PrefixHash,
		FullPrefixHash:           event.FullPrefixHash,
		StableMessages:           event.StableMessages,
		TotalMessages:            event.TotalMessages,
		CacheMarkPositions:       event.CacheMarkPositions,
		SystemCached:             event.SystemCached,
		ToolsCached:              event.ToolsCached,
		ClientMaxTokens:          event.ClientMaxTokens,
		RequiredOutputTokens:     event.RequiredOutputTokens,
		FoldSeamCompared:         event.FoldSeamCompared,
		FoldSeamStable:           event.FoldSeamStable,
		FoldSeamStableMessages:   event.FoldSeamStableMessages,
		FoldSeamFirstDiff:        event.FoldSeamFirstDiff,
		FoldSeamRole:             event.FoldSeamRole,
		FoldSeamFoldBytes:        event.FoldSeamFoldBytes,
		FoldSeamReuseBytes:       event.FoldSeamReuseBytes,
		FoldSeamShared:           event.FoldSeamShared,
		FoldSeamFoldMarks:        event.FoldSeamFoldMarks,
		FoldSeamReuseMarks:       event.FoldSeamReuseMarks,
		PreflightEvaluated:       event.PreflightEvaluated,
		PreflightRound:           event.PreflightRound,
		PreflightRanges:          event.PreflightRanges,
		PreflightPayloadTokens:   event.PreflightPayloadTokens,
		PreflightTargetTokens:    event.PreflightTargetTokens,
		PreflightSavedTokens:     event.PreflightSavedTokens,
		PreflightCacheSafe:       event.PreflightCacheSafe,
		PreflightCacheBreaking:   event.PreflightCacheBreaking,
		PreflightInvalidated:     event.PreflightInvalidated,
		PreflightSummaryTokens:   event.PreflightSummaryTokens,
		PreflightEstimatedSaving: event.PreflightEstimatedSaving,
		PreflightResult:          event.PreflightResult,
	})
}

func billingModeForLog(event engine.Event) string {
	if event.Shadow {
		return "shadow"
	}
	return ""
}

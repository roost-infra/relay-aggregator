package acp

// This file ports the proxy (billion-context repo root `src/`) helpers that
// preflight.ts needs but that live outside the kernel port:
//
//   - src/text-safe.ts        SafePrefix / SafeSuffix
//   - src/sse-util.ts         NormalizeSseLineEndings / FinalizeSseLineEndings /
//                             BufferedSseEvents
//   - src/dead-ranges.ts      ParseStructuralEmptyVerdict / RecordDeadRange /
//                             DeadSkipKeys / FilterDeadRanges
//   - src/store.ts            CcrLoopConfig / ContentStoreOf / AdoptContentStore
//   - src/util.ts             ApplyEstimateCalibration / CurrentCalibrationFactor
//   - src/session.ts          LastCompressSuffix
//   - src/fold-reconcile.ts   EpochConfirmPending (the metadata latch only)
//   - src/codex-compact.ts    IsCodexClient (UA detection)
//   - src/fetch-util.ts       verdicts/retry math (UpstreamHTTPError,
//                             IsTransientUpstreamError, ReplayMaxAttempts,
//                             ReplayBackoffMS, SleepWithContext)
//   - src/registry.ts         PeekRegistryOutputLimit seam
//   - src/image-note.ts       IMAGE_PLACEHOLDER + placeholders (the subset the
//                             preflight summary renderer uses)
//   - src/absorb.ts           ApplyAbsorbView (hide + append absorb prompts)
//
// Anything that owns proxy UI/settings/persistence (logger, paths, config
// files, store persistence, stream.ts receipts) is deliberately NOT ported;
// the seams live on PreflightDeps instead (see doc.go).

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"
)

// --- text-safe.ts ---------------------------------------------------------

// SafePrefix is text-safe.ts safePrefix: at most n UTF-16 code units, never
// ending on a lone high surrogate.
func SafePrefix(text string, n int) string {
	units := stringToUTF16(text)
	cut := n
	if cut > len(units) {
		cut = len(units)
	}
	if cut > 0 && cut < len(units) {
		c := units[cut-1]
		if c >= 0xd800 && c <= 0xdbff {
			cut--
		}
	}
	return utf16ToString(units[:cut])
}

// SafeSuffix is text-safe.ts safeSuffix: at most n UTF-16 code units, never
// starting on a lone low surrogate.
func SafeSuffix(text string, n int) string {
	units := stringToUTF16(text)
	cut := len(units) - n
	if cut < 0 {
		cut = 0
	}
	if cut > 0 && cut < len(units) {
		c := units[cut]
		if c >= 0xdc00 && c <= 0xdfff {
			cut++
		}
	}
	return utf16ToString(units[cut:])
}

// stringToUTF16 encodes a Go string as JavaScript's UTF-16 code units.
func stringToUTF16(text string) []uint16 {
	units := make([]uint16, 0, len(text))
	for _, r := range text {
		if r > 0xffff {
			r -= 0x10000
			units = append(units, uint16(0xd800+(r>>10)), uint16(0xdc00+(r&0x3ff)))
			continue
		}
		units = append(units, uint16(r))
	}
	return units
}

// utf16ToString decodes UTF-16 code units the way JavaScript's slice output
// is observed by a consumer that re-encodes it. A lone surrogate cannot be
// represented in a Go string (UTF-8); it is replaced with U+FFFD, the same
// degradation documented for normalizeHead in doc.go.
func utf16ToString(units []uint16) string {
	var builder strings.Builder
	builder.Grow(len(units))
	for i := 0; i < len(units); i++ {
		u := units[i]
		if u >= 0xd800 && u <= 0xdbff && i+1 < len(units) {
			lo := units[i+1]
			if lo >= 0xdc00 && lo <= 0xdfff {
				r := 0x10000 + (rune(u-0xd800) << 10) + rune(lo-0xdc00)
				builder.WriteRune(r)
				i++
				continue
			}
		}
		if u >= 0xd800 && u <= 0xdfff {
			builder.WriteRune(0xfffd)
			continue
		}
		builder.WriteRune(rune(u))
	}
	return builder.String()
}

// utf16Slice is String.prototype.slice(start, end) for a Go string.
func utf16Slice(text string, start int, end int) string {
	units := stringToUTF16(text)
	if start < 0 {
		start = 0
	}
	if end > len(units) {
		end = len(units)
	}
	if start > end {
		start = end
	}
	return utf16ToString(units[start:end])
}

// utf16CodeUnitAt is String.prototype.charCodeAt for a Go string.
func utf16CodeUnitAt(text string, index int) uint16 {
	units := stringToUTF16(text)
	if index < 0 || index >= len(units) {
		return 0
	}
	return units[index]
}

// --- sse-util.ts ----------------------------------------------------------

// NormalizeSseLineEndings mirrors normalizeSseLineEndings: CRLF and lone CR
// become LF, except a trailing lone CR (its partner may arrive next chunk).
func NormalizeSseLineEndings(buf string) string {
	if !strings.Contains(buf, "\r") {
		return buf
	}
	trailingCr := strings.HasSuffix(buf, "\r")
	head := buf
	if trailingCr {
		head = buf[:len(buf)-1]
	}
	head = strings.ReplaceAll(head, "\r\n", "\n")
	head = strings.ReplaceAll(head, "\r", "\n")
	if trailingCr {
		return head + "\r"
	}
	return head
}

// FinalizeSseLineEndings mirrors finalizeSseLineEndings (terminal, whole
// string).
func FinalizeSseLineEndings(buf string) string {
	if !strings.Contains(buf, "\r") {
		return buf
	}
	buf = strings.ReplaceAll(buf, "\r\n", "\n")
	return strings.ReplaceAll(buf, "\r", "\n")
}

// SseEvent is one framed SSE event (event name + joined data fields).
type SseEvent struct {
	Event string
	Data  string
}

// BufferedSseEvents mirrors the bufferedSseEvents generator: parse every
// complete event plus the final residual.
func BufferedSseEvents(text string) []SseEvent {
	events := make([]SseEvent, 0, 8)
	event := ""
	data := make([]string, 0, 2)
	flush := func() {
		if len(data) > 0 {
			events = append(events, SseEvent{Event: event, Data: strings.Join(data, "\n")})
		}
		event = ""
		data = data[:0]
	}
	for _, line := range strings.Split(FinalizeSseLineEndings(text), "\n") {
		if line == "" {
			flush()
			continue
		}
		colon := strings.IndexByte(line, ':')
		field := line
		value := ""
		if colon >= 0 {
			field = line[:colon]
			value = strings.TrimPrefix(line[colon+1:], " ")
		}
		switch field {
		case "event":
			event = value
		case "data":
			data = append(data, value)
		}
	}
	flush()
	return events
}

// --- dead-ranges.ts -------------------------------------------------------

// MaxDeadRanges mirrors MAX_DEAD_RANGES.
const MaxDeadRanges = 64

// DeadRangeEntry is one remembered structural-empty verdict.
type DeadRangeEntry struct {
	Key            string   `json:"key"`
	StartRef       string   `json:"startRef"`
	EndRef         string   `json:"endRef"`
	Blocks         []string `json:"blocks"`
	ActiveSnapshot []string `json:"activeSnapshot"`
}

const deadRangesStorageKey = "preflightDeadRanges"

// ParseStructuralEmptyVerdict mirrors parseStructuralEmptyVerdict. The
// verdict is the raw kernel errors+warnings text (never a truncated render,
// so the named-block list survives intact).
func ParseStructuralEmptyVerdict(verdict string) ([]string, bool) {
	structural := []string{
		"no compressible messages",
		"no new compressible messages",
		"folded nothing — every message in it is already covered by active block(s)",
		"folded nothing — all of its content is protected or filtered",
	}
	matched := false
	for _, marker := range structural {
		if strings.Contains(verdict, marker) {
			matched = true
			break
		}
	}
	if !matched {
		return nil, false
	}
	named := ""
	if index := strings.Index(verdict, "active block(s) "); index >= 0 {
		rest := verdict[index+len("active block(s) "):]
		end := 0
		for end < len(rest) {
			c := rest[end]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ',' || c == ' ' || c == '\t' {
				end++
				continue
			}
			break
		}
		named = strings.TrimRight(rest[:end], " ")
	}
	if named == "" {
		return []string{}, true
	}
	names := []string{}
	for _, part := range strings.Split(named, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			names = append(names, part)
		}
	}
	return names, true
}

func readDeadRangeStore(session *PreflightSession) []DeadRangeEntry {
	if session.Metadata == nil {
		return nil
	}
	raw, ok := session.Metadata[deadRangesStorageKey]
	if !ok {
		return nil
	}
	entries, ok := raw.([]DeadRangeEntry)
	if !ok {
		return nil
	}
	return entries
}

func writeDeadRangeStore(session *PreflightSession, store []DeadRangeEntry) {
	if session.Metadata == nil {
		session.Metadata = map[string]any{}
	}
	session.Metadata[deadRangesStorageKey] = store
	session.Dirty = true
}

func activeBlockIDs(session *PreflightSession) []string {
	if session.State == nil {
		return nil
	}
	ids := make([]string, 0, len(session.State.Blocks))
	for _, block := range session.State.Blocks {
		if block.Active {
			ids = append(ids, block.BlockID)
		}
	}
	sort.Strings(ids)
	return ids
}

// RecordDeadRange mirrors recordDeadRange.
func RecordDeadRange(session *PreflightSession, startRef string, endRef string, namedBlocks []string) {
	key := startRef + ":" + endRef
	store := readDeadRangeStore(session)
	filtered := make([]DeadRangeEntry, 0, len(store)+1)
	for _, entry := range store {
		if entry.Key != key {
			filtered = append(filtered, entry)
		}
	}
	filtered = append(filtered, DeadRangeEntry{
		Key: key, StartRef: startRef, EndRef: endRef,
		Blocks: namedBlocks, ActiveSnapshot: activeBlockIDs(session),
	})
	for len(filtered) > MaxDeadRanges {
		filtered = filtered[1:]
	}
	writeDeadRangeStore(session, filtered)
}

// DeadSkipKeys mirrors deadSkipKeys. Invalidation is snapshot subsumption:
// any previously-active block going away wakes every entry conservatively.
func DeadSkipKeys(session *PreflightSession) map[string]struct{} {
	current := map[string]struct{}{}
	for _, id := range activeBlockIDs(session) {
		current[id] = struct{}{}
	}
	seen := readDeadRangeStore(session)
	kept := make([]DeadRangeEntry, 0, len(seen))
	for _, entry := range seen {
		alive := true
		for _, id := range entry.ActiveSnapshot {
			if _, ok := current[id]; !ok {
				alive = false
				break
			}
		}
		if alive {
			kept = append(kept, entry)
		}
	}
	if len(kept) != len(seen) {
		writeDeadRangeStore(session, kept)
	}
	keys := make(map[string]struct{}, len(kept))
	for _, entry := range kept {
		keys[entry.Key] = struct{}{}
	}
	return keys
}

// FilterDeadCompressibleRanges is the concrete form used by preflight
// (filterDeadRanges over CompressibleRange).
func FilterDeadCompressibleRanges(session *PreflightSession, ranges []CompressibleRange) []CompressibleRange {
	dead := DeadSkipKeys(session)
	out := make([]CompressibleRange, 0, len(ranges))
	for _, r := range ranges {
		if _, ok := dead[r.StartRef+":"+r.EndRef]; ok {
			continue
		}
		out = append(out, r)
	}
	return out
}

// --- store.ts (the preflight-reachable subset) ----------------------------

// CcrLoopConfig mirrors ccrLoopConfig: a disabled session CCR drops the ccr
// config; a session-local envelope is merged over DEFAULT_CCR_CONFIG.
func CcrLoopConfig(session *PreflightSession, config Config) Config {
	if session == nil || !session.CcrEnabled {
		config.Ccr = nil
		return config
	}
	if session.Ccr == nil {
		return config
	}
	// session.Ccr is the session-effective envelope: every field it carries
	// is an explicit value merged over DEFAULT_CCR_CONFIG (the proxy's
	// effectiveCcr resolution happens before the session stores it).
	merged := DefaultCcrConfig
	overlay := *session.Ccr
	merged.Enabled = overlay.Enabled
	merged.ToolName = overlay.ToolName
	merged.MinToolTokens = overlay.MinToolTokens
	if overlay.ExcludeTools != nil {
		merged.ExcludeTools = append([]string{}, overlay.ExcludeTools...)
	}
	merged.MaxHeadChars = overlay.MaxHeadChars
	merged.RetrieveInlineTokens = overlay.RetrieveInlineTokens
	config.Ccr = &merged
	return config
}

// ContentStoreOf mirrors contentStoreOf for the in-memory session shape: a
// fresh store is materialized on first touch (the proxy loads it from disk,
// which is out of scope here).
func ContentStoreOf(session *PreflightSession) *MessageContentStore {
	if session.ContentStore == nil {
		session.ContentStore = CreateContentStore()
	}
	return session.ContentStore
}

// AdoptContentStore mirrors the observable part of adoptContentStore: the
// incoming append-only store becomes the session's store.
func AdoptContentStore(session *PreflightSession, store *MessageContentStore) {
	if store == nil {
		return
	}
	session.ContentStore = store
	session.Dirty = true
}

// --- util.ts (calibration) ------------------------------------------------

// NormalizeUpstreamOrigin mirrors normalizeUpstreamOrigin.
func NormalizeUpstreamOrigin(origin *string) *string {
	if origin == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*origin)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// ApplyEstimateCalibration mirrors applyEstimateCalibration. Invalid factors
// degrade to no correction.
func ApplyEstimateCalibration(raw float64, k *float64, kOrigin *string, origin *string) float64 {
	if k == nil || !isFiniteFloat(*k) || *k <= 0 || raw <= 0 {
		return raw
	}
	a := NormalizeUpstreamOrigin(origin)
	b := NormalizeUpstreamOrigin(kOrigin)
	if a == nil || b == nil || *a != *b {
		return raw
	}
	return raw * *k
}

func isFiniteFloat(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// CurrentCalibrationFactor mirrors currentCalibrationFactor. The model
// provenance gate returns nil when a factor published for one model would
// decide on another.
func CurrentCalibrationFactor(stats CalibrationStats, lastModel *string) *float64 {
	k := stats.CalibratedEstimate
	if k == nil || !isFiniteFloat(*k) || *k <= 0 {
		return nil
	}
	if stats.CalibratedEstimateModel != nil && lastModel != nil && *lastModel != "" && *stats.CalibratedEstimateModel != *lastModel {
		return nil
	}
	return k
}

// CalibrationStats is the proxy session.stats slice currentCalibrationFactor
// reads.
type CalibrationStats struct {
	CalibratedEstimate       *float64
	CalibratedEstimateModel  *string
	CalibratedEstimateOrigin *string
}

// --- session.ts -----------------------------------------------------------

// LastCompressInfo mirrors the proxy session.lastCompress record.
type LastCompressInfo struct {
	At               int64   `json:"at"`
	ShrinkRatio      float64 `json:"shrinkRatio"`
	FoldPoint        string  `json:"foldPoint"`
	Blocks           int     `json:"blocks"`
	TokensCompressed int     `json:"tokensCompressed"`
}

// LastCompressSuffix mirrors lastCompressSuffix.
func LastCompressSuffix(info *LastCompressInfo) string {
	if info == nil {
		return ""
	}
	return fmt.Sprintf(" [after compress: shrink %d%% foldPoint=%s blocks=%d ~%dtok]",
		int(roundFloat(info.ShrinkRatio*100)), info.FoldPoint, info.Blocks, info.TokensCompressed)
}

func roundFloat(value float64) float64 {
	if value < 0 {
		return -roundFloat(-value)
	}
	return float64(int64(value + 0.5))
}

// --- fold-reconcile.ts (metadata latch) -----------------------------------

const metadataEpochConfirm = "foldEpochConfirmPending"

// EpochConfirmPending mirrors epochConfirmPending.
func EpochConfirmPending(session *PreflightSession) bool {
	if session == nil || session.Metadata == nil {
		return false
	}
	value, ok := session.Metadata[metadataEpochConfirm]
	if !ok {
		return false
	}
	flag, ok := value.(bool)
	return ok && flag
}

// --- codex-compact.ts -----------------------------------------------------

var codexUAPrefixes = []string{"codex_cli_rs/", "codex_exec/", "codex desktop/"}

// IsCodexClient mirrors isCodexClient (wire-profile detection; the
// host-policy isCodexHost is out of scope).
func IsCodexClient(headers map[string]string) bool {
	ua := ""
	for key, value := range headers {
		if strings.EqualFold(key, "user-agent") {
			ua = value
			break
		}
	}
	if ua == "" {
		return false
	}
	lower := strings.ToLower(ua)
	for _, prefix := range codexUAPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, token := range splitJSSpace(ua) {
		if strings.HasPrefix(token, "codex") {
			return true
		}
	}
	return false
}

func splitJSSpace(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == 0x00a0 || r == 0xfeff
	})
}

// --- fetch-util.ts (verdicts and retry math) ------------------------------

// UpstreamHTTPError mirrors fetch-util's UpstreamHttpError.
type UpstreamHTTPError struct {
	Status   int
	Body     string
	Attempts int
}

// Error mirrors the TS message.
func (e *UpstreamHTTPError) Error() string {
	return fmt.Sprintf("upstream error %d", e.Status)
}

// TransportError is the Go shape of a fetch/transport failure. Code is the
// undici/OS-style code (ECONNRESET, UND_ERR_SOCKET, ...); Name mirrors
// error.name (AbortError, TimeoutError, ...); Cause forms the nested chain
// classifyUpstreamFailure walks.
type TransportError struct {
	Message string
	Code    string
	Name    string
	Cause   error
}

func (e *TransportError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "transport error"
}

// Unwrap exposes the nested cause.
func (e *TransportError) Unwrap() error { return e.Cause }

// UpstreamFailureKind mirrors the upstream-fail taxonomy (string union).
type UpstreamFailureKind string

const (
	UpstreamFailClientAbort            UpstreamFailureKind = "client-abort"
	UpstreamFailUpstreamTimeout        UpstreamFailureKind = "upstream-timeout"
	UpstreamFailUpstreamHeadersTimeout UpstreamFailureKind = "upstream-headers-timeout"
	UpstreamFailConnectTimeout         UpstreamFailureKind = "connect-timeout"
	UpstreamFailUpstreamUnreachable    UpstreamFailureKind = "upstream-unreachable"
	UpstreamFailProxyReset             UpstreamFailureKind = "proxy-reset"
	UpstreamFailUpstreamReset          UpstreamFailureKind = "upstream-reset"
	UpstreamFailConnectRefused         UpstreamFailureKind = "connect-refused"
	UpstreamFailDNS                    UpstreamFailureKind = "dns"
	UpstreamFailTLS                    UpstreamFailureKind = "tls"
	UpstreamFailUnknown                UpstreamFailureKind = "unknown"
)

// UpstreamFirstByteTimeoutCode mirrors UPSTREAM_FIRST_BYTE_TIMEOUT_CODE.
const UpstreamFirstByteTimeoutCode = "BILI_UPSTREAM_FIRST_BYTE_TIMEOUT"

// UpstreamFailCtx mirrors UpstreamFailCtx.
type UpstreamFailCtx struct {
	ViaProxy        bool
	ExternalAborted bool
}

// ClassifyUpstreamFailure mirrors classifyUpstreamFailure.
func ClassifyUpstreamFailure(err error, ctx UpstreamFailCtx) UpstreamFailureKind {
	if ctx.ExternalAborted {
		return UpstreamFailClientAbort
	}
	type entry struct {
		code string
		name string
	}
	chain := make([]entry, 0, 4)
	for depth := 0; depth < 6 && err != nil; depth++ {
		switch typed := err.(type) {
		case *TransportError:
			chain = append(chain, entry{code: typed.Code, name: typed.Name})
			if typed.Cause != nil {
				err = typed.Cause
			} else {
				err = nil
			}
		default:
			err = nil
		}
	}
	if len(chain) == 0 {
		return UpstreamFailUnknown
	}
	for _, item := range chain {
		code := item.code
		if code == UpstreamFirstByteTimeoutCode {
			return UpstreamFailUpstreamHeadersTimeout
		}
		if code == "" {
			if item.name == "AbortError" {
				return UpstreamFailUpstreamTimeout
			}
			continue
		}
		switch code {
		case "UND_ERR_CONNECT_TIMEOUT":
			return UpstreamFailConnectTimeout
		case "ETIMEDOUT", "UND_ERR_HEADERS_TIMEOUT", "UND_ERR_BODY_TIMEOUT":
			return UpstreamFailUpstreamTimeout
		case "ECONNRESET", "EPIPE", "ECONNABORTED", "UND_ERR_SOCKET":
			if ctx.ViaProxy {
				return UpstreamFailProxyReset
			}
			return UpstreamFailUpstreamReset
		case "ECONNREFUSED":
			return UpstreamFailConnectRefused
		case "EHOSTUNREACH", "ENETUNREACH", "EHOSTDOWN":
			return UpstreamFailUpstreamUnreachable
		case "ENOTFOUND", "EAI_AGAIN":
			return UpstreamFailDNS
		}
		if code == "EPROTO" || strings.HasPrefix(code, "ERR_TLS") || strings.HasPrefix(code, "ERR_SSL") ||
			strings.HasPrefix(code, "CERT_") || strings.HasPrefix(code, "DEPTH_ZERO_") ||
			code == "UNABLE_TO_VERIFY_LEAF_SIGNATURE" || code == "SELF_SIGNED_CERT_IN_CHAIN" ||
			code == "UNABLE_TO_GET_ISSUER_CERT_LOCALLY" {
			return UpstreamFailTLS
		}
	}
	return UpstreamFailUnknown
}

// IsFailFastUpstreamKind mirrors isFailFastUpstreamKind.
func IsFailFastUpstreamKind(kind UpstreamFailureKind) bool {
	switch kind {
	case UpstreamFailProxyReset, UpstreamFailUpstreamReset, UpstreamFailConnectRefused,
		UpstreamFailConnectTimeout, UpstreamFailDNS, UpstreamFailUpstreamUnreachable,
		UpstreamFailUpstreamHeadersTimeout:
		return true
	}
	return false
}

// TLSTrustCodes mirrors TLS_TRUST_CODES.
var TLSTrustCodes = map[string]struct{}{
	"ERR_TLS_CERT_ALTNAME_INVALID":      {},
	"CERT_HAS_EXPIRED":                  {},
	"DEPTH_ZERO_SELF_SIGNED_CERT":       {},
	"DEPTH_ZERO_UNTRUSTED_ROOT":         {},
	"SELF_SIGNED_CERT_IN_CHAIN":         {},
	"UNABLE_TO_VERIFY_LEAF_SIGNATURE":   {},
	"UNABLE_TO_GET_ISSUER_CERT_LOCALLY": {},
}

// IsTLSTrustCode mirrors isTlsTrustCode.
func IsTLSTrustCode(code string) bool {
	_, ok := TLSTrustCodes[code]
	return ok
}

// TLSTrustRemediation mirrors tlsTrustRemediation verbatim.
func TLSTrustRemediation() string {
	return "the presented certificate chain is not trusted by this Node.js process — usually security software doing HTTPS/encrypted-connection scanning (Kaspersky, enterprise DLP) or a corporate MITM proxy re-signing the upstream. Fix: export that scanner/vendor root CA to a PEM file and point NODE_EXTRA_CA_CERTS=/path/to/ca.pem at it (or set bili config \"network.caFile\"), or exclude node.exe from the software's HTTPS inspection"
}

var transientBodyMarkers = []string{
	"captcha",
	"verify failed",
	"risk control",
	"风控",
	"rate limit",
	"too many requests",
	"try again",
	"please retry",
	"请重试",
}

const (
	declarationBodyCap    = 65_536
	declarationNodeBudget = 4_096
)

// IsTransientUpstreamError mirrors isTransientUpstreamError.
func IsTransientUpstreamError(status int, body string) bool {
	if status == 429 || status >= 500 {
		return true
	}
	if status < 400 {
		return false
	}
	lower := strings.ToLower(body)
	for _, marker := range transientBodyMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return bodyDeclaresRetryable(body)
}

func bodyDeclaresRetryable(body string) bool {
	if len(body) > declarationBodyCap {
		return false
	}
	var root any
	if !parseJSONValue(body, &root) {
		return false
	}
	if _, ok := root.(map[string]any); !ok {
		if _, array := root.([]any); !array {
			return false
		}
	}
	queue := []any{root}
	head := 0
	visited := 0
	for head < len(queue) && visited < declarationNodeBudget {
		node := queue[head]
		head++
		visited++
		switch value := node.(type) {
		case string:
			var nested any
			if parseJSONValue(value, &nested) {
				if _, ok := nested.(map[string]any); ok {
					queue = append(queue, nested)
				} else if _, ok := nested.([]any); ok {
					queue = append(queue, nested)
				}
			}
		case []any:
			queue = append(queue, value...)
		case map[string]any:
			for key, child := range value {
				loweredKey := strings.ToLower(key)
				if loweredKey == "actions" {
					if items, ok := child.([]any); ok {
						for _, item := range items {
							if text, ok := item.(string); ok && strings.ToLower(text) == "retry" {
								return true
							}
						}
					}
				}
				if loweredKey == "retryable" && child == true {
					return true
				}
				switch child.(type) {
				case map[string]any, []any:
					queue = append(queue, child)
				case string:
					text := child.(string)
					trimmed := strings.TrimLeft(text, " \t\n\r\v\f")
					if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
						queue = append(queue, text)
					}
				}
			}
		}
	}
	return false
}

func parseJSONValue(text string, out *any) bool {
	value, ok := parseJSJSON(text)
	if !ok {
		return false
	}
	*out = value
	return true
}

// ReplayMaxAttempts mirrors replayMaxAttempts with the documented default
// (REPLAY_MAX_ATTEMPTS = 3). The BILI_REPLAY_RETRY_MAX knob is read live.
func ReplayMaxAttempts() int {
	if raw := strings.TrimSpace(os.Getenv("BILI_REPLAY_RETRY_MAX")); raw != "" {
		var value int
		if _, err := fmt.Sscanf(raw, "%d", &value); err == nil && value >= 1 {
			return value
		}
	}
	return 3
}

// ReplayBaseDelayMS mirrors REPLAY_BASE_DELAY_MS (1500) plus the
// BILI_REPLAY_RETRY_BASE_MS knob (net/replayRetryBaseMs).
func ReplayBaseDelayMS() int {
	if raw := strings.TrimSpace(os.Getenv("BILI_REPLAY_RETRY_BASE_MS")); raw != "" {
		var value int
		if _, err := fmt.Sscanf(raw, "%d", &value); err == nil && value >= 0 {
			return value
		}
	}
	return 1500
}

// ReplayBackoffMS mirrors replayBackoffMs.
func ReplayBackoffMS(attempt int) int {
	delay := ReplayBaseDelayMS()
	for i := 1; i < attempt; i++ {
		delay *= 2
	}
	return delay
}

// SleepWithContext mirrors sleep(ms, signal): ms <= 0 or an already-aborted
// signal resolves immediately.
func SleepWithContext(ctx context.Context, ms int) {
	if ms <= 0 || (ctx != nil && ctx.Err() != nil) {
		return
	}
	timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer timer.Stop()
	if ctx == nil {
		<-timer.C
		return
	}
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// --- registry.ts seam -----------------------------------------------------

// RegistryOutputLimit is the Go seam for peekRegistryOutputLimit: the
// models.dev snapshot loader is not part of this port, so nil means "no known
// limit" (the 32k default applies). Tests/hosts may install a table with the
// same host-aware lookup semantics.
var RegistryOutputLimit func(model string, host string) (int, bool)

// PeekRegistryOutputLimit mirrors peekRegistryOutputLimit.
func PeekRegistryOutputLimit(model string, host string) (int, bool) {
	if RegistryOutputLimit == nil {
		return 0, false
	}
	return RegistryOutputLimit(model, host)
}

// --- image-note.ts --------------------------------------------------------

// ImagePlaceholder is the wire codec's own anthropic image placeholder.
const ImagePlaceholder = "[image]"

// ImageRef is one carried image (or opaque media part).
type ImageRef struct {
	MediaType string
	B64       string
	Label     string
}

func isObjectValue(value any) (map[string]any, bool) {
	object, ok := value.(map[string]any)
	return object, ok
}

func refFromDataURL(url any) (ImageRef, bool) {
	text, ok := url.(string)
	if !ok {
		return ImageRef{}, false
	}
	mediaType, data, ok := ParseDataURL(text)
	if !ok {
		return ImageRef{}, false
	}
	return ImageRef{MediaType: mediaType, B64: data}, true
}

func opaqueLabel(part map[string]any) string {
	kind := "media"
	if text, ok := part["type"].(string); ok {
		kind = text
	}
	kb := len(StringifyWireJSON(part)) / 1024
	rounded := int(roundFloat(float64(kb)))
	if rounded < 1 {
		rounded = 1
	}
	return fmt.Sprintf("%s ~%dKB", kind, rounded)
}

// MessageImages mirrors messageImages over the BiliMessage sidecars the Go
// CoreMessage carries.
func MessageImages(message CoreMessage) []ImageRef {
	// Anthropic: each image block becomes its own core message.
	if block, ok := isObjectValue(message.RawAnthropicBlock); ok {
		if block["type"] == "image" {
			source, _ := isObjectValue(block["source"])
			mediaType := ""
			if source != nil {
				if text, ok := source["media_type"].(string); ok {
					mediaType = text
				}
			}
			if source != nil && source["type"] == "base64" {
				if data, ok := source["data"].(string); ok {
					return []ImageRef{{MediaType: mediaType, B64: data}}
				}
			}
			if source != nil && source["type"] == "url" {
				if ref, ok := refFromDataURL(source["url"]); ok {
					return []ImageRef{ref}
				}
				return []ImageRef{{MediaType: mediaType}}
			}
			return []ImageRef{{MediaType: mediaType}}
		}
		// tool_result blocks with non-text nested blocks.
		if block["type"] == "tool_result" {
			if content, ok := block["content"].([]any); ok {
				refs := make([]ImageRef, 0, len(content))
				for _, item := range content {
					part, ok := isObjectValue(item)
					if !ok || part["type"] == "text" {
						continue
					}
					source, _ := isObjectValue(part["source"])
					if source != nil && source["type"] == "base64" {
						if data, ok := source["data"].(string); ok {
							mediaType, _ := source["media_type"].(string)
							refs = append(refs, ImageRef{MediaType: mediaType, B64: data})
							continue
						}
					}
					if source != nil && source["type"] == "url" {
						if ref, ok := refFromDataURL(source["url"]); ok {
							refs = append(refs, ref)
						} else {
							refs = append(refs, ImageRef{})
						}
						continue
					}
					refs = append(refs, ImageRef{Label: opaqueLabel(part)})
				}
				if len(refs) > 0 {
					return refs
				}
			}
		}
	}
	// Responses: the original item keeps every input_image part.
	if item, ok := isObjectValue(message.RawResponsesItem); ok {
		parts, hasParts := item["content"].([]any)
		if !hasParts {
			parts = responsesToolImageParts(item)
		}
		if parts != nil {
			refs := make([]ImageRef, 0, len(parts))
			for _, rawPart := range parts {
				part, ok := isObjectValue(rawPart)
				if !ok || part["type"] != "input_image" {
					continue
				}
				if ref, ok := refFromDataURL(part["image_url"]); ok {
					refs = append(refs, ref)
				} else {
					refs = append(refs, ImageRef{})
				}
			}
			if len(refs) > 0 {
				return refs
			}
		}
	}
	// Gemini tool responses keep images in rawGoogleParts.
	if len(message.RawGoogleParts) > 0 {
		refs := make([]ImageRef, 0)
		for _, part := range googleMediaParts(message.RawGoogleParts) {
			inline, _ := isObjectValue(part["inlineData"])
			if inline != nil {
				if mediaType, ok := inline["mimeType"].(string); ok && strings.HasPrefix(mediaType, "image/") {
					if data, ok := inline["data"].(string); ok {
						refs = append(refs, ImageRef{MediaType: mediaType, B64: data})
						continue
					}
				}
			}
			file, _ := isObjectValue(part["fileData"])
			if file != nil {
				if mediaType, ok := file["mimeType"].(string); ok && strings.HasPrefix(mediaType, "image/") {
					if ref, ok := refFromDataURL(file["fileUri"]); ok {
						refs = append(refs, ImageRef{MediaType: mediaType})
						_ = ref
					} else {
						refs = append(refs, ImageRef{MediaType: mediaType})
					}
				}
			}
		}
		if len(refs) > 0 {
			return refs
		}
	}
	// OpenAI chat: singular data-URL sidecar or raw content parts.
	if message.ImageBase64 != nil && *message.ImageBase64 != "" {
		mediaType := ""
		if message.ImageMediaType != nil {
			mediaType = *message.ImageMediaType
		}
		return []ImageRef{{MediaType: mediaType, B64: *message.ImageBase64}}
	}
	if len(message.RawOpenAIContentPart) > 0 {
		refs := make([]ImageRef, 0)
		for _, rawPart := range message.RawOpenAIContentPart {
			part, ok := isObjectValue(rawPart)
			if !ok {
				continue
			}
			if part["type"] == "image_url" {
				imageURL, _ := isObjectValue(part["image_url"])
				var url any
				if imageURL != nil {
					url = imageURL["url"]
				}
				if ref, ok := refFromDataURL(url); ok {
					refs = append(refs, ref)
				} else {
					refs = append(refs, ImageRef{})
				}
				continue
			}
			refs = append(refs, ImageRef{Label: opaqueLabel(part)})
		}
		if len(refs) > 0 {
			return refs
		}
	}
	if raw, ok := isObjectValue(message.RawOpenAIContent); ok && raw["type"] == "image_url" {
		imageURL, _ := isObjectValue(raw["image_url"])
		var url any
		if imageURL != nil {
			url = imageURL["url"]
		}
		if ref, ok := refFromDataURL(url); ok {
			return []ImageRef{ref}
		}
		return []ImageRef{{}}
	}
	return nil
}

func googleMediaParts(parts []any) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, raw := range parts {
		part, ok := isObjectValue(raw)
		if !ok {
			continue
		}
		out = append(out, part)
		if response, ok := isObjectValue(part["functionResponse"]); ok {
			if nested, ok := response["parts"].([]any); ok {
				for _, child := range nested {
					if item, ok := isObjectValue(child); ok {
						out = append(out, item)
					}
				}
			}
		}
	}
	return out
}

func responsesToolImageParts(item map[string]any) []any {
	kind, _ := item["type"].(string)
	if kind != "function_call_output" && kind != "custom_tool_call_output" {
		return nil
	}
	output, ok := item["output"].([]any)
	if !ok {
		return nil
	}
	hasImage := false
	for _, rawPart := range output {
		part, ok := isObjectValue(rawPart)
		if !ok {
			return nil
		}
		if part["type"] == "input_text" {
			if _, ok := part["text"].(string); ok {
				continue
			}
		}
		if part["type"] == "input_image" {
			if _, ok := part["image_url"].(string); ok {
				hasImage = true
				continue
			}
		}
		return nil
	}
	if hasImage {
		return output
	}
	return nil
}

// ImagePlaceholders mirrors imagePlaceholders.
func ImagePlaceholders(message CoreMessage) []string {
	refs := MessageImages(message)
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref.Label != "" && ref.B64 == "" {
			out = append(out, "[media: "+ref.Label+"]")
			continue
		}
		note := ""
		if ref.MediaType != "" {
			if index := strings.LastIndexByte(ref.MediaType, '/'); index >= 0 {
				note = ref.MediaType[index+1:]
			} else {
				note = ref.MediaType
			}
		}
		if ref.B64 != "" {
			if width, height, ok := DecodeImageDims(ref.B64); ok {
				if note != "" {
					note += " "
				}
				note += fmt.Sprintf("%dx%d", width, height)
			}
		}
		if note != "" {
			out = append(out, "[image: "+note+"]")
		} else {
			out = append(out, ImagePlaceholder)
		}
	}
	return out
}

// ImagePlaceholdersForSummary mirrors imagePlaceholdersForSummary: the
// message ref is appended so a folded summary points at the restore channel.
func ImagePlaceholdersForSummary(message CoreMessage, ref *string) []string {
	notes := ImagePlaceholders(message)
	if ref == nil {
		return notes
	}
	out := make([]string, 0, len(notes))
	for _, note := range notes {
		trimmed := strings.TrimSuffix(note, "]")
		out = append(out, trimmed+" · "+*ref+"]")
	}
	return out
}

const imageHeaderScanChars = 64
const imageJPEGScanChars = 350_000

// DecodeImageDims mirrors decodeImageDims: parse container dimensions from the
// leading base64 budget without decoding the whole image.
func DecodeImageDims(b64 string) (int, int, bool) {
	head := b64
	if len(head) > imageHeaderScanChars {
		head = head[:imageHeaderScanChars]
	}
	raw, err := base64.StdEncoding.DecodeString(padBase64(head))
	if err != nil {
		raw = decodeBase64Lenient(head)
	}
	if width, height, ok := pngDims(raw); ok {
		return width, height, true
	}
	if width, height, ok := gifDims(raw); ok {
		return width, height, true
	}
	if width, height, ok := bmpDims(raw); ok {
		return width, height, true
	}
	if width, height, ok := webpDims(raw); ok {
		return width, height, true
	}
	if len(raw) >= 2 && raw[0] == 0xff && raw[1] == 0xd8 {
		jpeg := b64
		if len(jpeg) > imageJPEGScanChars {
			jpeg = jpeg[:imageJPEGScanChars]
		}
		jdata, err := base64.StdEncoding.DecodeString(padBase64(jpeg))
		if err != nil {
			jdata = decodeBase64Lenient(jpeg)
		}
		if width, height, ok := jpegDims(jdata); ok {
			return width, height, true
		}
	}
	return 0, 0, false
}

func padBase64(text string) string {
	if remainder := len(text) % 4; remainder != 0 {
		text += strings.Repeat("=", 4-remainder)
	}
	return text
}

func decodeBase64Lenient(text string) []byte {
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(text, "="))
	if err != nil {
		return nil
	}
	return raw
}

func pngDims(b []byte) (int, int, bool) {
	if len(b) < 24 || b[0] != 0x89 || b[1] != 0x50 || b[2] != 0x4e || b[3] != 0x47 {
		return 0, 0, false
	}
	w := int(binary.BigEndian.Uint32(b[16:]))
	h := int(binary.BigEndian.Uint32(b[20:]))
	return w, h, w > 0 && h > 0
}

func gifDims(b []byte) (int, int, bool) {
	if len(b) < 10 || b[0] != 'G' || b[1] != 'I' || b[2] != 'F' {
		return 0, 0, false
	}
	w := int(binary.LittleEndian.Uint16(b[6:]))
	h := int(binary.LittleEndian.Uint16(b[8:]))
	return w, h, w > 0 && h > 0
}

func bmpDims(b []byte) (int, int, bool) {
	if len(b) < 26 || b[0] != 'B' || b[1] != 'M' {
		return 0, 0, false
	}
	headerSize := binary.LittleEndian.Uint32(b[14:])
	if headerSize == 12 {
		w := int(binary.LittleEndian.Uint16(b[18:]))
		h := int(binary.LittleEndian.Uint16(b[20:]))
		return w, h, w > 0 && h > 0
	}
	if headerSize < 40 {
		return 0, 0, false
	}
	w := int(int32(binary.LittleEndian.Uint32(b[18:])))
	h := int(int32(binary.LittleEndian.Uint32(b[22:])))
	if h < 0 {
		h = -h
	}
	return w, h, w > 0 && h > 0
}

func webpDims(b []byte) (int, int, bool) {
	if len(b) < 30 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return 0, 0, false
	}
	fourcc := string(b[12:16])
	switch fourcc {
	case "VP8 ":
		if b[23] != 0x9d || b[24] != 0x01 || b[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(b[26:]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(b[28:]) & 0x3fff)
		return w, h, w > 0 && h > 0
	case "VP8L":
		if b[20] != 0x2f {
			return 0, 0, false
		}
		w := (int(b[22]&0x3f)<<8 | int(b[21])) + 1
		h := ((int(b[24]&0x0f) << 10) | (int(b[23]) << 2) | (int(b[22]&0xc0) >> 6)) + 1
		return w, h, w > 0 && h > 0
	case "VP8X":
		w := (int(b[24]) | (int(b[25]) << 8) | (int(b[26]) << 16)) + 1
		h := (int(b[27]) | (int(b[28]) << 8) | (int(b[29]) << 16)) + 1
		return w, h, w > 0 && h > 0
	}
	return 0, 0, false
}

func jpegDims(b []byte) (int, int, bool) {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return 0, 0, false
	}
	off := 2
	for off+4 <= len(b) {
		if b[off] != 0xff {
			off++
			continue
		}
		marker := b[off+1]
		if marker == 0xff {
			off++
			continue
		}
		if marker == 0xd8 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd9) {
			off += 2
			continue
		}
		if marker == 0xda {
			break
		}
		segLen := int(binary.BigEndian.Uint16(b[off+2:]))
		if segLen < 2 {
			break
		}
		if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
			if off+9 > len(b) {
				break
			}
			h := int(binary.BigEndian.Uint16(b[off+5:]))
			w := int(binary.BigEndian.Uint16(b[off+7:]))
			if w > 0 && h > 0 {
				return w, h, true
			}
			break
		}
		off += 2 + segLen
	}
	return 0, 0, false
}

// --- absorb.ts (view composition) -----------------------------------------

// ApplyAbsorbView mirrors the proxy applyAbsorbView: hide absorbed pairs, then
// append the absorb prompts the kernel would inject for the same view.
func ApplyAbsorbView(messages []CoreMessage, state *CompressionState, config Config, tokenCount int) []CoreMessage {
	hidden := HideAbsorbedMessages(messages, state)
	return AppendAbsorbPrompts(hidden, state, config, tokenCount, DefaultCountTokens).Messages
}

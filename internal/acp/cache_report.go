package acp

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// This file ports kernel/src/cache-report.ts: prompt-cache reconciliation
// (billion-context#800). The provider-reported per-request usage IS the grand
// ledger — the module never invents numbers; it splits every request's cache
// miss into three additive buckets so the totals reconcile exactly by
// construction:
//
//	missed = input − cached = newContent + compRepay + ttlRepay
//
// no estimate participates in the closure: newContent is clamped to observed
// growth, compRepay is clamped to BOTH the remaining miss and the structural
// excess implied by the fold divergence point, ttlRepay is whatever remains.

// CacheSample mirrors CacheSample.
type CacheSample struct {
	At     int64 `json:"at"`
	Input  int   `json:"input"`
	Cached int   `json:"cached"`
	Output *int  `json:"output,omitempty"`
}

// FoldEvent mirrors FoldEvent.
type FoldEvent struct {
	At                   int64 `json:"at"`
	TokensCompressed     int   `json:"tokensCompressed"`
	SummaryTokens        *int  `json:"summaryTokens,omitempty"`
	FirstFoldStartTokens *int  `json:"firstFoldStartTokens,omitempty"`
	ViewBefore           *int  `json:"viewBefore,omitempty"`
	ViewAfter            *int  `json:"viewAfter,omitempty"`
}

// PriceProfile mirrors PriceProfile: normalized multipliers over the
// input-token unit (w = cacheWrite/input, r = cacheRead/input, q = output/input).
type PriceProfile struct {
	W *float64 `json:"w,omitempty"`
	R *float64 `json:"r,omitempty"`
	Q *float64 `json:"q,omitempty"`
}

const (
	// FoldClaimWarmHitPct mirrors FOLD_CLAIM_WARM_HIT_PCT.
	FoldClaimWarmHitPct = 85
	// FoldClaimColdRounds mirrors FOLD_CLAIM_COLD_ROUNDS.
	FoldClaimColdRounds = 4
)

// SampleDecomposition mirrors SampleDecomposition.
type SampleDecomposition struct {
	Missed     int `json:"missed"`
	NewContent int `json:"newContent"`
	CompRepay  int `json:"compRepay"`
	TTLRepay   int `json:"ttlRepay"`
	// FoldIndex indexes pendingFolds, or nil when no fold was credited.
	FoldIndex *int `json:"foldIndex"`
}

func cacheHitPct(input, cached int) float64 {
	if input > 0 {
		return float64(cached) / float64(input) * 100
	}
	return 0
}

// DecomposeSample mirrors decomposeSample: split one request's miss into the
// three buckets. prev is nil for the first observed request.
func DecomposeSample(prev *CacheSample, cur CacheSample, pendingFolds []FoldEvent) SampleDecomposition {
	missed := max(0, cur.Input-cur.Cached)
	growth := 0
	if prev != nil {
		growth = max(0, cur.Input-prev.Input)
	}
	newContent := min(missed, growth)
	remainder := missed - newContent
	compRepay := 0
	var foldIndex *int
	if remainder > 0 && len(pendingFolds) > 0 {
		// The combined rewrite diverges at the EARLIEST fold start point.
		bestX := math.Inf(1)
		owner := -1
		for i, fold := range pendingFolds {
			x := 0
			if fold.FirstFoldStartTokens != nil {
				x = *fold.FirstFoldStartTokens
			} else if fold.ViewAfter != nil {
				x = *fold.ViewAfter
			}
			if float64(x) < bestX {
				bestX = float64(x)
				owner = i
			}
		}
		// Everything after the divergence point must be re-paid; subtract the
		// legitimate fresh append that also lives there.
		structuralExcess := max(0, cur.Input-int(bestX)-newContent)
		compRepay = min(remainder, structuralExcess)
		if compRepay > 0 {
			value := owner
			foldIndex = &value
		}
	}
	return SampleDecomposition{
		Missed:     missed,
		NewContent: newContent,
		CompRepay:  compRepay,
		TTLRepay:   remainder - compRepay,
		FoldIndex:  foldIndex,
	}
}

// CacheTotals mirrors CacheTotals.
type CacheTotals struct {
	Requests   int     `json:"requests"`
	Input      int     `json:"input"`
	Cached     int     `json:"cached"`
	Output     int     `json:"output"`
	HitPct     float64 `json:"hitPct"`
	NewContent int     `json:"newContent"`
	CompRepay  int     `json:"compRepay"`
	TTLRepay   int     `json:"ttlRepay"`
	Residual   int     `json:"residual"`
	Balanced   bool    `json:"balanced"`
}

// FoldEconomics mirrors FoldEconomics.
type FoldEconomics struct {
	Seq                int      `json:"seq"`
	At                 int64    `json:"at"`
	S                  int      `json:"S"`
	Sigma              int      `json:"sigma"`
	Vprime             *int     `json:"Vprime"`
	HPct               *float64 `json:"hPct"`
	T                  int      `json:"T"`
	RequestsAfter      int      `json:"requestsAfter"`
	SavedSoFar         int      `json:"savedSoFar"`
	TurnsToNextFold    *int     `json:"turnsToNextFold"`
	NetTokenDelta      int      `json:"netTokenDelta"`
	OneTimeCostUnits   float64  `json:"oneTimeCostUnits"`
	PerTurnSavingUnits float64  `json:"perTurnSavingUnits"`
	BreakevenTurns     *float64 `json:"breakevenTurns"`
	PaidBack           *bool    `json:"paidBack"`
	CadenceOK          *bool    `json:"cadenceOk"`
}

// EconomicsSummary mirrors EconomicsSummary.
type EconomicsSummary struct {
	Folds            int `json:"folds"`
	GrossSaved       int `json:"grossSaved"`
	RepayCost        int `json:"repayCost"`
	SummaryCost      int `json:"summaryCost"`
	NetTokens        int `json:"netTokens"`
	PaidBackCount    int `json:"paidBackCount"`
	NotPaidBackCount int `json:"notPaidBackCount"`
	UnobservedCount  int `json:"unobservedCount"`
}

// CacheReportLine mirrors CacheReportLine.
type CacheReportLine struct {
	Seq        int     `json:"seq"`
	At         int64   `json:"at"`
	Input      int     `json:"input"`
	Cached     int     `json:"cached"`
	Output     int     `json:"output"`
	HitPct     float64 `json:"hitPct"`
	Missed     int     `json:"missed"`
	NewContent int     `json:"newContent"`
	CompRepay  int     `json:"compRepay"`
	TTLRepay   int     `json:"ttlRepay"`
	FoldSeq    *int    `json:"foldSeq"`
}

// CacheReportOptions mirrors CacheReportOptions. Now is a Go-only addition
// (like Ports.Now): nil reads the wall clock, and fixtures pass a pinned value
// so generatedAt is comparable.
type CacheReportOptions struct {
	PriceProfile *PriceProfile
	MaxLines     *int
	Now          func() int64
}

// CacheReport mirrors CacheReport.
type CacheReport struct {
	GeneratedAt int64 `json:"generatedAt"`
	Profile     struct {
		W float64 `json:"w"`
		R float64 `json:"r"`
		Q float64 `json:"q"`
	} `json:"profile"`
	Totals       CacheTotals       `json:"totals"`
	Economics    EconomicsSummary  `json:"economics"`
	Folds        []FoldEconomics   `json:"folds"`
	Lines        []CacheReportLine `json:"lines"`
	LinesOmitted int               `json:"linesOmitted"`
}

// FoldEconomicsInput mirrors FoldEconomicsInput.
type FoldEconomicsInput struct {
	Seq             int      `json:"seq"`
	At              int64    `json:"at"`
	S               int      `json:"S"`
	Sigma           int      `json:"sigma"`
	Vprime          *int     `json:"Vprime"`
	HPct            *float64 `json:"hPct"`
	T               int      `json:"T"`
	RequestsAfter   int      `json:"requestsAfter"`
	TurnsToNextFold *int     `json:"turnsToNextFold"`
}

// ComputeFoldEconomics mirrors computeFoldEconomics.
func ComputeFoldEconomics(f FoldEconomicsInput, price *PriceProfile) FoldEconomics {
	w := 1.0
	r := 0.1
	q := 4.0
	if price != nil {
		if price.W != nil {
			w = *price.W
		}
		if price.R != nil {
			r = *price.R
		}
		if price.Q != nil {
			q = *price.Q
		}
	}
	netTokenDelta := f.T + f.Sigma - f.S
	savingPerTurn := f.S - f.Sigma
	// Upstream evaluates ((w−r)·T + q·σ) − r·S with separately-rounded IEEE
	// operations; fp* prevents Go's FMA contraction from changing the low bit.
	oneTimeCostUnits := fpSub(
		fpAdd(fpMul(fpSub(w, r), float64(f.T)), fpMul(q, float64(f.Sigma))),
		fpMul(r, float64(f.S)),
	)
	perTurnSavingUnits := fpMul(float64(savingPerTurn), r)
	var breakevenTurns *float64
	if perTurnSavingUnits > 0 {
		value := fpDiv(math.Max(0, oneTimeCostUnits), perTurnSavingUnits)
		breakevenTurns = &value
	}
	var paidBack *bool
	if breakevenTurns != nil {
		value := float64(f.RequestsAfter) >= *breakevenTurns
		paidBack = &value
	}
	var cadenceOK *bool
	if f.TurnsToNextFold != nil && breakevenTurns != nil {
		value := float64(*f.TurnsToNextFold) >= *breakevenTurns
		cadenceOK = &value
	}
	savedSoFar := max(0, savingPerTurn) * f.RequestsAfter
	return FoldEconomics{
		Seq:                f.Seq,
		At:                 f.At,
		S:                  f.S,
		Sigma:              f.Sigma,
		Vprime:             f.Vprime,
		HPct:               f.HPct,
		T:                  f.T,
		RequestsAfter:      f.RequestsAfter,
		SavedSoFar:         savedSoFar,
		TurnsToNextFold:    f.TurnsToNextFold,
		NetTokenDelta:      netTokenDelta,
		OneTimeCostUnits:   cacheRound1(oneTimeCostUnits),
		PerTurnSavingUnits: cacheRound1(perTurnSavingUnits),
		BreakevenTurns:     breakevenTurns,
		PaidBack:           paidBack,
		CadenceOK:          cadenceOK,
	}
}

// SummarizeFoldEconomics mirrors summarizeFoldEconomics.
func SummarizeFoldEconomics(foldEcon []FoldEconomics) EconomicsSummary {
	econ := EconomicsSummary{Folds: len(foldEcon)}
	for _, entry := range foldEcon {
		econ.GrossSaved += entry.SavedSoFar
		econ.RepayCost += entry.T
		econ.SummaryCost += entry.Sigma
	}
	econ.NetTokens = econ.GrossSaved - econ.RepayCost - econ.SummaryCost
	for _, entry := range foldEcon {
		if entry.PaidBack == nil {
			econ.UnobservedCount++
		} else if *entry.PaidBack {
			econ.PaidBackCount++
		} else {
			econ.NotPaidBackCount++
		}
	}
	return econ
}

func cacheRound1(value float64) float64 {
	return jsMathRound(value*10) / 10
}

// BuildCacheReport mirrors buildCacheReport.
func BuildCacheReport(samplesIn []CacheSample, foldsIn []FoldEvent, opts CacheReportOptions) CacheReport {
	samples := append([]CacheSample(nil), samplesIn...)
	sort.SliceStable(samples, func(a, b int) bool { return samples[a].At < samples[b].At })
	folds := append([]FoldEvent(nil), foldsIn...)
	sort.SliceStable(folds, func(a, b int) bool {
		if folds[a].At != folds[b].At {
			return folds[a].At < folds[b].At
		}
		return folds[a].TokensCompressed < folds[b].TokensCompressed
	})
	maxLines := 512
	if opts.MaxLines != nil && *opts.MaxLines > 0 {
		maxLines = *opts.MaxLines
	}
	w, r, q := 1.0, 0.1, 4.0
	if opts.PriceProfile != nil {
		if opts.PriceProfile.W != nil {
			w = *opts.PriceProfile.W
		}
		if opts.PriceProfile.R != nil {
			r = *opts.PriceProfile.R
		}
		if opts.PriceProfile.Q != nil {
			q = *opts.PriceProfile.Q
		}
	}

	type dec struct {
		SampleDecomposition
		FoldSeq *int
	}
	decs := make([]dec, 0, len(samples))
	// #2929: per-fold cold-tail claim state.
	foldClaims := make([]int, len(folds))
	foldRetired := make([]bool, len(folds))
	for i := range samples {
		s := samples[i]
		var prev *CacheSample
		if i > 0 {
			prev = &samples[i-1]
		}
		warm := s.Input > 0 && cacheHitPct(s.Input, s.Cached) >= FoldClaimWarmHitPct
		pending := make([]FoldEvent, 0, len(folds))
		pendingIdx := make([]int, 0, len(folds))
		pendingBase := 0
		for j := range folds {
			fold := folds[j]
			if fold.At > s.At {
				break
			}
			if foldRetired[j] {
				continue
			}
			// First claim is unconditional; a warm continuation proves re-cache
			// and is not the fold's damage anymore.
			if foldClaims[j] == 0 || !warm {
				if len(pending) == 0 {
					pendingBase = j
				}
				pending = append(pending, fold)
				pendingIdx = append(pendingIdx, j)
			}
		}
		d := DecomposeSample(prev, s, pending)
		var foldSeq *int
		if d.FoldIndex != nil {
			value := pendingBase + *d.FoldIndex + 1
			foldSeq = &value
		}
		decs = append(decs, dec{SampleDecomposition: d, FoldSeq: foldSeq})
		for _, j := range pendingIdx {
			foldClaims[j]++
			if foldClaims[j] >= FoldClaimColdRounds {
				foldRetired[j] = true
			}
		}
		// A warm line retires EVERY open window — claimed or not this sample.
		if warm {
			for j := range folds {
				if folds[j].At <= s.At {
					foldRetired[j] = true
				}
			}
		}
	}

	totals := CacheTotals{Requests: len(samples), Balanced: true}
	for i := range samples {
		s := samples[i]
		d := decs[i]
		totals.Input += s.Input
		totals.Cached += s.Cached
		if s.Output != nil {
			totals.Output += *s.Output
		}
		totals.NewContent += d.NewContent
		totals.CompRepay += d.CompRepay
		totals.TTLRepay += d.TTLRepay
	}
	totals.HitPct = cacheRound1(cacheHitPct(totals.Input, totals.Cached))
	totals.Residual = totals.Input - totals.Cached - (totals.NewContent + totals.CompRepay + totals.TTLRepay)
	totals.Balanced = totals.Residual == 0

	lines := make([]CacheReportLine, 0, len(samples))
	for i := range samples {
		s := samples[i]
		d := decs[i]
		output := 0
		if s.Output != nil {
			output = *s.Output
		}
		lines = append(lines, CacheReportLine{
			Seq:        i + 1,
			At:         s.At,
			Input:      s.Input,
			Cached:     s.Cached,
			Output:     output,
			HitPct:     cacheRound1(cacheHitPct(s.Input, s.Cached)),
			Missed:     d.Missed,
			NewContent: d.NewContent,
			CompRepay:  d.CompRepay,
			TTLRepay:   d.TTLRepay,
			FoldSeq:    d.FoldSeq,
		})
	}
	linesOmitted := max(0, len(lines)-maxLines)
	visibleLines := lines[linesOmitted:]

	foldEcon := make([]FoldEconomics, 0, len(folds))
	for j, fold := range folds {
		seq := j + 1
		s := fold.TokensCompressed
		sigma := 0
		if fold.SummaryTokens != nil {
			sigma = *fold.SummaryTokens
		}
		t := 0
		for _, d := range decs {
			if d.FoldSeq != nil && *d.FoldSeq == seq {
				t += d.CompRepay
			}
		}
		// First sample strictly after the fold = the request that materialized it.
		var hPct *float64
		requestsAfter := 0
		for _, sample := range samples {
			if sample.At <= fold.At {
				continue
			}
			requestsAfter++
			if hPct == nil {
				value := cacheRound1(cacheHitPct(sample.Input, sample.Cached))
				hPct = &value
			}
		}
		var turnsToNextFold *int
		if j+1 < len(folds) {
			nextAt := folds[j+1].At
			count := 0
			for _, sample := range samples {
				if sample.At > fold.At && sample.At <= nextAt {
					count++
				}
			}
			value := count
			turnsToNextFold = &value
		}
		entry := ComputeFoldEconomics(FoldEconomicsInput{
			Seq:             seq,
			At:              fold.At,
			S:               s,
			Sigma:           sigma,
			Vprime:          fold.ViewAfter,
			HPct:            hPct,
			T:               t,
			RequestsAfter:   requestsAfter,
			TurnsToNextFold: turnsToNextFold,
		}, &PriceProfile{W: &w, R: &r, Q: &q})
		foldEcon = append(foldEcon, entry)
	}

	econ := SummarizeFoldEconomics(foldEcon)

	now := time.Now().UnixMilli()
	if opts.Now != nil {
		now = opts.Now()
	}
	report := CacheReport{
		GeneratedAt:  now,
		Totals:       totals,
		Economics:    econ,
		Folds:        foldEcon,
		Lines:        visibleLines,
		LinesOmitted: linesOmitted,
	}
	report.Profile.W = w
	report.Profile.R = r
	report.Profile.Q = q
	return report
}

// FormatCacheReportOptions mirrors FormatCacheReportOptions.
type FormatCacheReportOptions struct {
	Detail string // "summary" (default) or "full"
}

const (
	cacheHitHealthyPct     = 90
	cacheHitWatchPct       = 70
	cacheAnomalyHitPct     = 85
	cacheAnomalyMissTok    = 5_000
	cacheTTLSpikeTok       = 10_000
	cacheSummaryFoldTops   = 3
	cacheSummaryAnomalyCap = 20
)

func cacheHitVerdict(pct float64) string {
	if pct >= cacheHitHealthyPct {
		return "HEALTHY"
	}
	if pct >= cacheHitWatchPct {
		return "WATCH"
	}
	return "INVESTIGATE"
}

func cacheMedianHitPct(lines []CacheReportLine) *float64 {
	if len(lines) == 0 {
		return nil
	}
	values := make([]float64, 0, len(lines))
	for _, line := range lines {
		values = append(values, line.HitPct)
	}
	sort.Float64s(values)
	value := values[floorDiv2(len(values))]
	return &value
}

func cacheFormatIdleGap(ms int64) string {
	if ms < 90_000 {
		seconds := jsMathRound(float64(ms) / 1000)
		if seconds < 1 {
			seconds = 1
		}
		return strconv.Itoa(int(seconds)) + "s"
	}
	if ms < 90*60_000 {
		return strconv.Itoa(jsRoundToInt(float64(ms)/60_000)) + "m"
	}
	if ms < 36*3_600_000 {
		return jsToFixed(float64(ms)/3_600_000, 1) + "h"
	}
	return jsToFixed(float64(ms)/86_400_000, 1) + "d"
}

func cacheFoldVerdict(fold FoldEconomics) string {
	if fold.PaidBack == nil {
		return "?"
	}
	if *fold.PaidBack {
		return "PAID BACK"
	}
	return "NOT PAID BACK"
}

func cacheFmtTok(n float64) string {
	value := jsRoundToInt(n)
	if value >= 1_000_000 {
		return jsToFixed(float64(value)/1_000_000, 2) + "M"
	}
	if value >= 10_000 {
		return jsToFixed(float64(value)/1000, 1) + "K"
	}
	return strconv.Itoa(value)
}

func cacheFmtTime(at int64) string {
	when := time.UnixMilli(at)
	return padTwo(when.Hour()) + ":" + padTwo(when.Minute()) + ":" + padTwo(when.Second())
}

func padTwo(value int) string {
	if value < 10 {
		return "0" + strconv.Itoa(value)
	}
	return strconv.Itoa(value)
}

func cacheFoldLine(fold FoldEconomics) string {
	nstar := "n/a"
	if fold.BreakevenTurns != nil {
		nstar = jsToFixed(*fold.BreakevenTurns, 2)
	}
	k := "—"
	if fold.TurnsToNextFold != nil {
		k = strconv.Itoa(*fold.TurnsToNextFold)
	}
	h := "n/a"
	if fold.HPct != nil {
		h = jsToFixed(*fold.HPct, 1) + "%"
	}
	return "#" + strconv.Itoa(fold.Seq) + " " + cacheFmtTime(fold.At) +
		" S=" + cacheFmtTok(float64(fold.S)) + " σ=" + cacheFmtTok(float64(fold.Sigma)) +
		" h=" + h + " T=" + cacheFmtTok(float64(fold.T)) +
		" ΔC₁=" + cacheFmtTok(fold.OneTimeCostUnits) +
		" Δs=" + cacheFmtTok(fold.PerTurnSavingUnits) + "/turn n*=" + nstar +
		" k=" + k + " → " + cacheFoldVerdict(fold)
}

func cacheLineRow(line CacheReportLine) string {
	fold := ""
	if line.FoldSeq != nil {
		fold = "#" + strconv.Itoa(*line.FoldSeq)
	}
	return "  " + jsPadStartSpaces(strconv.Itoa(line.Seq), 4) + "  " + cacheFmtTime(line.At) +
		"  " + jsPadStartSpaces(cacheFmtTok(float64(line.Input)), 7) +
		"  " + jsPadStartSpaces(cacheFmtTok(float64(line.Cached)), 7) +
		"  " + jsPadStartSpaces(jsToFixed(line.HitPct, 1), 5) + "%" +
		"  " + jsPadStartSpaces(cacheFmtTok(float64(line.NewContent)), 6) +
		"  " + jsPadStartSpaces(cacheFmtTok(float64(line.CompRepay)), 6) +
		"  " + jsPadStartSpaces(cacheFmtTok(float64(line.TTLRepay)), 6) +
		"  " + fold
}

func formatCacheReportFull(report CacheReport) string {
	t := report.Totals
	out := make([]string, 0)
	out = append(out, "GRAND LEDGER")
	out = append(out, "  total input    "+cacheFmtTok(float64(t.Input))+" tok")
	out = append(out, "  total cached   "+cacheFmtTok(float64(t.Cached))+" tok  (hit "+jsToFixed(t.HitPct, 1)+"%)")
	out = append(out, "  total output   "+cacheFmtTok(float64(t.Output))+" tok")
	out = append(out, "  miss breakdown (input − cached = "+cacheFmtTok(float64(max(0, t.Input-t.Cached)))+" tok):")
	out = append(out, "    new content     "+cacheFmtTok(float64(t.NewContent))+" tok  (fresh append — not an invalidation)")
	out = append(out, "    compress re-pay "+cacheFmtTok(float64(t.CompRepay))+" tok  (caused by folds)")
	out = append(out, "    upstream-ttl-or-client-rewrite (unattributed)  "+cacheFmtTok(float64(t.TTLRepay))+" tok  (stable-prefix misses: upstream TTL expiry / eviction or client-side wire rewrite — kernel cannot distinguish)")
	balance := "BROKEN"
	if t.Balanced {
		balance = "OK"
	}
	out = append(out, "  identity check   "+balance+" — "+cacheFmtTok(float64(t.Input))+" = "+
		cacheFmtTok(float64(t.Cached))+" + "+cacheFmtTok(float64(t.NewContent))+" + "+
		cacheFmtTok(float64(t.CompRepay))+" + "+cacheFmtTok(float64(t.TTLRepay))+
		" (residual "+strconv.Itoa(t.Residual)+")")
	e := report.Economics
	if e.Folds > 0 {
		p := report.Profile
		out = append(out, "")
		out = append(out, "FOLD ECONOMICS ("+strconv.Itoa(e.Folds)+" folds @ w="+jsNumberString(p.W)+
			" r="+jsNumberString(p.R)+" q="+jsNumberString(p.Q)+")")
		netPrefix := ""
		if e.NetTokens >= 0 {
			netPrefix = "+"
		}
		out = append(out, "  gross saved "+cacheFmtTok(float64(e.GrossSaved))+" tok · repay cost "+
			cacheFmtTok(float64(e.RepayCost))+" tok · summary cost "+cacheFmtTok(float64(e.SummaryCost))+
			" tok → net "+netPrefix+cacheFmtTok(float64(e.NetTokens))+" tok")
		out = append(out, "  verdict: "+strconv.Itoa(e.PaidBackCount)+" paid back, "+
			strconv.Itoa(e.NotPaidBackCount)+" not paid back, "+strconv.Itoa(e.UnobservedCount)+" unobserved")
		for _, fold := range report.Folds {
			out = append(out, "  "+cacheFoldLine(fold))
		}
	}
	if len(report.Lines) > 0 {
		out = append(out, "")
		if report.LinesOmitted > 0 {
			out = append(out, "LINE ITEMS (last "+strconv.Itoa(len(report.Lines))+" of "+
				strconv.Itoa(len(report.Lines)+report.LinesOmitted)+"):")
		} else {
			out = append(out, "LINE ITEMS:")
		}
		out = append(out, "  #     time      input  cached    hit%      new    comp     ttl  fold")
		for _, line := range report.Lines {
			out = append(out, cacheLineRow(line))
		}
	}
	return strings.Join(out, "\n")
}

func formatCacheReportSummary(report CacheReport) string {
	t := report.Totals
	out := make([]string, 0)
	out = append(out, "GRAND LEDGER")
	out = append(out, "  total input    "+cacheFmtTok(float64(t.Input))+" tok")
	out = append(out, "  total cached   "+cacheFmtTok(float64(t.Cached))+" tok  (hit "+
		jsToFixed(t.HitPct, 1)+"% → "+cacheHitVerdict(t.HitPct)+")")
	out = append(out, "  total output   "+cacheFmtTok(float64(t.Output))+" tok")
	out = append(out, "  miss breakdown (input − cached = "+cacheFmtTok(float64(max(0, t.Input-t.Cached)))+" tok):")
	avgNew := 0.0
	if t.Requests > 0 {
		avgNew = float64(t.NewContent) / float64(t.Requests)
	}
	out = append(out, "    new content     "+cacheFmtTok(float64(t.NewContent))+" tok  (~"+
		cacheFmtTok(avgNew)+"/req fresh append — not an invalidation)")
	out = append(out, "    compress re-pay "+cacheFmtTok(float64(t.CompRepay))+" tok  ("+
		strconv.Itoa(report.Economics.Folds)+" folds — re-billed prefix)")
	spikeIdx := make([]int, 0)
	for i, line := range report.Lines {
		if line.TTLRepay >= cacheTTLSpikeTok {
			spikeIdx = append(spikeIdx, i)
		}
	}
	spikes := append([]int(nil), spikeIdx...)
	sort.SliceStable(spikes, func(a, b int) bool {
		return report.Lines[spikes[a]].TTLRepay > report.Lines[spikes[b]].TTLRepay
	})
	if len(spikes) > cacheSummaryFoldTops {
		spikes = spikes[:cacheSummaryFoldTops]
	}
	sort.SliceStable(spikes, func(a, b int) bool { return spikes[a] < spikes[b] })
	spikeParts := make([]string, 0, len(spikes))
	for _, i := range spikes {
		line := report.Lines[i]
		idle := ""
		if i > 0 {
			prev := report.Lines[i-1]
			if line.At > prev.At {
				idle = ", idle " + cacheFormatIdleGap(line.At-prev.At)
			}
		}
		spikeParts = append(spikeParts, "#"+strconv.Itoa(line.Seq)+" "+cacheFmtTok(float64(line.TTLRepay))+idle)
	}
	spikeText := joinStrings(spikeParts, " · ")
	ttlSuffix := ""
	if spikeText != "" {
		ttlSuffix = "; top spikes: " + spikeText
	}
	out = append(out, "    upstream-ttl-or-client-rewrite (unattributed)  "+
		cacheFmtTok(float64(t.TTLRepay))+" tok  (stable-prefix misses: upstream TTL expiry / eviction or client-side wire rewrite — kernel cannot distinguish"+
		ttlSuffix+")")
	balance := "BROKEN"
	if t.Balanced {
		balance = "OK"
	}
	out = append(out, "  identity check   "+balance+" — "+cacheFmtTok(float64(t.Input))+" = "+
		cacheFmtTok(float64(t.Cached))+" + "+cacheFmtTok(float64(t.NewContent))+" + "+
		cacheFmtTok(float64(t.CompRepay))+" + "+cacheFmtTok(float64(t.TTLRepay))+
		" (residual "+strconv.Itoa(t.Residual)+")")
	e := report.Economics
	if e.Folds > 0 {
		p := report.Profile
		out = append(out, "")
		out = append(out, "FOLD ECONOMICS ("+strconv.Itoa(e.Folds)+" folds @ w="+jsNumberString(p.W)+
			" r="+jsNumberString(p.R)+" q="+jsNumberString(p.Q)+")")
		netPrefix := ""
		if e.NetTokens >= 0 {
			netPrefix = "+"
		}
		out = append(out, "  gross saved "+cacheFmtTok(float64(e.GrossSaved))+" tok · repay cost "+
			cacheFmtTok(float64(e.RepayCost))+" tok · summary cost "+cacheFmtTok(float64(e.SummaryCost))+
			" tok → net "+netPrefix+cacheFmtTok(float64(e.NetTokens))+" tok")
		out = append(out, "  verdict: "+strconv.Itoa(e.PaidBackCount)+" PAID BACK / "+
			strconv.Itoa(e.NotPaidBackCount)+" NOT PAID BACK / "+strconv.Itoa(e.UnobservedCount)+" unobserved")
		if e.NotPaidBackCount > 0 {
			out = append(out, "  NOT PAID BACK = post-fold requests so far have not reached n* (early fold or session ended before payback — one-time cost, not data loss)")
		}
		if len(report.Folds) <= cacheSummaryFoldTops*2 {
			for _, fold := range report.Folds {
				out = append(out, "  "+cacheFoldLine(fold))
			}
		} else {
			largest := append([]FoldEconomics(nil), report.Folds...)
			sort.SliceStable(largest, func(a, b int) bool { return largest[a].S > largest[b].S })
			if len(largest) > cacheSummaryFoldTops {
				largest = largest[:cacheSummaryFoldTops]
			}
			worst := append([]FoldEconomics(nil), report.Folds...)
			sort.SliceStable(worst, func(a, b int) bool {
				return worst[a].OneTimeCostUnits > worst[b].OneTimeCostUnits
			})
			if len(worst) > cacheSummaryFoldTops {
				worst = worst[:cacheSummaryFoldTops]
			}
			largestParts := make([]string, 0, len(largest))
			for _, fold := range largest {
				largestParts = append(largestParts, "#"+strconv.Itoa(fold.Seq)+" S="+
					cacheFmtTok(float64(fold.S))+" "+cacheFoldVerdict(fold))
			}
			out = append(out, "  largest folds: "+joinStrings(largestParts, " · "))
			worstParts := make([]string, 0, len(worst))
			for _, fold := range worst {
				part := "#" + strconv.Itoa(fold.Seq) + " ΔC₁=" + cacheFmtTok(fold.OneTimeCostUnits) +
					" (" + cacheFoldVerdict(fold)
				if fold.TurnsToNextFold != nil {
					part += ", k=" + strconv.Itoa(*fold.TurnsToNextFold)
				}
				part += ")"
				worstParts = append(worstParts, part)
			}
			out = append(out, "  worst one-time: "+joinStrings(worstParts, " · "))
			shown := make(map[int]struct{})
			for _, fold := range largest {
				shown[fold.Seq] = struct{}{}
			}
			for _, fold := range worst {
				shown[fold.Seq] = struct{}{}
			}
			if len(report.Folds) > len(shown) {
				out = append(out, "  → "+strconv.Itoa(len(report.Folds)-len(shown))+
					" more folds omitted (detail:\"full\" lists every fold)")
			}
		}
	}
	if len(report.Lines) > 0 {
		out = append(out, "")
		shownIdx := make([]int, 0)
		for i, line := range report.Lines {
			if line.HitPct < cacheAnomalyHitPct || line.Missed >= cacheAnomalyMissTok {
				shownIdx = append(shownIdx, i)
			}
		}
		last := len(report.Lines) - 1
		if !containsInt(shownIdx, last) {
			shownIdx = append(shownIdx, last)
		}
		kept := shownIdx
		if len(kept) > cacheSummaryAnomalyCap {
			kept = kept[len(kept)-cacheSummaryAnomalyCap:]
		}
		anomalies := 0
		for _, i := range kept {
			line := report.Lines[i]
			if line.HitPct < cacheAnomalyHitPct || line.Missed >= cacheAnomalyMissTok {
				anomalies++
			}
		}
		if anomalies == 0 {
			med := cacheMedianHitPct(report.Lines)
			medText := "n/a"
			if med != nil {
				medText = jsToFixed(*med, 1)
			}
			older := ""
			if report.LinesOmitted > 0 {
				older = ", " + strconv.Itoa(report.LinesOmitted) + " older outside window"
			}
			out = append(out, "LINE ITEMS — no anomalies ("+strconv.Itoa(len(report.Lines))+
				" requests, median hit "+medText+"%"+older+")")
		} else {
			out = append(out, "LINE ITEMS (anomalies: hit<"+jsToFixed(cacheAnomalyHitPct, 0)+
				"% or miss≥"+cacheFmtTok(cacheAnomalyMissTok)+"):")
			out = append(out, "  #     time      input  cached    hit%      new    comp     ttl  fold")
			for _, i := range kept {
				out = append(out, cacheLineRow(report.Lines[i]))
			}
			omitted := len(report.Lines) - len(kept)
			if omitted > 0 {
				rest := make([]CacheReportLine, 0, len(report.Lines)-len(kept))
				for i, line := range report.Lines {
					if !containsInt(kept, i) {
						rest = append(rest, line)
					}
				}
				med := cacheMedianHitPct(rest)
				medText := "n/a"
				if med != nil {
					medText = jsToFixed(*med, 1)
				}
				older := ""
				if report.LinesOmitted > 0 {
					older = ", " + strconv.Itoa(report.LinesOmitted) + " older outside window"
				}
				out = append(out, "  … "+strconv.Itoa(omitted)+" lines omitted (median hit "+medText+"%"+
					older+" — detail:\"full\" lists all)")
			}
		}
	}
	return strings.Join(out, "\n")
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// FormatCacheReport mirrors formatCacheReport: compact, model- and
// human-readable text. The identity line is always printed so a broken
// implementation cannot hide.
func FormatCacheReport(report CacheReport, sessionLabel *string, opts *FormatCacheReportOptions) string {
	t := report.Totals
	header := "ACP CACHE REPORT"
	if sessionLabel != nil && *sessionLabel != "" {
		header += " (" + *sessionLabel + ")"
	}
	header += " — " + strconv.Itoa(t.Requests) + " requests"
	if opts != nil && opts.Detail == "full" {
		return header + "\n\n" + formatCacheReportFull(report)
	}
	return header + "  [summary — detail:\"full\" for every fold & line]\n\n" + formatCacheReportSummary(report)
}

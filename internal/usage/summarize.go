package usage

// Summarize builds the margin view from attempt facts and the downstream
// revenue. Unknown attempt cost is never turned into zero: the upstream cost
// and the margin stay nil while the status is incomplete.
func Summarize(attempts []Attempt, downstreamRevenueMinor *int64) CostSummary {
	var upstream int64
	complete := true
	for _, a := range attempts {
		switch a.CostStatus {
		case CostKnown:
			if a.UpstreamCostMinor == nil {
				// A known cost without an amount is a programming error; treat
				// it as incomplete instead of inventing zero.
				complete = false
				continue
			}
			upstream += *a.UpstreamCostMinor
		case CostNotApplicable:
			// Request bytes were not sent; no upstream cost.
		default:
			complete = false
		}
	}
	out := CostSummary{
		UpstreamCostComplete:   complete,
		DownstreamRevenueMinor: downstreamRevenueMinor,
	}
	if complete {
		cost := upstream
		out.UpstreamCostMinor = &cost
		if downstreamRevenueMinor != nil {
			margin := *downstreamRevenueMinor - cost
			out.MarginMinor = &margin
			out.MarginStatus = MarginComplete
			return out
		}
	}
	out.MarginStatus = MarginIncomplete
	return out
}

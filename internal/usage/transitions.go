package usage

// allowedTransitions is the request state machine from
// docs/billing-state-machine.md. Terminal states have no outgoing edge.
var allowedTransitions = map[RequestState][]RequestState{
	RequestReceived: {
		RequestAuthRejected,
		RequestPlatformUnavailable,
		RequestBalanceRejected,
		RequestReservePending,
	},
	RequestReservePending: {
		RequestReserveUnknown,
		RequestReserveRejected,
		RequestReserved,
	},
	RequestReserveUnknown: {
		RequestReservePending,
		RequestReserved,
	},
	RequestReserved: {
		RequestReleasePending,
		RequestAttemptInProgress,
	},
	RequestAttemptInProgress: {
		RequestReleasePending,
		RequestReconcilePending,
		RequestSettlePending,
	},
	RequestSettlePending: {
		RequestSettled,
		RequestSettleUnknown,
	},
	RequestSettleUnknown: {
		RequestSettled,
	},
	RequestReconcilePending: {
		RequestSettlePending,
	},
	RequestReleasePending: {
		RequestReleased,
		RequestReleaseUnknown,
	},
	RequestReleaseUnknown: {
		RequestReleased,
	},
}

// CanTransition reports whether from may move to to.
func CanTransition(from, to RequestState) bool {
	for _, candidate := range allowedTransitions[from] {
		if candidate == to {
			return true
		}
	}
	return false
}

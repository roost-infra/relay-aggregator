package affinity

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

const (
	// Domain versions the progressive hash chain. Bump it when the projection
	// changes so old chains can never be matched by new code.
	Domain = "roost-affinity-v1"

	// SessionPrefix marks a content-affinity session id. It can never be
	// confused with a client-supplied id or with the legacy "auto_" digest.
	SessionPrefix = "aff_"

	idDomain = "roost-affinity-id-v1"
)

// ChainHashes computes the progressive prefix hashes:
//
//	h_i = sha256(h_{i-1} || "\n" || canon(turn_i)),  h_{0} = Domain
//
// hashes[i] therefore covers turns[0..i] and is the only evidence the resolver
// accepts: a stored chain matches only when hashes[d-1] equals its depth-d
// hash, i.e. when the requester holds a byte-identical head.
func ChainHashes(turns []Turn) []string {
	hashes := make([]string, len(turns))
	prev := Domain
	for i, turn := range turns {
		sum := sha256.Sum256([]byte(prev + "\n" + turn.Canonical()))
		prev = hex.EncodeToString(sum[:])
		hashes[i] = prev
	}
	return hashes
}

// mintSessionID derives a deterministic id from the full prefix. An identical
// replay after a process restart reattaches the same id even before the chain
// has been recorded.
func mintSessionID(hashes []string) string {
	if len(hashes) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(idDomain + "\n" + hashes[len(hashes)-1] + "\n" + strconv.Itoa(len(hashes))))
	return SessionPrefix + hex.EncodeToString(sum[:])[:32]
}

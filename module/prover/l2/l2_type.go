package l2

import (
	"github.com/ethereum/go-ethereum/common"
)

type L2BlockRef struct {
	Hash           common.Hash `json:"hash"`
	Number         uint64      `json:"number"`
	ParentHash     common.Hash `json:"parentHash"`
	Time           uint64      `json:"timestamp"`
	L1Origin       BlockID     `json:"l1origin"`
	SequenceNumber uint64      `json:"sequenceNumber"` // distance to first block of epoch
}

type BlockID struct {
	Hash   common.Hash `json:"hash"`
	Number uint64      `json:"number"`
}

// OutputResponse is the part of optimism_outputAtBlock this prover reads. The output root it
// also returns is the chain's own, taken before consolidation, so the cluster's super root is
// what the proof compares against instead.
type OutputResponse struct {
	BlockRef L2BlockRef `json:"blockRef"`
}

// PreimageMetadata contains metadata about a preimage
type PreimageMetadata struct {
	// Agreed l2 block number
	Agreed uint64 `json:"agreed"`
	// Claimed l2 block number
	Claimed uint64 `json:"claimed"`
	// L1 head hash for derivation
	L1Head common.Hash `json:"l1_head"`
}

package l2

import (
	"context"
	"net/http"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// SuperRootAtTimestamp is the response of op-supernode's superroot_atTimestamp.
//
// https://github.com/ethereum-optimism/optimism/blob/op-supernode/v1.2.0/op-service/eth/superroot_at_timestamp.go
type SuperRootAtTimestamp struct {
	CurrentL1 BlockID `json:"current_l1"`
	// SafeTimestamp is the highest L2 timestamp that is safe across the dependency set.
	SafeTimestamp uint64 `json:"safe_timestamp"`
	// FinalizedTimestamp is the highest L2 timestamp that is finalized across the dependency set.
	FinalizedTimestamp uint64 `json:"finalized_timestamp"`
	// ChainIDs are the chain IDs in the dependency set at the requested timestamp.
	ChainIDs []string `json:"chain_ids"`
	// Data is nil when no super root exists at the requested timestamp yet.
	Data *SuperRootData `json:"data,omitempty"`
}

type SuperRootData struct {
	VerifiedRequiredL1 BlockID     `json:"verified_required_l1"`
	Super              SuperV1     `json:"super"`
	SuperRoot          common.Hash `json:"super_root"`
}

type SuperV1 struct {
	Timestamp hexutil.Uint64 `json:"timestamp"`
	Chains    []ChainOutput  `json:"chains"`
}

type ChainOutput struct {
	ChainID string      `json:"ChainID"`
	Output  common.Hash `json:"Output"`
}

type SupernodeClient struct {
	endpoint string
	timeout  time.Duration
}

func NewSupernodeClient(endpoint string, timeout time.Duration) *SupernodeClient {
	return &SupernodeClient{endpoint: endpoint, timeout: timeout}
}

func (c *SupernodeClient) SuperRootAtTimestamp(ctx context.Context, timestamp uint64) (*SuperRootAtTimestamp, error) {
	httpClient := http.Client{Timeout: c.timeout}
	jsonClient, err := rpc.DialOptions(ctx, c.endpoint, rpc.WithHTTPClient(&httpClient))
	if err != nil {
		return nil, errors.Wrap(err, "failed to dial op-supernode")
	}
	var resp SuperRootAtTimestamp
	if err = jsonClient.CallContext(ctx, &resp, "superroot_atTimestamp", hexutil.Uint64(timestamp)); err != nil {
		return nil, errors.Wrapf(err, "failed to call superroot_atTimestamp: timestamp=%d", timestamp)
	}
	return &resp, nil
}

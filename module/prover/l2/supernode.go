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

// SuperRootAtTimestamp is the part of op-supernode's superroot_atTimestamp this prover reads.
//
// https://github.com/ethereum-optimism/optimism/blob/op-supernode/v1.2.0/op-service/eth/superroot_at_timestamp.go
type SuperRootAtTimestamp struct {
	// Data is nil when no super root exists at the requested timestamp yet.
	Data *SuperRootData `json:"data,omitempty"`
}

type SuperRootData struct {
	SuperRoot common.Hash `json:"super_root"`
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

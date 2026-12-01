package l2

import (
	"context"
	"github.com/cockroachdb/errors"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"net/http"
)

func (c *L2Client) SyncStatus(ctx context.Context) (*SyncStatus, error) {
	var resp SyncStatus
	err := c.call(ctx, "optimism_syncStatus", &resp)
	return &resp, err
}

func (c *L2Client) OutputAtBlock(ctx context.Context, blockNumber uint64) (*OutputResponse, error) {
	var resp OutputResponse
	err := c.call(ctx, "optimism_outputAtBlock", &resp, hexutil.Uint64(blockNumber))
	return &resp, err
}

func (c *L2Client) call(ctx context.Context, method string, result interface{}, args ...interface{}) error {
	httpClient := http.Client{
		Timeout: c.opNodeTimeout,
	}
	jsonClient, err := rpc.DialOptions(ctx, c.opNodeEndpoint, rpc.WithHTTPClient(&httpClient))
	if err = jsonClient.CallContext(ctx, result, method, args...); err != nil {
		return errors.Wrapf(err, "failed to make http request for op-node: method=%s", method)
	}
	return nil
}

// RollupConfig is the subset of optimism_rollupConfig needed to map a super root timestamp
// onto this chain's block number.
type RollupConfig struct {
	BlockTime uint64 `json:"block_time"`
	Genesis   struct {
		L2 struct {
			Number uint64 `json:"number"`
		} `json:"l2"`
		L2Time uint64 `json:"l2_time"`
	} `json:"genesis"`
}

func (c *L2Client) RollupConfig(ctx context.Context) (*RollupConfig, error) {
	c.rollupConfigOnce.Do(func() {
		var resp RollupConfig
		if err := c.call(ctx, "optimism_rollupConfig", &resp); err != nil {
			c.rollupConfigErr = err
			return
		}
		if resp.BlockTime == 0 {
			c.rollupConfigErr = errors.New("rollup config has no block time")
			return
		}
		c.rollupConfig = &resp
	})
	return c.rollupConfig, c.rollupConfigErr
}

// BlockNumberAtTimestamp returns the block this chain had at or before timestamp.
//
// The superchain state transition runs once per second while this chain's block time is
// longer, so a super root timestamp need not land on a block. Flooring matches how the proof
// resolves the chain's head from the super root's leaf: a second with no block of its own
// carries the previous block's output root.
//
// This is deliberately the same arithmetic as kona's RollupConfig::block_number_from_timestamp
// (rust/kona/crates/protocol/genesis/src/rollup.rs), which the host uses to answer the proof's
// L2OutputRoot hints. Keeping the two in step means the constant-block-time assumption they
// share can never hold on only one side. The super root carries no block hash for the
// consolidated leaf, so deriving the number from the response instead would mean reading the
// pre-consolidation block, which a deposit-only replacement makes non-canonical.
func (c *L2Client) BlockNumberAtTimestamp(ctx context.Context, timestamp uint64) (uint64, error) {
	cfg, err := c.RollupConfig(ctx)
	if err != nil {
		return 0, errors.Wrap(err, "failed to get rollup config")
	}
	if timestamp < cfg.Genesis.L2Time {
		return 0, errors.Newf("timestamp %d is before l2 genesis %d", timestamp, cfg.Genesis.L2Time)
	}
	return cfg.Genesis.L2.Number + (timestamp-cfg.Genesis.L2Time)/cfg.BlockTime, nil
}

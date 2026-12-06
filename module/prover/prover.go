package prover

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	clienttypes "github.com/cosmos/ibc-go/v8/modules/core/02-client/types"
	"github.com/cosmos/ibc-go/v8/modules/core/exported"
	"github.com/datachainlab/ethereum-ibc-relay-chain/pkg/relay/ethereum"
	lcrelay "github.com/datachainlab/ethereum-light-client-types/prover/relay"
	lctypes "github.com/datachainlab/ethereum-light-client-types/prover/types"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/prover/l1"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/prover/l2"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/types"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/util"
	"github.com/ethereum/go-ethereum/common"
	"github.com/hyperledger-labs/yui-relayer/core"
	"github.com/hyperledger-labs/yui-relayer/log"
)

const ModuleName = "optimism-light-client"

const SyncWaitTTL = 12 * time.Second

type Prover struct {
	l2Client *l2.L2Client
	l1Client *l1.L1Client

	trustingPeriod            time.Duration
	refreshThresholdRate      *lctypes.Fraction
	maxClockDrift             time.Duration
	maxHeaderConcurrency      uint64
	disputeGameFactoryAddress common.Address

	logger *log.RelayLogger
	codec  codec.ProtoCodecMarshaler
}

var _ core.Prover = (*Prover)(nil)

func (pr *Prover) GetLogger() *log.RelayLogger {
	return pr.logger
}

func (pr *Prover) Init(homePath string, timeout time.Duration, codec codec.ProtoCodecMarshaler, debug bool) error {
	pr.codec = codec
	return nil
}

func (pr *Prover) ProveState(ctx core.QueryContext, path string, value []byte) ([]byte, clienttypes.Height, error) {
	l2Number := ctx.Height().GetRevisionHeight()
	proof, err := pr.l2Client.BuildStateProof(ctx.Context(), []byte(path), int64(l2Number))
	return proof, *util.NewHeight(l2Number), err
}

func (pr *Prover) ProveHostConsensusState(ctx core.QueryContext, height exported.Height, consensusState exported.ConsensusState) (proof []byte, err error) {
	return clienttypes.MarshalConsensusState(pr.codec, consensusState)
}

func (pr *Prover) GetLatestFinalizedHeader(ctx context.Context) (latestFinalizedHeader core.Header, err error) {
	// Get latest derived preimage metadata.
	preimageMetadata, err := pr.l2Client.GetLatestPreimageMetadata(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "failed to call GetLatestPreimageMetadata")
	}

	pr.GetLogger().InfoContext(ctx, "GetLatestFinalizedHeader", "claimed_l2", preimageMetadata.Claimed, "agreed_l2", preimageMetadata.Agreed, "latest_l1", preimageMetadata.L1Head)

	claimedTimestamp, err := pr.l2Client.TimestampAt(ctx, preimageMetadata.Claimed)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to resolve claimed timestamp: l2Number=%d", preimageMetadata.Claimed)
	}
	claimed, err := pr.superRootAt(ctx, claimedTimestamp)
	if err != nil {
		return nil, err
	}

	header := &types.Header{
		Derivation: &types.Derivation{
			ClaimedPostState:     claimed[:],
			ClaimedL2Timestamp:   claimedTimestamp,
			ClaimedL2BlockNumber: preimageMetadata.Claimed,
		},
	}
	return header, nil
}

// superRootAt returns the dependency set's super root commitment at timestamp.
func (pr *Prover) superRootAt(ctx context.Context, timestamp uint64) (common.Hash, error) {
	resp, err := pr.l2Client.SuperRootAtTimestamp(ctx, timestamp)
	if err != nil {
		return common.Hash{}, errors.Wrapf(err, "failed to get super root: timestamp=%d", timestamp)
	}
	if resp.Data == nil {
		return common.Hash{}, errors.Newf("no super root at timestamp %d", timestamp)
	}
	return resp.Data.SuperRoot, nil
}

func (pr *Prover) SetupHeadersForUpdate(ctx context.Context, counterparty core.FinalityAwareChain, latestFinalizedHeader core.Header) (<-chan *core.HeaderOrError, error) {
	latest := latestFinalizedHeader.(*types.Header)

	latestHeightOnDstChain, err := counterparty.LatestHeight(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get latest height")
	}
	csRes, err := counterparty.QueryClientState(core.NewQueryContext(ctx, latestHeightOnDstChain))
	if err != nil {
		return nil, errors.Wrapf(err, "no client state found : SetupHeadersForUpdate: height=%d", latestHeightOnDstChain.GetRevisionHeight())
	}
	var cs exported.ClientState
	if err = pr.l2Client.Codec().UnpackAny(csRes.ClientState, &cs); err != nil {
		return nil, errors.Wrap(err, "failed unpack client state")
	}
	trustedHeight := clienttypes.NewHeight(cs.GetLatestHeight().GetRevisionNumber(), cs.GetLatestHeight().GetRevisionHeight())

	pr.GetLogger().InfoContext(ctx, "Setup Headers For Update", "trustedHeight", trustedHeight.GetRevisionHeight(), "latest", latest.Derivation.ClaimedL2BlockNumber)

	// No need to update
	if trustedHeight.GetRevisionHeight() == latest.Derivation.ClaimedL2BlockNumber {
		pr.GetLogger().InfoContext(ctx, "latest is trusted", "l2", latest.Derivation.ClaimedL2BlockNumber)
		return core.MakeHeaderStream(), nil
	}
	if trustedHeight.GetRevisionHeight() > latest.Derivation.ClaimedL2BlockNumber {
		pr.GetLogger().InfoContext(ctx, "past l2 header", "trusted", trustedHeight.GetRevisionHeight(), "target", latest.Derivation.ClaimedL2BlockNumber)
		return core.MakeHeaderStream(), nil
	}

	preimageMetadataList, err := pr.l2Client.ListPreimageMetadata(ctx, trustedHeight.RevisionHeight, latest.Derivation.ClaimedL2BlockNumber)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to list preimage metadata : trusted height=%d", trustedHeight.RevisionHeight)
	}

	return pr.makeHeaderChan(ctx, preimageMetadataList, func(ctx context.Context, metadata *l2.PreimageMetadata) (core.Header, error) {

		// Get the latest finalized L1 that created preimages
		latestL1, latestL1Period, latestLcUpdateSnapshot, err := pr.l1Client.GetFinalizedL1Header(ctx, metadata.L1Head)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get latest l1 header: l1Number=%s", metadata.L1Head.String())
		}

		agreedDeterministicL1Period, agreedL1, _, err := pr.getDeterministicL1Header(ctx, metadata.Agreed)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get deterministic l1 header: agreed=%d", metadata.Agreed)
		}
		claimedDeterministicL1Period, claimedL1, claimedOutput, err := pr.getDeterministicL1Header(ctx, metadata.Claimed)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get deterministic l1 header: claimed=%d", metadata.Claimed)
		}

		agreedTimestamp, err := pr.l2Client.TimestampAt(ctx, metadata.Agreed)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to resolve agreed timestamp: l2Number=%d", metadata.Agreed)
		}
		claimedTimestamp, err := pr.l2Client.TimestampAt(ctx, metadata.Claimed)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to resolve claimed timestamp: l2Number=%d", metadata.Claimed)
		}

		agreedSuperRoot, err := pr.superRootAt(ctx, agreedTimestamp)
		if err != nil {
			return nil, err
		}
		claimedSuperRoot, err := pr.superRootAt(ctx, claimedTimestamp)
		if err != nil {
			return nil, err
		}

		pr.GetLogger().InfoContext(ctx, "header chunk",
			"agreed_l2", metadata.Agreed,
			"agreed_l1_slot", agreedL1.ConsensusUpdate.FinalizedHeader.Slot,
			"agreed_l1_signature_slot", agreedL1.ConsensusUpdate.SignatureSlot,
			"agreed_deterministic_l1_period", agreedDeterministicL1Period,
			"claimed_l2", metadata.Claimed,
			"claimed_l2_timestamp", claimedTimestamp,
			"claimed_l1_slot", claimedL1.ConsensusUpdate.FinalizedHeader.Slot,
			"claimed_l1_signature_slot", claimedL1.ConsensusUpdate.SignatureSlot,
			"claimed_deterministic_l1_period", claimedDeterministicL1Period,
			"latest_l1_slot", latestL1.ConsensusUpdate.FinalizedHeader.Slot,
			"latest_l1_signature_slot", latestL1.ConsensusUpdate.SignatureSlot,
		)

		// Get preimage data and build header for update
		ih := &types.Header{
			TrustedHeight: util.NewHeight(metadata.Agreed),
			Derivation: &types.Derivation{
				AgreedPreState:       agreedSuperRoot[:],
				ClaimedPostState:     claimedSuperRoot[:],
				ClaimedL2Timestamp:   claimedTimestamp,
				ClaimedL2BlockNumber: metadata.Claimed,
			},
		}
		ih.AccountUpdate, err = pr.l2Client.BuildAccountUpdate(ctx, claimedOutput.BlockRef.Number)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to build account update: number=%d", claimedOutput.BlockRef.Number)
		}
		ih.TrustedToDeterministic, err = pr.l1Client.GetSyncCommitteesFromAgreedToClaimed(ctx, agreedDeterministicL1Period, claimedDeterministicL1Period, claimedL1)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get sync committees from agreed to claimed: agreed=%d, claimed=%d", agreedL1.ConsensusUpdate.FinalizedHeader.Slot, claimedL1.ConsensusUpdate.FinalizedHeader.Slot)
		}
		ih.DeterministicToLatest, err = pr.l1Client.GetSyncCommitteesFromClaimedToLatest(ctx, claimedDeterministicL1Period, latestL1Period, latestL1, latestLcUpdateSnapshot)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get sync committees from claimed to latest: claimed=%d, latest=%d", claimedL1.ConsensusUpdate.FinalizedHeader.Slot, latestL1.ConsensusUpdate.FinalizedHeader.Slot)
		}
		preimage, err := pr.l2Client.GetPreimage(ctx, metadata)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get preimages: claimed=%d ", claimedOutput.BlockRef.Number)
		}
		ih.Preimages = preimage

		return ih, nil
	}), nil
}

func (pr *Prover) CheckRefreshRequired(ctx context.Context, counterparty core.ChainInfoICS02Querier) (bool, error) {
	cpQueryHeight, err := counterparty.LatestHeight(ctx)
	if err != nil {
		return false, errors.Wrapf(err, "failed to get latest height on counterparty chain")
	}
	cpQueryCtx := core.NewQueryContext(ctx, cpQueryHeight)

	resCs, err := counterparty.QueryClientState(cpQueryCtx)
	if err != nil {
		return false, errors.Wrapf(err, "failed to query client state on counterparty chain")
	}

	var cs exported.ClientState
	if err = pr.codec.UnpackAny(resCs.ClientState, &cs); err != nil {
		return false, errors.Wrapf(err, "failed to unpack client state")
	}

	lcLast, err := pr.l2Client.TimestampAt(ctx, cs.GetLatestHeight().GetRevisionHeight())
	if err != nil {
		return false, errors.Wrapf(err, "failed to resolve client timestamp: l2Number=%d", cs.GetLatestHeight().GetRevisionHeight())
	}
	lcLastTimestamp := time.Unix(int64(lcLast), 0)

	latestPreimageMetadata, err := pr.l2Client.GetLatestPreimageMetadata(ctx)
	if err != nil {
		return false, errors.Wrapf(err, "failed to get latest preimage metadata")
	}
	latest, err := pr.l2Client.TimestampAt(ctx, latestPreimageMetadata.Claimed)
	if err != nil {
		return false, errors.Wrapf(err, "failed to resolve latest timestamp: l2Number=%d", latestPreimageMetadata.Claimed)
	}
	latestTimestamp := time.Unix(int64(latest), 0)

	elapsedTime := latestTimestamp.Sub(lcLastTimestamp)

	durationMulByFraction := func(d time.Duration, f *lctypes.Fraction) time.Duration {
		nsec := d.Nanoseconds() * int64(f.Numerator) / int64(f.Denominator)
		return time.Duration(nsec) * time.Nanosecond
	}
	needsRefresh := elapsedTime > durationMulByFraction(pr.trustingPeriod, pr.refreshThresholdRate)

	pr.GetLogger().InfoContext(ctx, "CheckRefreshRequired", "needsRefresh", needsRefresh, "latestTimestamp", latestTimestamp, "lcLastTimestamp", lcLastTimestamp)

	return needsRefresh, nil
}

func (pr *Prover) CreateInitialLightClientState(ctx context.Context, height exported.Height) (exported.ClientState, exported.ConsensusState, error) {
	clientState, consState, err := pr.createInitialLightClientState(ctx, height)
	if err != nil {
		return nil, nil, err
	}
	// Verify account storage root is not empty or zero
	if err = util.VerifyStorageRootNotEmpty(consState.(*types.ConsensusState).StorageRoot); err != nil {
		return nil, nil, errors.Wrapf(err, "invalid account storage root: number=%d: Wait until the finalized header reaches the height at which the contract was deployed.", clientState.GetLatestHeight().GetRevisionHeight())
	}
	return clientState, consState, nil
}

func (pr *Prover) createInitialLightClientState(ctx context.Context, height exported.Height) (exported.ClientState, exported.ConsensusState, error) {
	var l2Number uint64
	if height != nil {
		l2Number = height.GetRevisionHeight()
	} else {
		preimageMetadata, err := pr.l2Client.GetLatestPreimageMetadata(ctx)
		if err != nil {
			return nil, nil, err
		}
		l2Number = preimageMetadata.Claimed
	}
	superRootTimestamp, err := pr.l2Client.TimestampAt(ctx, l2Number)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to resolve timestamp: l2Number=%d", l2Number)
	}
	superRoot, err := pr.superRootAt(ctx, superRootTimestamp)
	if err != nil {
		return nil, nil, err
	}
	l2Output, err := pr.l2Client.OutputAtBlock(ctx, l2Number)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to get latest finalized header")
	}
	l1Origin := l2Output.BlockRef.L1Origin.Number

	// L2
	chainID, err := pr.l2Client.Client().ChainID(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to get chain id from l2")
	}
	timestamp, err := pr.l2Client.TimestampAt(ctx, l2Number)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to get timestamp at : l2Number=%d", l2Number)
	}

	// L1
	l1InitialState, err := pr.l1Client.BuildInitialState(ctx, l1Origin)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to build l1 initial state: l1Origin=%d", l1Origin)
	}
	l1Config, err := pr.l1Client.BuildL1Config(l1InitialState, pr.maxClockDrift, pr.trustingPeriod)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to build l1 config")
	}

	// account
	accountUpdate, err := pr.l2Client.BuildAccountUpdate(ctx, l2Number)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to build account update for initial state: number=%d", l2Number)
	}
	pr.GetLogger().InfoContext(ctx, "CreateInitialLightClientState", "l1", l1Origin, "l2", l2Number, "slot", l1InitialState.Slot, "period", l1InitialState.Period, "storageRoot", common.Bytes2Hex(accountUpdate.AccountStorageRoot))
	clientState := &types.ClientState{
		ChainId:            chainID.Uint64(),
		IbcStoreAddress:    pr.l2Client.Config().IBCAddress().Bytes(),
		IbcCommitmentsSlot: lcrelay.IBCCommitmentsSlot(),
		LatestHeight:       util.NewHeight(l2Number),
		Frozen:             false,
		L1Config:           l1Config,
		FaultDisputeGameConfig: &types.FaultDisputeGameConfig{
			DisputeGameFactoryAddress: pr.disputeGameFactoryAddress.Bytes(),
			// forge inspect src/dispute/DisputeGameFactory.sol storage-layout
			// |------------------+--------------------------------------------+------+--------+-------+-------------------------------------------------------|
			// | _disputeGames    | mapping(Hash => GameId)                    | 103  | 0      | 32    | src/dispute/DisputeGameFactory.sol:DisputeGameFactory |
			// |------------------+--------------------------------------------+------+--------+-------+-------------------------------------------------------|
			DisputeGameFactoryTargetStorageSlot: 103,
			// forge inspect src/dispute/FaultDisputeGame.sol storage-layout
			//|---------------------------------+------------------------------------------------------------------+------+--------+-------+---------------------------------------------------|
			//| createdAt                       | Timestamp                                                        | 0    | 0      | 8     | src/dispute/FaultDisputeGame.sol:FaultDisputeGame |
			//|---------------------------------+------------------------------------------------------------------+------+--------+-------+---------------------------------------------------|
			//| resolvedAt                      | Timestamp                                                        | 0    | 8      | 8     | src/dispute/FaultDisputeGame.sol:FaultDisputeGame |
			//|---------------------------------+------------------------------------------------------------------+------+--------+-------+---------------------------------------------------|
			//| status                          | enum GameStatus                                                  | 0    | 16     | 1     | src/dispute/FaultDisputeGame.sol:FaultDisputeGame |
			//|---------------------------------+------------------------------------------------------------------+------+--------+-------+-------------------------------------
			FaultDisputeGameStatusSlot: 0,
			// status offset index is not 16 but 32 - 8 - 8 - 1 = 15 because items are lined up from behind
			FaultDisputeGameStatusSlotOffset:    15,
			FaultDisputeGameCreatedAtSlotOffset: 24,
		},
	}
	consensusState := &types.ConsensusState{
		StorageRoot:            accountUpdate.AccountStorageRoot[:],
		Timestamp:              timestamp,
		SuperRoot:              superRoot[:],
		L1Slot:                 l1InitialState.Slot,
		L1CurrentSyncCommittee: l1InitialState.CurrentSyncCommittee.AggregatePubkey,
		L1NextSyncCommittee:    l1InitialState.NextSyncCommittee.AggregatePubkey,
		L1Timestamp:            l1InitialState.Timestamp,
		L1Origin:               l1Origin,
	}
	return clientState, consensusState, nil
}

func (pr *Prover) SetRelayInfo(path *core.PathEnd, counterparty *core.ProvableChain, counterpartyPath *core.PathEnd) error {
	return nil
}

func (pr *Prover) SetupForRelay(ctx context.Context) error {
	return nil
}

// getDeterministicL1Header retrieves a deterministic L1 header and the tracked chain's output
// response at a block of the tracked chain.
func (pr *Prover) getDeterministicL1Header(ctx context.Context, l2Number uint64) (uint64, *types.L1Header, *l2.OutputResponse, error) {
	l2Output, err := pr.l2Client.OutputAtBlock(ctx, l2Number)
	if err != nil {
		return 0, nil, nil, errors.Wrapf(err, "failed to get output at block: l2Number=%d", l2Number)
	}
	l1Origin := l2Output.BlockRef.L1Origin.Number
	period, err := pr.l1Client.GetPreviousPeriodByBlockNumber(ctx, l1Origin)
	if err != nil {
		return 0, nil, nil, errors.Wrapf(err, "failed to get period by blockNumber=%d", l1Origin)
	}
	l1header, err := pr.l1Client.BuildNextSyncCommitteeUpdate(ctx, period, nil)
	if err != nil {
		return 0, nil, nil, errors.Wrapf(err, "failed to get l1 consensus: l1Number=%d", l2Output.BlockRef.L1Origin.Number)
	}
	return period, l1header, l2Output, nil
}

func (pr *Prover) makeHeaderChan(ctx context.Context, requests []*l2.PreimageMetadata, fn func(context.Context, *l2.PreimageMetadata) (core.Header, error)) <-chan *core.HeaderOrError {
	out := make(chan *core.HeaderOrError)
	sem := make(chan struct{}, pr.maxHeaderConcurrency)
	done := make(chan struct{}, len(requests))
	buffer := make([]atomic.Pointer[core.HeaderOrError], len(requests))

	// worker
	go func() {
		for i, chunk := range requests {
			// block if the number of concurrent workers reaches maxHeaderConcurrency
			sem <- struct{}{}
			go func(index int, chunk *l2.PreimageMetadata) {
				defer func() { done <- struct{}{} }()
				ret, err := fn(ctx, chunk)
				buffer[index].Store(&core.HeaderOrError{
					Header: ret,
					Error:  err,
				})
			}(i, chunk)
		}
	}()

	// sequencer
	go func() {
		defer close(out)
		sequence := 0
		for sequence < len(requests) {
			<-done
			for sequence < len(requests) {
				result := buffer[sequence].Load()
				if result == nil {
					break
				}

				// log
				if result.Header != nil {
					ih := result.Header.(*types.Header)
					args := append([]interface{}{"sequence", sequence}, ih.ToLog()...)
					pr.GetLogger().InfoContext(ctx, "deliver header success", args...)
				} else {
					pr.GetLogger().DebugContext(ctx, "deliver header error", "sequence", sequence, "err", result.Error)
				}

				// Always deliver in order from zero.
				out <- result
				// Reset buffer to avoid large memory usage.
				buffer[sequence].Swap(nil)
				sequence++
				// Allow next worker to start only when the collect sequence is delivered.
				// If it is released on the worker side, the number of tasks will significantly exceed the number of concurrent executions when lcp-go takes a long time.
				<-sem
			}
		}
	}()
	return out
}

func NewProver(chain *ethereum.Chain,
	l1Client *l1.L1Client,
	l2Client *l2.L2Client,
	trustingPeriod time.Duration,
	refreshThresholdRate *lctypes.Fraction,
	maxClockDrift time.Duration,
	maxHeaderConcurrency uint64,
	disputeGameFactoryAddress common.Address,
	logger *log.RelayLogger,
) *Prover {
	return &Prover{
		l2Client:                  l2Client,
		l1Client:                  l1Client,
		trustingPeriod:            trustingPeriod,
		refreshThresholdRate:      refreshThresholdRate,
		maxClockDrift:             maxClockDrift,
		maxHeaderConcurrency:      max(maxHeaderConcurrency, 1),
		codec:                     chain.Codec(),
		disputeGameFactoryAddress: disputeGameFactoryAddress,
		logger:                    logger,
	}
}

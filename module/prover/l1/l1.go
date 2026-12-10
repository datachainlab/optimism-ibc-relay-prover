package l1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/datachainlab/ethereum-light-client-types/prover/beacon"
	lcrelay "github.com/datachainlab/ethereum-light-client-types/prover/relay"
	lctypes "github.com/datachainlab/ethereum-light-client-types/prover/types"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/types"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/util"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/hyperledger-labs/yui-relayer/log"
)

// FinalizedL1DataResponse is the response from preimage-maker's /get_finalized_l1 endpoint
type FinalizedL1DataResponse struct {
	FinalityUpdate    beacon.LightClientFinalityUpdateResponse `json:"raw_finality_update"`
	LightClientUpdate beacon.LightClientUpdateResponse         `json:"raw_light_client_update"`
	Period            uint64                                   `json:"period"`
}

type InitialState struct {
	Genesis              beacon.Genesis
	Slot                 uint64
	Period               uint64
	Timestamp            uint64
	CurrentSyncCommittee lctypes.SyncCommittee
	NextSyncCommittee    lctypes.SyncCommittee
}

type ProverConfig struct {
	Network          string
	MinimalForkSched map[string]uint64
}

type L1Client struct {
	beaconClient            beacon.Client
	executionClient         *ethclient.Client
	executionRawClient      *rpc.Client
	preimageMakerHttpClient *util.HTTPClient
	preimageMakerEndpoint   *util.Selector[string]
	config                  *ProverConfig
	logger                  *log.RelayLogger
}

func (pr *L1Client) BuildL1Config(state *InitialState, maxClockDrift, trustingPeriod time.Duration) (*types.L1Config, error) {
	return &types.L1Config{
		GenesisValidatorsRoot:        state.Genesis.GenesisValidatorsRoot[:],
		MinSyncCommitteeParticipants: 1,
		GenesisTime:                  state.Genesis.GenesisTimeSeconds,
		ForkParameters:               lcrelay.GetForkParameters(pr.config.Network, pr.config.MinimalForkSched),
		SecondsPerSlot:               pr.secondsPerSlot(),
		SlotsPerEpoch:                pr.slotsPerEpoch(),
		EpochsPerSyncCommitteePeriod: pr.epochsPerSyncCommitteePeriod(),
		TrustLevel: &lctypes.Fraction{
			Numerator:   2,
			Denominator: 3,
		},
		MaxClockDrift:  maxClockDrift,
		TrustingPeriod: trustingPeriod,
	}, nil
}

func (pr *L1Client) GetFinalizedL1Header(ctx context.Context, l1HeadHash common.Hash) (*types.L1Header, uint64, *beacon.LightClientUpdateData, error) {

	// Get finalized L1 data from optimism-preimage-maker
	type Request struct {
		L1HeadHash common.Hash `json:"l1_head_hash"`
	}
	request := &Request{L1HeadHash: l1HeadHash}
	rawResponse, err := pr.preimageMakerHttpClient.POST(ctx, fmt.Sprintf("%s/get_finalized_l1", pr.preimageMakerEndpoint.Get()), request)
	if err != nil {
		return nil, 0, nil, errors.Wrap(err, "failed to get finalized L1 data from preimage maker")
	}

	// Parse FinalizedL1DataResponse
	var finalizedL1Data FinalizedL1DataResponse
	if err = json.Unmarshal(rawResponse, &finalizedL1Data); err != nil {
		return nil, 0, nil, errors.Wrap(err, "failed to unmarshal FinalizedL1DataResponse")
	}

	lcUpdateSnapshot := &finalizedL1Data.LightClientUpdate.Data
	finalizedHeader := &finalizedL1Data.FinalityUpdate.Data.FinalizedHeader

	// Build L1Header from finality_update
	lcUpdate := finalizedL1Data.FinalityUpdate.Data.ToProto()

	executionUpdate, err := pr.buildExecutionUpdateFromFinalizedHeader(ctx, finalizedHeader)
	if err != nil {
		return nil, 0, nil, errors.Wrap(err, "failed to build execution update from finalized header")
	}

	executionRoot := finalizedHeader.GetExecutionRoot()
	if !bytes.Equal(executionRoot, lcUpdate.FinalizedExecutionRoot) {
		return nil, 0, nil, fmt.Errorf("execution root mismatch: %X != %X", executionRoot, lcUpdate.FinalizedExecutionRoot)
	}
	return &types.L1Header{
		ConsensusUpdate: lcUpdate,
		ExecutionUpdate: executionUpdate,
	}, finalizedL1Data.Period, lcUpdateSnapshot, nil
}

func (pr *L1Client) BuildInitialState(ctx context.Context, blockNumber uint64) (*InitialState, error) {
	period, err := pr.GetPreviousPeriodByBlockNumber(ctx, blockNumber)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get period by blockNumber=%d", blockNumber)
	}
	return pr.BuildInitialStateAtPeriod(ctx, period)
}

// BuildInitialStateAtPeriod builds the state a light client starts from, holding the sync
// committee of period and the one after it. An update signed in period+1 is the newest one
// such a state can verify.
func (pr *L1Client) BuildInitialStateAtPeriod(ctx context.Context, period uint64) (*InitialState, error) {
	currentSyncCommittee, err := pr.getBootstrapInPeriod(ctx, period)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get bootstrap in period %v", period)
	}
	res, err := pr.beaconClient.GetLightClientUpdate(ctx, period)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get LightClientUpdate: period=%v", period)
	}
	nextSyncCommittee := res.Data.ToProto().NextSyncCommittee

	genesis, err := pr.beaconClient.GetGenesis(ctx)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get genesis")
	}

	// The initial timestamp must be produced the same way the light client derives it when
	// it applies an update, otherwise the first update's trusting-period check is measured
	// from a different clock.
	executionUpdate, err := pr.buildExecutionUpdateFromFinalizedHeader(ctx, &res.Data.FinalizedHeader)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to build execution update from finalized header")
	}
	timestamp, err := lcrelay.ExecutionHeaderTimestamp(&res.Data.FinalizedHeader, executionUpdate)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get execution header timestamp")
	}

	return &InitialState{
		Genesis:              *genesis,
		Slot:                 uint64(res.Data.FinalizedHeader.Beacon.Slot),
		Period:               period,
		CurrentSyncCommittee: *currentSyncCommittee,
		NextSyncCommittee:    *nextSyncCommittee,
		Timestamp:            timestamp,
	}, nil
}

// PeriodAtSlot returns the sync committee period a slot belongs to.
func (pr *L1Client) PeriodAtSlot(slot uint64) uint64 {
	return pr.computeSyncCommitteePeriod(pr.computeEpoch(slot))
}

func (pr *L1Client) GetPreviousPeriodByBlockNumber(ctx context.Context, blockNumber uint64) (uint64, error) {
	timestamp, err := pr.TimestampAt(ctx, blockNumber)
	if err != nil {
		return 0, errors.Wrapf(err, "failed to get timestamp at blockNumber=%d", blockNumber)
	}
	slot, err := pr.getSlotAtTimestamp(ctx, timestamp)
	if err != nil {
		return 0, errors.Wrapf(err, "failed to get slot at timestamp=%d", timestamp)
	}
	period := pr.computeSyncCommitteePeriod(pr.computeEpoch(slot))
	if period > 0 {
		period--
	}
	return period, nil
}

// GetSyncCommitteesFromAgreedToClaimed returns the sync committee updates needed to transition from
// the agreed state to the claimed header.
// This function does not use snapshot since both agreed and claimed use past periods (period - 1).
func (pr *L1Client) GetSyncCommitteesFromAgreedToClaimed(
	ctx context.Context,
	agreedPeriod uint64,
	claimedPeriod uint64,
	claimed *types.L1Header,
) ([]*types.L1Header, error) {
	pr.logger.InfoContext(ctx, "GetSyncCommitteesFromAgreedToClaimed", "agreedPeriod", agreedPeriod, "claimedPeriod", claimedPeriod)

	res, err := pr.beaconClient.GetLightClientUpdate(ctx, agreedPeriod)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get LightClientUpdate: agreedPeriod=%v", agreedPeriod)
	}
	if agreedPeriod == claimedPeriod {
		root, err := res.Data.FinalizedHeader.Beacon.HashTreeRoot()
		if err != nil {
			return nil, errors.Wrap(err, "failed to calculate root")
		}
		bootstrapRes, err := pr.beaconClient.GetBootstrap(ctx, root[:])
		if err != nil {
			return nil, errors.Wrap(err, "failed to get bootstrap")
		}
		claimed.TrustedSyncCommittee = &lctypes.TrustedSyncCommittee{
			// trusted_height is unused for the L1 light client but required by the
			// shared TrustedSyncCommittee proto; revision_number must be 0.
			TrustedHeight: util.NewHeight(0),
			SyncCommittee: bootstrapRes.Data.CurrentSyncCommittee.ToProto(),
			IsNext:        false,
		}
		return []*types.L1Header{claimed}, nil
	} else if agreedPeriod > claimedPeriod {
		return nil, fmt.Errorf("agreedPeriod must be less than or equal to claimedPeriod: agreedPeriod=%v claimedPeriod=%v", agreedPeriod, claimedPeriod)
	}

	var (
		headers                     []*types.L1Header
		trustedNextSyncCommittee    *lctypes.SyncCommittee
		trustedCurrentSyncCommittee *lctypes.SyncCommittee
	)
	trustedNextSyncCommittee = res.Data.ToProto().NextSyncCommittee
	for p := agreedPeriod + 1; p <= claimedPeriod; p++ {
		header, err := pr.BuildNextSyncCommitteeUpdate(ctx, p, trustedNextSyncCommittee)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to build next sync committee update: period=%v", p)
		}
		trustedCurrentSyncCommittee = trustedNextSyncCommittee
		trustedNextSyncCommittee = header.ConsensusUpdate.NextSyncCommittee
		headers = append(headers, header)
	}
	claimed.TrustedSyncCommittee = &lctypes.TrustedSyncCommittee{
		TrustedHeight: util.NewHeight(0),
		SyncCommittee: trustedCurrentSyncCommittee,
		IsNext:        false,
	}
	return append(headers, claimed), nil
}

// GetSyncCommitteesFromClaimedToLatest returns the sync committee updates needed to transition from
// the claimed header to the latest finalized header.
// lcUpdateSnapshot is used for the sync committee update at latestPeriod to ensure consistency with preimage-maker's cached data.
func (pr *L1Client) GetSyncCommitteesFromClaimedToLatest(
	ctx context.Context,
	claimedPeriod uint64,
	latestPeriod uint64,
	latest *types.L1Header,
	lcUpdateSnapshot *beacon.LightClientUpdateData,
) ([]*types.L1Header, error) {
	pr.logger.InfoContext(ctx, "GetSyncCommitteesFromClaimedToLatest", "claimedPeriod", claimedPeriod, "latestPeriod", latestPeriod)

	res, err := pr.beaconClient.GetLightClientUpdate(ctx, claimedPeriod)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get LightClientUpdate: claimedPeriod=%v", claimedPeriod)
	}
	if claimedPeriod >= latestPeriod {
		return nil, fmt.Errorf("claimedPeriod must be less than latestPeriod: claimedPeriod=%v latestPeriod=%v", claimedPeriod, latestPeriod)
	}

	var (
		headers                     []*types.L1Header
		trustedNextSyncCommittee    *lctypes.SyncCommittee
		trustedCurrentSyncCommittee *lctypes.SyncCommittee
	)
	trustedNextSyncCommittee = res.Data.ToProto().NextSyncCommittee
	for p := claimedPeriod + 1; p <= latestPeriod; p++ {
		var header *types.L1Header
		// Use cached snapshot for latestPeriod to ensure consistency with preimage-maker
		if p == latestPeriod {
			pr.logger.InfoContext(ctx, "using cached snapshot for sync committee update", "period", p)
			header, err = pr.buildNextSyncCommitteeUpdateFromData(ctx, lcUpdateSnapshot, trustedNextSyncCommittee)
		} else {
			header, err = pr.BuildNextSyncCommitteeUpdate(ctx, p, trustedNextSyncCommittee)
		}
		if err != nil {
			return nil, errors.Wrapf(err, "failed to build next sync committee update: period=%v", p)
		}
		trustedCurrentSyncCommittee = trustedNextSyncCommittee
		trustedNextSyncCommittee = header.ConsensusUpdate.NextSyncCommittee
		headers = append(headers, header)
	}
	latest.TrustedSyncCommittee = &lctypes.TrustedSyncCommittee{
		TrustedHeight: util.NewHeight(0),
		SyncCommittee: trustedCurrentSyncCommittee,
		IsNext:        false,
	}
	return append(headers, latest), nil
}

func (pr *L1Client) TimestampAt(ctx context.Context, number uint64) (uint64, error) {
	header, err := pr.executionClient.HeaderByNumber(ctx, util.NewBigInt(number))
	if err != nil {
		return 0, errors.Wrapf(err, "failed to get block from number: number=%d", number)
	}
	return header.Time, nil
}

func (pr *L1Client) getBootstrapInPeriod(ctx context.Context, period uint64) (*lctypes.SyncCommittee, error) {
	return lcrelay.GetBootstrapInPeriod(ctx, pr.beaconClient, pr.config.Network, period)
}

func (pr *L1Client) BuildNextSyncCommitteeUpdate(ctx context.Context, period uint64, trustedNextSyncCommittee *lctypes.SyncCommittee) (*types.L1Header, error) {
	res, err := pr.beaconClient.GetLightClientUpdate(ctx, period)
	if err != nil {
		return nil, err
	}
	return pr.buildNextSyncCommitteeUpdateFromData(ctx, &res.Data, trustedNextSyncCommittee)
}

func (pr *L1Client) buildNextSyncCommitteeUpdateFromData(ctx context.Context, latestLcUpdateSnapshot *beacon.LightClientUpdateData, trustedNextSyncCommittee *lctypes.SyncCommittee) (*types.L1Header, error) {
	lcUpdate := latestLcUpdateSnapshot.ToProto()
	finalizedHeader := &latestLcUpdateSnapshot.FinalizedHeader

	executionUpdate, err := pr.buildExecutionUpdateFromFinalizedHeader(ctx, finalizedHeader)
	if err != nil {
		return nil, errors.Wrap(err, "failed to build execution update from finalized header")
	}

	executionRoot := finalizedHeader.GetExecutionRoot()
	if !bytes.Equal(executionRoot, lcUpdate.FinalizedExecutionRoot) {
		return nil, fmt.Errorf("execution root mismatch: %X != %X", executionRoot, lcUpdate.FinalizedExecutionRoot)
	}

	return &types.L1Header{
		TrustedSyncCommittee: &lctypes.TrustedSyncCommittee{
			TrustedHeight: util.NewHeight(0),
			SyncCommittee: trustedNextSyncCommittee,
			IsNext:        true,
		},
		ConsensusUpdate: lcUpdate,
		ExecutionUpdate: executionUpdate,
	}, nil
}

func NewL1Client(ctx context.Context, l1BeaconEndpoint, l1ExecutionEndpoint string,
	preimageMakerTimeout time.Duration,
	preimageMakerEndpoint string,
	minimalForkSched map[string]uint64, logger *log.RelayLogger) (*L1Client, error) {
	beaconClient := beacon.NewClient(l1BeaconEndpoint)
	executionRawClient, err := rpc.DialContext(ctx, l1ExecutionEndpoint)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create L1Client raw rpc")
	}
	executionClient := ethclient.NewClient(executionRawClient)
	chainID, err := executionClient.ChainID(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get chainId on L1Client")
	}

	// devnets are built by ethpandaops/ethereum-package, which uses its own
	// fork version scheme on top of the minimal preset
	network := lcrelay.MinimalEthpandaops
	if chainID.Uint64() == 1 {
		network = lcrelay.Mainnet
	} else if chainID.Uint64() == 11155111 {
		network = lcrelay.Sepolia
	}

	return &L1Client{
		beaconClient:            beaconClient,
		executionClient:         executionClient,
		executionRawClient:      executionRawClient,
		preimageMakerHttpClient: util.NewHTTPClient(preimageMakerTimeout),
		preimageMakerEndpoint:   util.NewSelector(strings.Split(preimageMakerEndpoint, ",")),
		config: &ProverConfig{
			Network:          network,
			MinimalForkSched: minimalForkSched,
		},
		logger: logger,
	}, nil
}

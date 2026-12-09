package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/cockroachdb/errors"
	types2 "github.com/cosmos/ibc-go/v8/modules/core/02-client/types"
	lcrelay "github.com/datachainlab/ethereum-light-client-types/prover/relay"
	lctypes "github.com/datachainlab/ethereum-light-client-types/prover/types"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/types"
	"github.com/datachainlab/optimism-ibc-relay-prover/tools/misbehaviour/l2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/hyperledger-labs/yui-relayer/log"
)

func main() {
	_ = log.InitLogger("debug", "text", "stdout", false)
	ctx := context.Background()
	if err := run(ctx); err != nil {
		fmt.Printf("Error: %+v\n", err)
	}
}

func run(ctx context.Context) error {
	config, err := l2.NewConfig(ctx)
	if err != nil {
		return errors.WithStack(err)
	}

	// Find latest game
	gameCount, err := config.DisputeGameFactoryCaller.GameCount(nil)
	if err != nil {
		return errors.WithStack(err)
	}
	start := gameCount.Int64() - 1
	if start < 0 {
		return errors.Errorf("Insufficient games start=%d", start)
	}
	gameType, err := l2.GameType()
	if err != nil {
		return errors.WithStack(err)
	}
	results, err := config.DisputeGameFactoryCaller.FindLatestGames(nil, gameType, big.NewInt(start), big.NewInt(1))
	if err != nil {
		return errors.WithStack(err)
	}
	if len(results) == 0 {
		return errors.Errorf("no game found for gameType=%d, start=%d", gameType, start)
	}

	// Get finalized L1
	latestMetadata, err := config.ProverL2Client.GetLatestPreimageMetadata(ctx)
	if err != nil {
		return errors.WithStack(err)
	}
	l1Header, _, lcUpdateSnapshot, err := config.ProverL1Client.GetFinalizedL1Header(ctx, latestMetadata.L1Head)
	if err != nil {
		return errors.WithStack(err)
	}
	// The LatestL1Header must be self-consistent: ConsensusUpdate and ExecutionUpdate
	// must describe the same finalized header. The snapshot update
	// carries the next_sync_committee needed for L1 verification, so build all three
	// from the snapshot's finalized header (GetFinalizedL1Header builds the execution
	// update from the finality update, whose finalized header may differ).
	l1Header.ConsensusUpdate = lcUpdateSnapshot.ToProto()
	snapshotExecutionUpdate, err := lcrelay.BuildExecutionUpdateFromFinalizedHeader(ctx, config.L1Client.Client(), &lcUpdateSnapshot.FinalizedHeader, true)
	if err != nil {
		return errors.WithStack(err)
	}
	l1Header.ExecutionUpdate = snapshotExecutionUpdate
	fmt.Printf("l1 state root=%s\n", common.Bytes2Hex(l1Header.ExecutionUpdate.StateRoot))

	// The trusted state has to hold the committee that signed this header. A light client
	// update is signed a period after the header it finalizes, and a state built at period p
	// verifies signatures from p+1, so start from the period before the signature's.
	signaturePeriod := config.ProverL1Client.PeriodAtSlot(l1Header.ConsensusUpdate.SignatureSlot)
	if signaturePeriod == 0 {
		return errors.New("signature slot is in the first sync committee period")
	}
	l1InitialState, err := config.ProverL1Client.BuildInitialStateAtPeriod(ctx, signaturePeriod-1)
	if err != nil {
		return errors.WithStack(err)
	}
	l1Config, err := config.ProverL1Client.BuildL1Config(l1InitialState, 0, 86400*time.Second)
	if err != nil {
		return errors.WithStack(err)
	}
	l1Header.TrustedSyncCommittee = &lctypes.TrustedSyncCommittee{
		// L1 verification ignores the height, but TrustedSyncCommittee::validate
		// requires it to be present with revision_number == 0.
		TrustedHeight: &types2.Height{RevisionNumber: 0, RevisionHeight: 0},
		IsNext:        true,
		SyncCommittee: &lctypes.SyncCommittee{
			Pubkeys:         l1InitialState.NextSyncCommittee.Pubkeys,
			AggregatePubkey: l1InitialState.NextSyncCommittee.AggregatePubkey,
		},
	}

	// Get resolved
	superRoot, resolvedFaultDisputeGame, caller, err := l2.CreateGameProof(ctx, gameType, config, l1Header.ExecutionUpdate, results[0])
	if err != nil {
		return errors.WithStack(err)
	}
	// A Super Root game identifies its proposal by timestamp. The trusted consensus
	// state has to sit before it, so anchor it one L2 block earlier.
	resolvedL2, err := l2.FindL2BlockByTimestamp(ctx, config.L2Client, superRoot.Timestamp)
	if err != nil {
		return errors.WithStack(err)
	}
	trustedL2Num := new(big.Int).Sub(resolvedL2, big.NewInt(1))
	trustedL2Header, err := config.L2Client.HeaderByNumber(ctx, trustedL2Num)
	if err != nil {
		return errors.WithStack(err)
	}
	l2ChainID, err := config.L2Client.ChainID(ctx)
	if err != nil {
		return errors.WithStack(err)
	}
	fmt.Printf("resolved l2=%d timestamp=%d, trusted l2=%d timestamp=%d\n",
		resolvedL2, superRoot.Timestamp, trustedL2Num, trustedL2Header.Time)

	// Get sealedAt
	submittedL1, err := caller.L1Head(nil)
	if err != nil {
		return errors.WithStack(err)
	}

	submittedL1EthHeader, err := config.L1Client.HeaderByHash(ctx, submittedL1)
	if err != nil {
		return errors.WithStack(err)
	}
	submittedL1EthHeader, err = config.L1Client.HeaderByNumber(ctx, big.NewInt(submittedL1EthHeader.Number.Int64()+1))
	if err != nil {
		return errors.WithStack(err)
	}
	submittedL1 = submittedL1EthHeader.Hash()
	fmt.Printf("submittedL1=%s, currentL1=%d\n", submittedL1EthHeader.Number.String(), l1Header.ExecutionUpdate.BlockNumber)

	submittedL1Header := &types.L1Header{
		ExecutionUpdate: &lctypes.ExecutionUpdate{
			BlockNumber: submittedL1EthHeader.Number.Uint64(),
			StateRoot:   submittedL1EthHeader.Root[:],
		},
	}
	_, sealedFaultDisputeGame, _, err := l2.CreateGameProof(ctx, gameType, config, submittedL1Header.ExecutionUpdate, results[0])
	if err != nil {
		return errors.WithStack(err)
	}

	l1History, err := createL1History(ctx, config, l1Header.ExecutionUpdate.BlockNumber, submittedL1EthHeader.Number)
	if err != nil {
		return errors.WithStack(err)
	}
	if len(l1History) == 0 {
		return errors.New("l1 history is empty")
	}

	misbehaviour := types.Misbehaviour{
		ClientId: "optimism-01",
		TrustedHeight: &types2.Height{
			RevisionNumber: 0,
			RevisionHeight: trustedL2Num.Uint64(),
		},
		LatestL1Header:        l1Header,
		SuperRootProof:        superRoot.Raw,
		FaultDisputeGameProof: resolvedFaultDisputeGame,
		SubmittedL1Proof:      sealedFaultDisputeGame,
		L1HeaderHistory:       l1History,
	}
	clientMessage, err := types2.PackClientMessage(&misbehaviour)
	if err != nil {
		return errors.WithStack(err)
	}

	cs := &types.ClientState{
		// the light client picks this chain's output root out of the super root proof by chain id
		ChainId:                l2ChainID.Uint64(),
		LatestHeight:           misbehaviour.TrustedHeight,
		L1Config:               l1Config,
		FaultDisputeGameConfig: config.ToFaultDisputeGameConfig(),
	}

	consState := types.ConsensusState{
		SuperRoot: make([]byte, 32), // unused: a future game is judged by timestamp alone
		// The light client compares this against the resolved super root's timestamp
		Timestamp:              trustedL2Header.Time,
		L1Slot:                 l1InitialState.Slot,
		L1CurrentSyncCommittee: l1InitialState.CurrentSyncCommittee.AggregatePubkey,
		L1NextSyncCommittee:    l1InitialState.NextSyncCommittee.AggregatePubkey,
		L1Timestamp:            l1InitialState.Timestamp,
		L1Origin:               submittedL1EthHeader.Number.Uint64() + 1,
		StorageRoot:            make([]byte, 32), // unused
	}

	misbehaviourBytes, err := clientMessage.Marshal()
	if err != nil {
		return errors.WithStack(err)
	}
	if err = os.WriteFile("submit_misbehaviour_future.bin", misbehaviourBytes, 0644); err != nil {
		return errors.WithStack(err)
	}

	csBytes, err := cs.Marshal()
	if err != nil {
		return errors.WithStack(err)
	}
	consStateBytes, err := consState.Marshal()
	if err != nil {
		return errors.WithStack(err)
	}
	fmt.Printf("ClientState: %s\n", common.Bytes2Hex(csBytes))
	fmt.Printf("ConsState: %s\n", common.Bytes2Hex(consStateBytes))
	fmt.Printf("now: %d\n", time.Now().Unix())

	// The optimism-elc e2e test reads the client message from the .bin and the
	// initial state (client_state / consensus_state / now) from the .json.
	output := struct {
		Now            int64  `json:"now"`
		ClientState    string `json:"client_state"`
		ConsensusState string `json:"consensus_state"`
	}{
		Now:            time.Now().Unix(),
		ClientState:    common.Bytes2Hex(csBytes),
		ConsensusState: common.Bytes2Hex(consStateBytes),
	}
	encodedOutput, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return errors.WithStack(err)
	}
	if err = os.WriteFile("submit_misbehaviour_future.json", encodedOutput, 0644); err != nil {
		return errors.WithStack(err)
	}

	// The future case triggers on the timestamp of the resolved super root, so the
	// not-misbehaviour counterpart is the same client message replayed against a trusted
	// consensus state that already covers that timestamp.
	consState.Timestamp = superRoot.Timestamp
	notMisbehaviourConsStateBytes, err := consState.Marshal()
	if err != nil {
		return errors.WithStack(err)
	}
	output.ConsensusState = common.Bytes2Hex(notMisbehaviourConsStateBytes)
	encodedOutput, err = json.MarshalIndent(output, "", "  ")
	if err != nil {
		return errors.WithStack(err)
	}
	if err = os.WriteFile("submit_misbehaviour_not_misbehaviour_future.json", encodedOutput, 0644); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

func createL1History(ctx context.Context, config *l2.Config, resolvedNum uint64, sealedNum *big.Int) ([][]byte, error) {

	history := make([][]byte, 0)
	diff := int64(resolvedNum) - sealedNum.Int64()
	for i := int64(0); i <= diff; i++ {
		header, err := config.L1Client.HeaderByNumber(ctx, big.NewInt(int64(resolvedNum)-i))
		if err != nil {
			return nil, errors.WithStack(err)
		}
		encoded, err := rlp.EncodeToBytes(header)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		history = append(history, encoded)
	}
	return history, nil
}

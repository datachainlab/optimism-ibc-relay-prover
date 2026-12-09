package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/cockroachdb/errors"
	types2 "github.com/cosmos/ibc-go/v8/modules/core/02-client/types"
	lctypes "github.com/datachainlab/ethereum-light-client-types/prover/types"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/prover/l1"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/prover/l2"
	"github.com/datachainlab/optimism-ibc-relay-prover/module/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/hyperledger-labs/yui-relayer/log"
)

func main() {
	_ = log.InitLogger("debug", "text", "stdout", false)
	ctx := context.Background()
	if err := run(ctx); err != nil {
		fmt.Printf("Error: %v\n", err)
	}
}

type HostPort struct {
	L1BeaconPort int `json:"l1BeaconPort"`
	L1GethPort   int `json:"l1GethPort"`
	L2GethPort   int `json:"l2GethPort"`
}

func run(ctx context.Context) error {
	hostPortJson, err := os.ReadFile("../hostPort.json")
	if err != nil {
		return errors.WithStack(err)
	}
	var hostPort HostPort
	if err = json.Unmarshal(hostPortJson, &hostPort); err != nil {
		return errors.WithStack(err)
	}

	proverL1Client, err := l1.NewL1Client(ctx,
		fmt.Sprintf("http://localhost:%d", hostPort.L1BeaconPort),
		fmt.Sprintf("http://localhost:%d", hostPort.L1GethPort),
		10*time.Second,

		"http://localhost:10080",
		nil,
		log.GetLogger().WithModule("l1"),
	)
	if err != nil {
		return errors.WithStack(err)
	}
	proverL2Client := l2.NewL2Client(nil,
		10*time.Second,
		10*time.Second,
		"http://localhost:10080",
		"",
		// An L1 misbehaviour never reads a super root, so it needs no supernode.
		"",
		log.GetLogger().WithModule("l2"),
	)
	latestMetadata, err := proverL2Client.GetLatestPreimageMetadata(ctx)
	if err != nil {
		return errors.WithStack(err)
	}

	l1Header1, _, lcUpdate, err := proverL1Client.GetFinalizedL1Header(ctx, latestMetadata.L1Head)
	if err != nil {
		return errors.WithStack(err)
	}
	l1Header2, _, _, err := proverL1Client.GetFinalizedL1Header(ctx, latestMetadata.L1Head)
	if err != nil {
		return errors.WithStack(err)
	}

	l1InitialState, err := proverL1Client.BuildInitialState(ctx, l1Header1.ExecutionUpdate.BlockNumber)
	if err != nil {
		return errors.WithStack(err)
	}
	l1Config, err := proverL1Client.BuildL1Config(l1InitialState, 0, 86400*time.Second)
	if err != nil {
		return errors.WithStack(err)
	}

	l1Header1.TrustedSyncCommittee = &lctypes.TrustedSyncCommittee{
		IsNext: true,
		SyncCommittee: &lctypes.SyncCommittee{
			Pubkeys:         l1InitialState.NextSyncCommittee.Pubkeys,
			AggregatePubkey: l1InitialState.NextSyncCommittee.AggregatePubkey,
		},
	}
	l1Header1.ConsensusUpdate = lcUpdate.ToProto()
	l1Header2.TrustedSyncCommittee = l1Header1.TrustedSyncCommittee

	// Change for misbehavior detection
	l1Header2.ConsensusUpdate.FinalizedHeader.ProposerIndex = l1Header1.ConsensusUpdate.FinalizedHeader.ProposerIndex + 1

	trustedHeight := &types2.Height{
		RevisionNumber: 0,
		RevisionHeight: 100,
	}
	l1Header1.TrustedSyncCommittee.TrustedHeight = trustedHeight
	misbehaviour := types.FinalizedHeaderMisbehaviour{
		ClientId:             "optimism-01",
		TrustedSyncCommittee: l1Header1.TrustedSyncCommittee,
		ConsensusUpdate_1:    l1Header1.ConsensusUpdate,
		ConsensusUpdate_2:    l1Header2.ConsensusUpdate,
	}
	clientMessage, err := types2.PackClientMessage(&misbehaviour)
	if err != nil {
		return errors.WithStack(err)
	}

	cs := &types.ClientState{
		LatestHeight: trustedHeight,
		L1Config:     l1Config,
	}
	consState := types.ConsensusState{
		L1Slot:                 l1InitialState.Slot,
		L1CurrentSyncCommittee: l1InitialState.CurrentSyncCommittee.AggregatePubkey,
		L1NextSyncCommittee:    l1InitialState.NextSyncCommittee.AggregatePubkey,
		L1Timestamp:            l1InitialState.Timestamp,
		// unused
		SuperRoot:   make([]byte, 32),
		StorageRoot: make([]byte, 32),
	}

	misbehaviourBytes, err := clientMessage.Marshal()
	if err != nil {
		return errors.WithStack(err)
	}
	if err = os.WriteFile("submit_misbehaviour_l1.bin", misbehaviourBytes, 0644); err != nil {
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

	return nil
}

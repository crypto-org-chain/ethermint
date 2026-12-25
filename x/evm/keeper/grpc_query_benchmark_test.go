package keeper_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/evmos/ethermint/server/config"
	"github.com/evmos/ethermint/x/evm/types"
)

var benchRecipient = common.HexToAddress("0x378c50D9264C63F3F92B806d4ee56E9D86FfB3Ec")

func BenchmarkEstimateGas(b *testing.B) {
	testCases := []struct {
		name string
		args func(suite *KeeperBenchmarkTestSuite, contract common.Address) types.TransactionArgs
	}{
		{
			name: "erc20 transfer",
			args: func(suite *KeeperBenchmarkTestSuite, contract common.Address) types.TransactionArgs {
				input, err := types.ERC20Contract.ABI.Pack("transfer", benchRecipient, big.NewInt(1000))
				require.NoError(b, err)
				return types.TransactionArgs{From: &suite.Address, To: &contract, Data: (*hexutil.Bytes)(&input)}
			},
		},
		{
			name: "plain transfer",
			args: func(suite *KeeperBenchmarkTestSuite, _ common.Address) types.TransactionArgs {
				return types.TransactionArgs{From: &suite.Address, To: &benchRecipient, Value: (*hexutil.Big)(big.NewInt(1))}
			},
		},
	}
	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			suite, contract := setupContract(b)
			args := tc.args(suite, contract)
			bz, err := json.Marshal(&args)
			require.NoError(b, err)
			req := &types.EthCallRequest{
				Args:            bz,
				GasCap:          config.DefaultGasCap,
				ProposerAddress: suite.Ctx.BlockHeader().ProposerAddress,
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx, _ := suite.Ctx.CacheContext()
				_, err := suite.App.EvmKeeper.EstimateGas(ctx, req)
				require.NoError(b, err)
			}
		})
	}
}

func BenchmarkTraceTxPredecessors(b *testing.B) {
	for _, n := range []int{0, 20, 100} {
		b.Run(fmt.Sprintf("predecessors=%d", n), func(b *testing.B) {
			suite, contract := setupContract(b)
			chainID := suite.App.EvmKeeper.ChainID()
			signer := ethtypes.LatestSignerForChainID(chainID)
			nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
			input, err := types.ERC20Contract.ABI.Pack("transfer", benchRecipient, big.NewInt(1000))
			require.NoError(b, err)
			newTransfer := func(nonce uint64) *types.MsgEthereumTx {
				tx := types.NewTx(chainID, nonce, &contract, big.NewInt(0), 100000, big.NewInt(1), nil, nil, input, nil)
				tx.From = suite.Address.Bytes()
				require.NoError(b, tx.Sign(signer, suite.Signer))
				return tx
			}
			predecessors := make([]*types.MsgEthereumTx, n)
			for i := range predecessors {
				predecessors[i] = newTransfer(nonce + uint64(i))
			}
			req := &types.QueryTraceTxRequest{
				Msg:             newTransfer(nonce + uint64(n)),
				Predecessors:    predecessors,
				BlockNumber:     suite.Ctx.BlockHeight(),
				BlockTime:       suite.Ctx.BlockTime(),
				ProposerAddress: suite.Ctx.BlockHeader().ProposerAddress,
				TraceConfig:     &types.TraceConfig{},
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx, _ := suite.Ctx.CacheContext()
				_, err := suite.App.EvmKeeper.TraceTx(ctx, req)
				require.NoError(b, err)
			}
		})
	}
}

package keeper_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethlogger "github.com/ethereum/go-ethereum/eth/tracers/logger"
	ethparams "github.com/ethereum/go-ethereum/params"
	"github.com/evmos/ethermint/tests"
	"github.com/evmos/ethermint/testutil"
	"github.com/evmos/ethermint/x/evm"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
	"github.com/stretchr/testify/suite"
)

type ABCITestSuite struct {
	testutil.BaseTestSuite
}

func TestABCITestSuite(t *testing.T) {
	suite.Run(t, new(ABCITestSuite))
}

func (suite *ABCITestSuite) TestInitGenesis() {
	suite.SetupTest()
	em := suite.Ctx.EventManager()
	suite.Require().Equal(0, len(em.Events()))

	suite.Require().NoError(suite.App.EvmKeeper.EndBlock(suite.Ctx))

	// should emit 1 EventTypeBlockBloom event on EndBlock
	suite.Require().Equal(1, len(em.Events()))
	suite.Require().Equal(evmtypes.EventTypeBlockBloom, em.Events()[0].Type)
}

func (suite *ABCITestSuite) TestHistoryContractServesParentHashes() {
	suite.SetupTest()
	k := suite.App.EvmKeeper
	window := k.GetParams(suite.Ctx).EffectiveHistoryServeWindow()
	n := window + 5
	oldest := n - window

	hashOf := func(height uint64) common.Hash {
		return common.BytesToHash([]byte(fmt.Sprintf("block %d", height)))
	}
	block := func(height uint64) sdk.Context {
		return suite.Ctx.WithBlockHeight(int64(height)).WithHeaderHash(hashOf(height).Bytes())
	}
	historyInput := func(num uint64) []byte {
		return common.BigToHash(new(big.Int).SetUint64(num)).Bytes()
	}

	// Each query runs on a branch of ctx, as gRPC queries do, at EVM block height ctx.BlockHeight().
	ethCall := func(ctx sdk.Context, num uint64) []byte {
		ctx, _ = ctx.CacheContext()
		input := hexutil.Bytes(historyInput(num))
		args, err := json.Marshal(&evmtypes.TransactionArgs{To: &ethparams.HistoryStorageAddress, Data: &input})
		suite.Require().NoError(err)
		res, err := k.EthCall(ctx, &evmtypes.EthCallRequest{Args: args, GasCap: 25_000_000})
		suite.Require().NoError(err)
		suite.Require().Empty(res.VmError)
		return res.Ret
	}
	traceCall := func(ctx sdk.Context, num uint64) []byte {
		ctx, _ = ctx.CacheContext()
		input := hexutil.Bytes(historyInput(num))
		args, err := json.Marshal(&evmtypes.TransactionArgs{To: &ethparams.HistoryStorageAddress, Data: &input})
		suite.Require().NoError(err)
		res, err := k.TraceCall(ctx, &evmtypes.QueryTraceCallRequest{
			Args:        args,
			GasCap:      25_000_000,
			BlockNumber: ctx.BlockHeight(),
			BlockTime:   ctx.BlockTime(),
		})
		suite.Require().NoError(err)
		var result ethlogger.ExecutionResult
		suite.Require().NoError(json.Unmarshal(res.Data, &result))
		suite.Require().False(result.Failed)
		return result.ReturnValue
	}
	signedHistoryTx := func(num uint64) *evmtypes.MsgEthereumTx {
		from, priv := tests.NewAddrKey()
		tx := evmtypes.NewTx(k.ChainID(), 0, &ethparams.HistoryStorageAddress, nil, 100_000, big.NewInt(0), nil, nil, historyInput(num), nil)
		tx.From = from.Bytes()
		suite.Require().NoError(tx.Sign(ethtypes.LatestSignerForChainID(k.ChainID()), tests.NewSigner(priv)))
		return tx
	}
	traceTx := func(ctx sdk.Context, num uint64) []byte {
		ctx, _ = ctx.CacheContext()
		res, err := k.TraceTx(ctx, &evmtypes.QueryTraceTxRequest{
			Msg:         signedHistoryTx(num),
			BlockNumber: ctx.BlockHeight(),
			BlockTime:   ctx.BlockTime(),
		})
		suite.Require().NoError(err)
		var result ethlogger.ExecutionResult
		suite.Require().NoError(json.Unmarshal(res.Data, &result))
		suite.Require().False(result.Failed)
		return result.ReturnValue
	}
	traceBlock := func(ctx sdk.Context, num uint64) []byte {
		ctx, _ = ctx.CacheContext()
		res, err := k.TraceBlock(ctx, &evmtypes.QueryTraceBlockRequest{
			Txs:         []*evmtypes.MsgEthereumTx{signedHistoryTx(num)},
			BlockNumber: ctx.BlockHeight(),
			BlockTime:   ctx.BlockTime(),
		})
		suite.Require().NoError(err)
		var results []struct {
			Result ethlogger.ExecutionResult `json:"result"`
			Error  string                    `json:"error"`
		}
		suite.Require().NoError(json.Unmarshal(res.Data, &results))
		suite.Require().Len(results, 1)
		suite.Require().Empty(results[0].Error)
		suite.Require().False(results[0].Result.Failed)
		return results[0].Result.ReturnValue
	}

	type query struct {
		name string
		call func(sdk.Context, uint64) []byte
		num  uint64
	}
	assertServes := func(stage string, ctx sdk.Context, queries ...query) {
		for _, q := range queries {
			suite.Run(fmt.Sprintf("%s: %s for block %d", stage, q.name, q.num), func() {
				suite.Require().Equal(hashOf(q.num).Bytes(), q.call(ctx, q.num))
			})
		}
	}

	for _, height := range []uint64{oldest, oldest + 1, n - 1} {
		suite.Require().NoError(k.BeginBlock(block(height)))
		suite.Require().NoError(k.EndBlock(block(height)))
	}

	ctx := block(n)
	suite.Require().NoError(k.BeginBlock(ctx))
	assertServes("txs of block N", ctx,
		query{"eth_call", ethCall, oldest},
		query{"eth_call", ethCall, n - 1},
	)

	// geth writes hash(N) only when block N+1 starts, so calls on the latest state still see hash(N-window).
	suite.Require().NoError(k.EndBlock(ctx))

	// Genesis carries no legacy header hashes, so the export must hold hash(N); the checks after it show the live
	// state is unchanged.
	suite.Run("genesis export after block N", func() {
		slot := common.BigToHash(new(big.Int).SetUint64(n % window))
		var exported common.Hash
		for _, acc := range evm.ExportGenesis(ctx, k, suite.App.AccountKeeper).Accounts {
			if common.HexToAddress(acc.Address) != ethparams.HistoryStorageAddress {
				continue
			}
			for _, st := range acc.Storage {
				if common.HexToHash(st.Key) == slot {
					exported = common.HexToHash(st.Value)
				}
			}
		}
		suite.Require().Equal(hashOf(n), exported)
	})
	assertServes("latest state after block N", ctx,
		query{"eth_call", ethCall, oldest},
		query{"eth_call", ethCall, n - 1},
		query{"debug_traceCall", traceCall, oldest},
	)

	// Traces replay block N+1 on the state after block N, so they must store hash(N) first.
	replay := ctx.WithBlockHeight(int64(n + 1))
	assertServes("trace of block N+1", replay,
		query{"debug_traceTransaction", traceTx, n},
		query{"debug_traceBlock", traceBlock, n},
	)

	next := block(n + 1)
	suite.Require().NoError(k.BeginBlock(next))
	assertServes("txs of block N+1", next,
		query{"eth_call", ethCall, n},
	)
}

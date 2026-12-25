package keeper_test

import (
	"encoding/binary"
	"encoding/json"
	"math/big"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/evmos/ethermint/server/config"
	"github.com/evmos/ethermint/testutil"
	ethermint "github.com/evmos/ethermint/types"
	evmkeeper "github.com/evmos/ethermint/x/evm/keeper"
	"github.com/evmos/ethermint/x/evm/types"
)

type KeeperBenchmarkTestSuite struct {
	testutil.EVMTestSuiteWithAccountAndQueryClient
}

// deployTestMessageCall deploy a test erc20 contract and returns the contract address
func (suite *KeeperBenchmarkTestSuite) deployTestMessageCall(b *testing.B) common.Address {
	chainID := suite.App.EvmKeeper.ChainID()
	data := types.TestMessageCall.Bin
	args, err := json.Marshal(&types.TransactionArgs{
		From: &suite.Address,
		Data: (*hexutil.Bytes)(&data),
	})
	require.NoError(b, err)

	res, err := suite.EvmQueryClient.EstimateGas(suite.Ctx, &types.EthCallRequest{
		Args:            args,
		GasCap:          uint64(config.DefaultGasCap),
		ProposerAddress: suite.Ctx.BlockHeader().ProposerAddress,
	})
	require.NoError(b, err)

	nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
	erc20DeployTx := types.NewTxContract(
		chainID,
		nonce,
		nil,     // amount
		res.Gas, // gasLimit
		nil,     // gasPrice
		nil, nil,
		data, // input
		nil,  // accesses
	)
	erc20DeployTx.From = suite.Address.Bytes()
	err = erc20DeployTx.Sign(ethtypes.LatestSignerForChainID(chainID), suite.Signer)
	require.NoError(b, err)
	rsp, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, erc20DeployTx)
	require.NoError(b, err)
	require.Empty(b, rsp.VmError)
	return crypto.CreateAddress(suite.Address, nonce)
}

func setupFundedSuite(b *testing.B) *KeeperBenchmarkTestSuite {
	suite := KeeperBenchmarkTestSuite{}
	suite.SetupTest(b)

	amt := sdk.Coins{ethermint.NewPhotonCoinInt64(1000000000000000000)}
	err := suite.App.BankKeeper.MintCoins(suite.Ctx, types.ModuleName, amt)
	require.NoError(b, err)
	err = suite.App.BankKeeper.SendCoinsFromModuleToAccount(suite.Ctx, types.ModuleName, suite.Address.Bytes(), amt)
	require.NoError(b, err)
	return &suite
}

func setupContract(b *testing.B) (*KeeperBenchmarkTestSuite, common.Address) {
	suite := setupFundedSuite(b)
	contractAddr := suite.DeployTestContract(b, suite.Address, sdkmath.NewIntWithDecimal(1000, 18).BigInt(), false)
	suite.Commit(b)

	return suite, contractAddr
}

func setupTestMessageCall(b *testing.B) (*KeeperBenchmarkTestSuite, common.Address) {
	suite := setupFundedSuite(b)
	contractAddr := suite.deployTestMessageCall(b)
	suite.Commit(b)

	return suite, contractAddr
}

type TxBuilder func(suite *KeeperBenchmarkTestSuite, contract common.Address) *types.MsgEthereumTx

func doBenchmark(b *testing.B, txBuilder TxBuilder) {
	suite, contractAddr := setupContract(b)
	benchmarkEthereumTx(b, suite, txBuilder(suite, contractAddr))
}

func benchmarkEthereumTx(b *testing.B, suite *KeeperBenchmarkTestSuite, msg *types.MsgEthereumTx) {
	msg.From = suite.Address.Bytes()
	err := msg.Sign(ethtypes.LatestSignerForChainID(suite.App.EvmKeeper.ChainID()), suite.Signer)
	require.NoError(b, err)
	// Cache the block config on the parent context, as the first tx of a block does, so each
	// iteration's cache context doesn't rebuild it.
	_, err = suite.App.EvmKeeper.EVMBlockConfig(suite.Ctx, suite.App.EvmKeeper.ChainID())
	require.NoError(b, err)

	b.ResetTimer()
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		ctx, _ := suite.Ctx.CacheContext()

		fees := sdk.Coins{sdk.NewCoin(suite.EvmDenom(), sdkmath.NewIntFromBigInt(msg.GetFee()))}
		err = evmkeeper.DeductFees(suite.App.BankKeeper, ctx, msg.GetFrom(), fees)
		require.NoError(b, err)

		rsp, err := suite.App.EvmKeeper.EthereumTx(ctx, msg)
		require.NoError(b, err)
		require.False(b, rsp.Failed())
	}
}

func BenchmarkTokenTransfer(b *testing.B) {
	doBenchmark(b, func(suite *KeeperBenchmarkTestSuite, contract common.Address) *types.MsgEthereumTx {
		input, err := types.ERC20Contract.ABI.Pack("transfer", common.HexToAddress("0x378c50D9264C63F3F92B806d4ee56E9D86FfB3Ec"), big.NewInt(1000))
		require.NoError(b, err)
		nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
		return types.NewTx(suite.App.EvmKeeper.ChainID(), nonce, &contract, big.NewInt(0), 410000, big.NewInt(1), nil, nil, input, nil)
	})
}

func BenchmarkEmitLogs(b *testing.B) {
	doBenchmark(b, func(suite *KeeperBenchmarkTestSuite, contract common.Address) *types.MsgEthereumTx {
		input, err := types.ERC20Contract.ABI.Pack("benchmarkLogs", big.NewInt(1000))
		require.NoError(b, err)
		nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
		return types.NewTx(suite.App.EvmKeeper.ChainID(), nonce, &contract, big.NewInt(0), 4100000, big.NewInt(1), nil, nil, input, nil)
	})
}

func BenchmarkTokenTransferFrom(b *testing.B) {
	doBenchmark(b, func(suite *KeeperBenchmarkTestSuite, contract common.Address) *types.MsgEthereumTx {
		input, err := types.ERC20Contract.ABI.Pack("transferFrom", suite.Address, common.HexToAddress("0x378c50D9264C63F3F92B806d4ee56E9D86FfB3Ec"), big.NewInt(0))
		require.NoError(b, err)
		nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
		return types.NewTx(suite.App.EvmKeeper.ChainID(), nonce, &contract, big.NewInt(0), 410000, big.NewInt(1), nil, nil, input, nil)
	})
}

func BenchmarkTokenMint(b *testing.B) {
	doBenchmark(b, func(suite *KeeperBenchmarkTestSuite, contract common.Address) *types.MsgEthereumTx {
		input, err := types.ERC20Contract.ABI.Pack("mint", common.HexToAddress("0x378c50D9264C63F3F92B806d4ee56E9D86FfB3Ec"), big.NewInt(1000))
		require.NoError(b, err)
		nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
		return types.NewTx(suite.App.EvmKeeper.ChainID(), nonce, &contract, big.NewInt(0), 410000, big.NewInt(1), nil, nil, input, nil)
	})
}

func BenchmarkMessageCall(b *testing.B) {
	suite, contract := setupTestMessageCall(b)

	// 5000 iterations fit in params.MaxTxGas, the EIP-7825 per-tx cap.
	input, err := types.TestMessageCall.ABI.Pack("benchmarkMessageCall", big.NewInt(5000))
	require.NoError(b, err)
	nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
	msg := types.NewTx(suite.App.EvmKeeper.ChainID(), nonce, &contract, big.NewInt(0), params.MaxTxGas, big.NewInt(1), nil, nil, input, nil)
	benchmarkEthereumTx(b, suite, msg)
}

func BenchmarkBlockHash(b *testing.B) {
	suite := setupFundedSuite(b)
	suite.Commit(b)
	parent := uint64(suite.Ctx.BlockHeight()) - 1
	var slot common.Hash
	binary.BigEndian.PutUint64(slot[24:], parent%types.DefaultHistoryServeWindow)
	suite.App.EvmKeeper.SetState(suite.Ctx, params.HistoryStorageAddress, slot, common.HexToHash("0x01").Bytes())
	require.True(b, suite.App.EvmKeeper.GetAccount(suite.Ctx, params.HistoryStorageAddress).IsContract())

	// Init code that runs BLOCKHASH(NUMBER-1) 1000 times; each lookup misses the legacy store and reads the EIP-2935 contract.
	initCode := common.FromHex("6103e85b600143034050600190038060035700")
	nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
	msg := types.NewTxContract(suite.App.EvmKeeper.ChainID(), nonce, big.NewInt(0), 200000, big.NewInt(1), nil, nil, initCode, nil)
	benchmarkEthereumTx(b, suite, msg)
}

package ante_test

import (
	"math/big"
	"time"

	"github.com/cosmos/cosmos-sdk/client"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/evmos/ethermint/ante/interfaces"
	"github.com/evmos/ethermint/tests"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
)

func (suite *AnteTestSuite) TestEthSetupContextDecorator() {
	tx := evmtypes.NewTxContract(suite.app.EvmKeeper.ChainID(), 1, big.NewInt(10), 1000, big.NewInt(1), nil, nil, nil, nil)

	testCases := []struct {
		name    string
		tx      sdk.Tx
		expPass bool
	}{
		{
			"success - transaction implement GasTx",
			tx,
			true,
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			ctx, err := interfaces.SetupEthContext(suite.ctx)

			if tc.expPass {
				suite.Require().NoError(err)
				suite.Equal(storetypes.GasConfig{}, ctx.KVGasConfig())
				suite.Equal(storetypes.GasConfig{}, ctx.TransientKVGasConfig())
			} else {
				suite.Require().Error(err)
			}
		})
	}
}

func (suite *AnteTestSuite) TestValidateBasicDecorator() {
	addr, privKey := tests.NewAddrKey()

	signedTx := evmtypes.NewTxContract(suite.app.EvmKeeper.ChainID(), 1, big.NewInt(10), 1000, big.NewInt(1), nil, nil, nil, nil)
	signedTx.From = addr.Bytes()
	err := signedTx.Sign(suite.ethSigner, tests.NewSigner(privKey))
	suite.Require().NoError(err)

	unprotectedTx := evmtypes.NewTxContract(nil, 1, big.NewInt(10), 1000, big.NewInt(1), nil, nil, nil, nil)
	unprotectedTx.From = addr.Bytes()
	err = unprotectedTx.Sign(ethtypes.HomesteadSigner{}, tests.NewSigner(privKey))
	suite.Require().NoError(err)

	rewrap := func(malleate func(client.TxBuilder)) sdk.Tx {
		builder := suite.clientCtx.TxConfig.NewTxBuilder()
		_, err := unprotectedTx.BuildTx(builder, evmtypes.DefaultEVMDenom)
		suite.Require().NoError(err)
		malleate(builder)
		return builder.GetTx()
	}
	tmTx := rewrap(func(client.TxBuilder) {})
	// The Ethereum signature does not cover these body fields, so anyone can set them on a pending tx.
	unorderedTx := rewrap(func(b client.TxBuilder) { b.SetUnordered(true) })
	timeoutTx := rewrap(func(b client.TxBuilder) { b.SetTimeoutTimestamp(suite.ctx.BlockTime().Add(time.Hour)) })

	testCases := []struct {
		name                string
		tx                  sdk.Tx
		allowUnprotectedTxs bool
		reCheckTx           bool
		expErr              string
		expErrIs            error
	}{
		{"invalid transaction type", &invalidTx{}, false, false, "didn't implement interface protoTxProvider", errortypes.ErrUnknownRequest},
		{
			"invalid sender",
			evmtypes.NewTx(suite.app.EvmKeeper.ChainID(), 1, &addr, big.NewInt(10), 1000, big.NewInt(1), nil, nil, nil, nil),
			true,
			false,
			"sender address is missing",
			errortypes.ErrInvalidRequest,
		},
		{"invalid, reject unprotected txs", tmTx, false, false, "rejected unprotected Ethereum transaction", errortypes.ErrNotSupported},
		{"successful, allow unprotected txs", tmTx, true, false, "", nil},
		{"invalid, unordered body", unorderedTx, true, false, "Unordered should be false", errortypes.ErrInvalidRequest},
		{"invalid, body timeout timestamp", timeoutTx, true, false, "TimeoutTimestamp should be nil", errortypes.ErrInvalidRequest},
		{"successful, recheck skips body validation", unorderedTx, true, true, "", nil},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.evmParamsOption = func(params *evmtypes.Params) {
				params.AllowUnprotectedTxs = tc.allowUnprotectedTxs
			}
			suite.SetupTest()

			evmParams := suite.app.EvmKeeper.GetParams(suite.ctx)
			chainID := suite.app.EvmKeeper.ChainID()
			chainCfg := evmParams.GetChainConfig()
			ethCfg := chainCfg.EthereumConfig(chainID)
			baseFee := suite.app.EvmKeeper.GetBaseFee(suite.ctx, ethCfg)

			err := interfaces.ValidateEthBasic(suite.ctx.WithIsReCheckTx(tc.reCheckTx), tc.tx, &evmParams, baseFee)

			if tc.expErr == "" {
				suite.Require().NoError(err)
			} else {
				suite.Require().ErrorContains(err, tc.expErr)
				suite.Require().ErrorIs(err, tc.expErrIs)
			}
		})
	}
	suite.evmParamsOption = nil
}

package ante_test

import (
	"math/big"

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

	unprotectedTx := evmtypes.NewTxContract(nil, 1, big.NewInt(10), 1000, big.NewInt(1), nil, nil, nil, nil)
	unprotectedTx.From = addr.Bytes()
	err := unprotectedTx.Sign(ethtypes.HomesteadSigner{}, tests.NewSigner(privKey))
	suite.Require().NoError(err)

	buildTx := func(unordered bool) sdk.Tx {
		builder := suite.clientCtx.TxConfig.NewTxBuilder()
		_, err := unprotectedTx.BuildTx(builder, evmtypes.DefaultEVMDenom)
		suite.Require().NoError(err)
		builder.SetUnordered(unordered)
		return builder.GetTx()
	}
	tmTx, unorderedTx := buildTx(false), buildTx(true)

	testCases := []struct {
		name                string
		tx                  sdk.Tx
		allowUnprotectedTxs bool
		reCheckTx           bool
		// unencodable txs run with no tx bytes; they fail before the encoding check.
		unencodable bool
		// expErr is empty when the tx must pass.
		expErr   string
		expErrIs error
	}{
		{
			name: "invalid transaction type", tx: &invalidTx{}, unencodable: true,
			expErr: "invalid message type", expErrIs: errortypes.ErrUnknownRequest,
		},
		{
			name:                "invalid sender",
			tx:                  evmtypes.NewTx(suite.app.EvmKeeper.ChainID(), 1, &addr, big.NewInt(10), 1000, big.NewInt(1), nil, nil, nil, nil),
			allowUnprotectedTxs: true, unencodable: true,
			expErr: "sender address is missing", expErrIs: errortypes.ErrInvalidRequest,
		},
		{
			name: "invalid, reject unprotected txs", tx: tmTx,
			expErr: "rejected unprotected Ethereum transaction", expErrIs: errortypes.ErrNotSupported,
		},
		{name: "successful, allow unprotected txs", tx: tmTx, allowUnprotectedTxs: true},
		{
			name: "invalid, unordered body", tx: unorderedTx, allowUnprotectedTxs: true,
			expErr: nonCanonical, expErrIs: errortypes.ErrInvalidRequest,
		},
		{name: "successful, recheck skips body validation", tx: unorderedTx, allowUnprotectedTxs: true, reCheckTx: true},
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

			ctx := suite.ctx.WithIsReCheckTx(tc.reCheckTx)
			if tc.unencodable {
				_, err := suite.clientCtx.TxConfig.TxEncoder()(tc.tx)
				suite.Require().Error(err)
			} else {
				ctx = suite.withTxBytes(ctx, tc.tx)
			}
			err := interfaces.ValidateEthBasic(ctx, tc.tx, &evmParams, baseFee)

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

package ante_test

import (
	"math/big"
	"time"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cosmos/cosmos-sdk/client"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/evmos/ethermint/ante/interfaces"
	"github.com/evmos/ethermint/tests"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
	"github.com/holiman/uint256"
	"google.golang.org/protobuf/encoding/protowire"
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

func (suite *AnteTestSuite) TestCheckTxCanonicalEthTx() {
	unknownField := protowire.AppendTag(nil, 1024, protowire.BytesType)
	unknownField = protowire.AppendBytes(unknownField, make([]byte, 100))

	marshal := func(body *txtypes.TxBody) []byte {
		bz, err := body.Marshal()
		suite.Require().NoError(err)
		return bz
	}
	chainID := uint256.MustFromBig(suite.app.EvmKeeper.ChainID())
	to := common.Address{1}
	legacy := &ethtypes.LegacyTx{Gas: 100000, GasPrice: big.NewInt(1e10), To: &to}
	authorityKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	authority, err := ethtypes.SignSetCode(authorityKey, ethtypes.SetCodeAuthorization{ChainID: *chainID, Address: to})
	suite.Require().NoError(err)

	for _, tc := range []struct {
		name     string
		txs      []ethtypes.TxData
		malleate func(raw *txtypes.TxRaw, body *txtypes.TxBody)
		expErr   *errorsmod.Error
	}{
		{"legacy", []ethtypes.TxData{legacy}, nil, nil},
		{"dynamic fee with an access list", []ethtypes.TxData{&ethtypes.DynamicFeeTx{
			ChainID: chainID.ToBig(), Gas: 100000, GasFeeCap: big.NewInt(1e10), GasTipCap: big.NewInt(1), To: &to,
			AccessList: ethtypes.AccessList{{Address: to, StorageKeys: []common.Hash{{1}}}},
		}}, nil, nil},
		{"set code", []ethtypes.TxData{&ethtypes.SetCodeTx{
			ChainID: chainID, Gas: 100000, GasFeeCap: uint256.NewInt(1e10), GasTipCap: uint256.NewInt(1), To: to,
			AuthList: []ethtypes.SetCodeAuthorization{authority},
		}}, nil, nil},
		{"batch", []ethtypes.TxData{
			legacy, &ethtypes.LegacyTx{Nonce: 1, Gas: 100000, GasPrice: big.NewInt(1e10), To: &to},
		}, nil, nil},
		{"unknown field in the body", []ethtypes.TxData{legacy}, func(raw *txtypes.TxRaw, _ *txtypes.TxBody) {
			raw.BodyBytes = append(raw.BodyBytes, unknownField...)
		}, errortypes.ErrInvalidRequest},
		{"unknown field in the msg", []ethtypes.TxData{legacy}, func(raw *txtypes.TxRaw, body *txtypes.TxBody) {
			body.Messages[0].Value = append(body.Messages[0].Value, unknownField...)
			raw.BodyBytes = marshal(body)
		}, errortypes.ErrInvalidRequest},
		{"unknown field in the msg Any", []ethtypes.TxData{legacy}, func(raw *txtypes.TxRaw, body *txtypes.TxBody) {
			body.Messages[0].XXX_unrecognized = unknownField
			raw.BodyBytes = marshal(body)
		}, errortypes.ErrInvalidRequest},
		{"unknown field in the extension option", []ethtypes.TxData{legacy}, func(raw *txtypes.TxRaw, body *txtypes.TxBody) {
			body.ExtensionOptions[0].Value = unknownField
			raw.BodyBytes = marshal(body)
		}, errortypes.ErrInvalidRequest},
	} {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			var (
				msgs   []sdk.Msg
				feeAmt = new(big.Int)
				gas    uint64
			)
			builder := suite.clientCtx.TxConfig.NewTxBuilder()
			for _, txData := range tc.txs {
				msg := evmtypes.NewTxWithData(txData)
				msg.From = suite.priv.PubKey().Address().Bytes()
				suite.Require().NoError(msg.Sign(suite.ethSigner, tests.NewSigner(suite.priv)))
				_, err := msg.BuildTx(builder, evmtypes.DefaultEVMDenom)
				suite.Require().NoError(err)
				msgs = append(msgs, msg)
				feeAmt.Add(feeAmt, msg.GetFee())
				gas += msg.GetGas()
			}
			suite.Require().NoError(builder.SetMsgs(msgs...))
			builder.SetFeeAmount(sdk.NewCoins(sdk.NewCoin(evmtypes.DefaultEVMDenom, sdkmath.NewIntFromBigInt(feeAmt))))
			builder.SetGasLimit(gas)
			bz, err := suite.clientCtx.TxConfig.TxEncoder()(builder.GetTx())
			suite.Require().NoError(err)
			if tc.malleate != nil {
				var (
					raw  txtypes.TxRaw
					body txtypes.TxBody
				)
				suite.Require().NoError(raw.Unmarshal(bz))
				suite.Require().NoError(body.Unmarshal(raw.BodyBytes))
				tc.malleate(&raw, &body)
				bz, err = raw.Marshal()
				suite.Require().NoError(err)
			}

			res, err := suite.app.CheckTx(&abci.RequestCheckTx{Tx: bz, Type: abci.CheckTxType_New})
			suite.Require().NoError(err)
			if tc.expErr == nil {
				suite.Require().Equal(abci.CodeTypeOK, res.Code, res.Log)
			} else {
				suite.Require().Equal(tc.expErr.Codespace(), res.Codespace, res.Log)
				suite.Require().Equal(tc.expErr.ABCICode(), res.Code, res.Log)
			}

			// A block may hold any encoding.
			tx, err := suite.clientCtx.TxConfig.TxDecoder()(bz)
			suite.Require().NoError(err)
			evmParams := suite.app.EvmKeeper.GetParams(suite.ctx)
			ctx := suite.ctx.WithIsCheckTx(false).WithExecMode(sdk.ExecModeFinalize).WithTxBytes(bz)
			suite.Require().NoError(interfaces.ValidateEthBasic(ctx, tx, &evmParams, new(big.Int)))
		})
	}
}

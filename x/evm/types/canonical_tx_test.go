package types_test

import (
	"encoding/json"
	"math/big"
	"strconv"

	sdkmath "cosmossdk.io/math"
	"github.com/holiman/uint256"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/evmos/ethermint/x/evm/types"
)

func (suite *MsgsTestSuite) TestMsgEthereumTx_BuildTx() {
	const gas = uint64(100000)
	data := []byte("test")
	price := big.NewInt(2)
	feeOf := func(price int64) sdk.Coins {
		return sdk.NewCoins(sdk.NewCoin(types.DefaultEVMDenom, sdkmath.NewInt(price*int64(gas))))
	}

	testCases := []struct {
		name   string
		msg    *types.MsgEthereumTx
		expFee sdk.Coins
	}{
		{
			"legacy tx",
			types.NewTx(nil, 0, &suite.to, big.NewInt(1), gas, price, nil, nil, data, nil),
			feeOf(2),
		},
		{
			"access list tx",
			types.NewTx(suite.chainID, 1, &suite.to, nil, gas, price, nil, nil, data, &ethtypes.AccessList{{Address: suite.to}}),
			feeOf(2),
		},
		{
			"dynamic fee tx",
			types.NewTx(suite.chainID, 2, &suite.to, nil, gas, nil, big.NewInt(3), big.NewInt(1), data, nil),
			feeOf(3),
		},
		{
			"set code tx",
			types.NewTxWithData(&ethtypes.SetCodeTx{
				ChainID:   uint256.MustFromBig(suite.chainID),
				To:        suite.to,
				Gas:       gas,
				GasFeeCap: uint256.NewInt(4),
				GasTipCap: uint256.NewInt(1),
				AuthList:  []ethtypes.SetCodeAuthorization{{Address: suite.to, Nonce: 1}},
			}),
			feeOf(4),
		},
		{
			"contract creation",
			types.NewTxContract(suite.chainID, 3, nil, gas, price, nil, nil, data, nil),
			feeOf(2),
		},
		{
			"zero gas price has no fee coin",
			types.NewTx(nil, 4, &suite.to, nil, gas, big.NewInt(0), nil, nil, data, nil),
			sdk.Coins{},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			tc.msg.From = suite.from.Bytes()

			tx, err := tc.msg.BuildTx(suite.clientCtx.TxConfig.NewTxBuilder(), types.DefaultEVMDenom)
			suite.Require().NoError(err)

			suite.Require().Empty(tx.GetMemo())
			suite.Require().Empty(tx.GetTimeoutHeight())
			suite.Require().Equal(gas, tx.GetGas())
			suite.Require().Equal(tc.expFee.String(), tx.GetFee().String())

			txBytes, err := suite.clientCtx.TxConfig.TxEncoder()(tx)
			suite.Require().NoError(err)
			canonical, err := types.CanonicalTxBytes([]*types.MsgEthereumTx{tc.msg}, types.DefaultEVMDenom)
			suite.Require().NoError(err)
			suite.Require().Equal(canonical, txBytes)
		})
	}

	suite.Run("invalid denom", func() {
		_, err := testCases[0].msg.BuildTx(suite.clientCtx.TxConfig.NewTxBuilder(), "1bad")
		suite.Require().ErrorContains(err, "invalid denom")
	})
}

func (suite *MsgsTestSuite) TestCanonicalTxBytes() {
	const gas1, gas2 = uint64(100000), uint64(50000)
	txConfig := suite.clientCtx.TxConfig
	msgs := []*types.MsgEthereumTx{
		types.NewTx(suite.chainID, 0, &suite.to, big.NewInt(1), gas1, big.NewInt(2), nil, nil, nil, nil),
		types.NewTx(suite.chainID, 1, &suite.to, nil, gas2, nil, big.NewInt(3), big.NewInt(1), []byte("test"), nil),
	}
	// Each msg has its own sender, gas and gas price, so repeating the first msg's fields cannot match.
	msgs[0].From = suite.from.Bytes()
	msgs[1].From = suite.to.Bytes()
	fee := sdk.NewCoins(sdk.NewCoin(types.DefaultEVMDenom, sdkmath.NewInt(2*int64(gas1)+3*int64(gas2))))
	gasLimit := gas1 + gas2

	testCases := []struct {
		name   string
		encode func() []byte
	}{
		{
			"batch tx from the tx builder",
			func() []byte {
				builder, ok := txConfig.NewTxBuilder().(authtx.ExtensionOptionsTxBuilder)
				suite.Require().True(ok)
				option, err := codectypes.NewAnyWithValue(&types.ExtensionOptionsEthereumTx{})
				suite.Require().NoError(err)
				builder.SetExtensionOptions(option)
				suite.Require().NoError(builder.SetMsgs(msgs[0], msgs[1]))
				builder.SetFeeAmount(fee)
				builder.SetGasLimit(gasLimit)

				txBytes, err := txConfig.TxEncoder()(builder.GetTx())
				suite.Require().NoError(err)
				return txBytes
			},
		},
		{
			// Splices the messages of generate-only txs into one JSON tx, as build_batch_tx in the integration tests does.
			"batch tx composed as JSON",
			func() []byte {
				jsonMsgs := make([]any, len(msgs))
				for i, msg := range msgs {
					tx, err := msg.BuildTx(txConfig.NewTxBuilder(), types.DefaultEVMDenom)
					suite.Require().NoError(err)
					txJSON, err := txConfig.TxJSONEncoder()(tx)
					suite.Require().NoError(err)

					var single struct {
						Body struct {
							Messages []any `json:"messages"`
						} `json:"body"`
					}
					suite.Require().NoError(json.Unmarshal(txJSON, &single))
					suite.Require().Len(single.Body.Messages, 1)
					jsonMsgs[i] = single.Body.Messages[0]
				}

				batchJSON, err := json.Marshal(map[string]any{
					"body": map[string]any{
						"messages":                       jsonMsgs,
						"memo":                           "",
						"timeout_height":                 "0",
						"extension_options":              []any{map[string]any{"@type": "/ethermint.evm.v1.ExtensionOptionsEthereumTx"}},
						"non_critical_extension_options": []any{},
					},
					"auth_info": map[string]any{
						"signer_infos": []any{},
						"fee": map[string]any{
							"amount":    []any{map[string]any{"denom": types.DefaultEVMDenom, "amount": fee[0].Amount.String()}},
							"gas_limit": strconv.FormatUint(gasLimit, 10),
							"payer":     "",
							"granter":   "",
						},
					},
					"signatures": []any{},
				})
				suite.Require().NoError(err)

				tx, err := txConfig.TxJSONDecoder()(batchJSON)
				suite.Require().NoError(err)
				txBytes, err := txConfig.TxEncoder()(tx)
				suite.Require().NoError(err)
				return txBytes
			},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			canonical, err := types.CanonicalTxBytes(msgs, types.DefaultEVMDenom)
			suite.Require().NoError(err)
			suite.Require().Equal(canonical, tc.encode())
		})
	}

	suite.Run("leaves out deprecated fields", func() {
		canonical, err := types.CanonicalTxBytes(msgs, types.DefaultEVMDenom)
		suite.Require().NoError(err)
		withDeprecated := *msgs[0]
		withDeprecated.Size_ = 1
		withDeprecated.DeprecatedHash = "0x01"
		got, err := types.CanonicalTxBytes([]*types.MsgEthereumTx{&withDeprecated, msgs[1]}, types.DefaultEVMDenom)
		suite.Require().NoError(err)
		suite.Require().Equal(canonical, got)
	})
}

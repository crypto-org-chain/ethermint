package ante_test

import (
	"bytes"
	"math/big"
	"slices"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/mempool"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	ethparams "github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/evmos/ethermint/ante/interfaces"
	"github.com/evmos/ethermint/tests"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
)

const (
	txRawBody     protowire.Number = 1
	txRawAuthInfo protowire.Number = 2
	txRawSigs     protowire.Number = 3

	bodyMessages   protowire.Number = 1
	bodyMemo       protowire.Number = 2
	bodyTimeout    protowire.Number = 3
	bodyUnordered  protowire.Number = 4
	bodyTimestamp  protowire.Number = 5
	bodyExtOptions protowire.Number = 1023
	bodyNonCritOpt protowire.Number = 2047

	anyValue protowire.Number = 2

	msgSize protowire.Number = 2

	authSignerInfos protowire.Number = 1
	authFee         protowire.Number = 2
	authTip         protowire.Number = 3

	feeAmount   protowire.Number = 1
	feeGasLimit protowire.Number = 2
	feePayer    protowire.Number = 3
	feeGranter  protowire.Number = 4

	coinAmount protowire.Number = 2

	// Defined by neither TxBody nor MsgEthereumTx.
	extraField protowire.Number = 1025
)

const nonCanonical = "not canonically encoded"

func unchanged(bz []byte) []byte { return bz }

func body(fn txEdit) txEdit { return inField(txRawBody, fn) }

func (suite *AnteTestSuite) fundedEthMsg() *evmtypes.MsgEthereumTx {
	from := common.BytesToAddress(suite.priv.PubKey().Address().Bytes())
	gasPrice := big.NewInt(10 * ethparams.InitialBaseFee)
	balance := new(big.Int).Mul(gasPrice, big.NewInt(2*int64(TestGasLimit)))
	suite.Require().NoError(suite.app.EvmKeeper.SetBalance(suite.ctx, from, *uint256.MustFromBig(balance), evmtypes.DefaultEVMDenom))
	msg := suite.BuildTestEthTx(from, tests.GenerateAddress(), big.NewInt(1), nil, gasPrice, nil, nil, nil)
	suite.Require().NoError(msg.Sign(suite.ethSigner, tests.NewSigner(suite.priv)))
	return msg
}

func (suite *AnteTestSuite) canonicalBytes(msgs ...*evmtypes.MsgEthereumTx) []byte {
	bz, err := evmtypes.CanonicalTxBytes(msgs, evmtypes.DefaultEVMDenom)
	suite.Require().NoError(err)
	return bz
}

// requireOutcome runs txBytes through every way a tx enters the app. An empty expErr means the tx must succeed.
func (suite *AnteTestSuite) requireOutcome(txBytes []byte, expErr string) {
	header := suite.ctx.BlockHeader()
	blockTime := header.Time.Add(time.Second)
	requireResult := func(code uint32, log string) {
		if expErr == "" {
			suite.Require().Equal(abci.CodeTypeOK, code, log)
			return
		}
		suite.Require().NotEqual(abci.CodeTypeOK, code, log)
		suite.Require().Contains(log, expErr)
	}

	// Simulation runs first, on the check state before CheckTx advances the nonce.
	_, _, err := suite.app.Simulate(txBytes)
	if expErr == "" {
		suite.Require().NoError(err)
	} else {
		suite.Require().ErrorContains(err, expErr)
	}

	check, err := suite.app.CheckTx(&abci.RequestCheckTx{Tx: txBytes, Type: abci.CheckTxType_New})
	suite.Require().NoError(err)
	requireResult(check.Code, check.Log)

	proposal, err := suite.app.ProcessProposal(&abci.RequestProcessProposal{
		Height: header.Height, Txs: [][]byte{txBytes}, ProposerAddress: header.ProposerAddress, Time: blockTime,
	})
	suite.Require().NoError(err)
	suite.Require().Equal(expErr == "", proposal.IsAccepted())

	block, err := suite.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: header.Height, Txs: [][]byte{txBytes}, ProposerAddress: header.ProposerAddress, Time: blockTime,
	})
	suite.Require().NoError(err)
	suite.Require().Len(block.TxResults, 1)
	requireResult(block.TxResults[0].Code, block.TxResults[0].Log)
}

func (suite *AnteTestSuite) TestEthTxWrapperEncoding() {
	msg := func(fn txEdit) txEdit { return body(inField(bodyMessages, inField(anyValue, fn))) }
	extOption := func(fn txEdit) txEdit { return body(inField(bodyExtOptions, fn)) }
	authInfo := func(fn txEdit) txEdit { return inField(txRawAuthInfo, fn) }
	fee := func(fn txEdit) txEdit { return authInfo(inField(authFee, fn)) }
	amount := func(fn txEdit) txEdit { return fee(inField(feeAmount, inField(coinAmount, fn))) }

	payer := sdk.AccAddress(tests.GenerateAddress().Bytes()).String()
	extra := bytesField(extraField, []byte("x"))

	testCases := []struct {
		name   string
		edit   txEdit
		expErr string
	}{
		{name: "canonical", edit: unchanged},

		{name: "tx raw: non-minimal tag varint", edit: onField(txRawBody, lengthenVarint), expErr: nonCanonical},
		{name: "tx raw: empty signature", edit: appendBytes(bytesField(txRawSigs, nil)), expErr: nonCanonical},
		{name: "tx raw: signature", edit: appendBytes(bytesField(txRawSigs, []byte("sig"))), expErr: nonCanonical},

		{name: "body: extra field", edit: body(appendBytes(extra)), expErr: nonCanonical},
		{name: "body: explicit empty memo", edit: body(appendBytes(bytesField(bodyMemo, nil))), expErr: nonCanonical},
		{name: "body: explicit zero timeout height", edit: body(appendBytes(varintField(bodyTimeout, 0))), expErr: nonCanonical},
		{name: "body: explicit false unordered", edit: body(appendBytes(varintField(bodyUnordered, 0))), expErr: nonCanonical},
		{name: "body: explicit empty timeout timestamp", edit: body(appendBytes(bytesField(bodyTimestamp, nil))), expErr: nonCanonical},
		{name: "body: memo", edit: body(appendBytes(bytesField(bodyMemo, []byte("memo")))), expErr: nonCanonical},
		{name: "body: timeout height", edit: body(appendBytes(varintField(bodyTimeout, 10))), expErr: nonCanonical},
		{name: "body: unordered", edit: body(appendBytes(varintField(bodyUnordered, 1))), expErr: nonCanonical},
		{name: "body: timeout timestamp", edit: body(appendBytes(bytesField(bodyTimestamp, varintField(1, 1<<33)))), expErr: nonCanonical},
		{name: "body: non-critical extension option", edit: body(appendBytes(bytesField(bodyNonCritOpt, bytesField(1, []byte("/ethermint.evm.v1.ExtensionOptionsEthereumTx"))))), expErr: nonCanonical},
		{name: "body: fields out of order", edit: body(reverseFields), expErr: nonCanonical},

		{name: "msg: extra field", edit: msg(appendBytes(extra)), expErr: nonCanonical},
		{
			name: "msg: explicit zero deprecated size",
			edit: msg(prependBytes(
				protowire.AppendFixed64(protowire.AppendTag(nil, msgSize, protowire.Fixed64Type), 0),
			)),
			expErr: nonCanonical,
		},
		{name: "msg: fields out of order", edit: msg(reverseFields), expErr: nonCanonical},
		{name: "msg: any fields out of order", edit: body(inField(bodyMessages, reverseFields)), expErr: nonCanonical},

		{name: "extension option: extra field", edit: extOption(appendBytes(bytesField(anyValue, extra))), expErr: nonCanonical},
		{name: "extension option: explicit empty value", edit: extOption(appendBytes(bytesField(anyValue, nil))), expErr: nonCanonical},

		{name: "auth info: empty signer info", edit: authInfo(prependBytes(bytesField(authSignerInfos, nil))), expErr: nonCanonical},
		{name: "auth info: explicit empty tip", edit: authInfo(appendBytes(bytesField(authTip, nil))), expErr: nonCanonical},

		{name: "fee: explicit empty payer", edit: fee(appendBytes(bytesField(feePayer, nil))), expErr: nonCanonical},
		{name: "fee: explicit empty granter", edit: fee(appendBytes(bytesField(feeGranter, nil))), expErr: nonCanonical},
		{name: "fee: payer", edit: fee(appendBytes(bytesField(feePayer, []byte(payer)))), expErr: nonCanonical},
		{name: "fee: granter", edit: fee(appendBytes(bytesField(feeGranter, []byte(payer)))), expErr: nonCanonical},
		{name: "fee: higher amount", edit: amount(appendBytes([]byte("0"))), expErr: nonCanonical},
		{name: "fee: higher gas limit", edit: fee(onField(feeGasLimit, func([]byte) []byte { return varintField(feeGasLimit, TestGasLimit+1) })), expErr: nonCanonical},
		{name: "fee: fields out of order", edit: fee(reverseFields), expErr: nonCanonical},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			ethMsg := suite.fundedEthMsg()
			canonical := suite.canonicalBytes(ethMsg)
			txBytes := tc.edit(canonical)
			suite.Require().Equal(tc.expErr == "", bytes.Equal(canonical, txBytes), "only the canonical bytes may pass")

			tx, err := suite.clientCtx.TxConfig.TxDecoder()(txBytes)
			suite.Require().NoError(err)
			suite.Require().Len(tx.GetMsgs(), 1)
			decoded, ok := tx.GetMsgs()[0].(*evmtypes.MsgEthereumTx)
			suite.Require().True(ok)
			suite.Require().Equal(ethMsg.Hash(), decoded.Hash(), "wrapper must carry the same signed eth tx")
			suite.requireOutcome(txBytes, tc.expErr)
		})
	}
}

// From is part of the canonical bytes, so sender verification is what rejects a wrong one.
func (suite *AnteTestSuite) TestEthTxFromNotSigner() {
	ethMsg := suite.fundedEthMsg()
	ethMsg.From[0]++
	suite.requireOutcome(suite.canonicalBytes(ethMsg), "signature verification failed")
}

func (suite *AnteTestSuite) TestEthTxWithoutTxBytes() {
	tx, err := suite.fundedEthMsg().BuildTx(suite.clientCtx.TxConfig.NewTxBuilder(), evmtypes.DefaultEVMDenom)
	suite.Require().NoError(err)
	params := suite.app.EvmKeeper.GetParams(suite.ctx)
	err = interfaces.ValidateEthBasic(suite.ctx.WithTxBytes(nil), tx, &params, big.NewInt(1))
	suite.Require().ErrorContains(err, nonCanonical)
}

func (suite *AnteTestSuite) TestEthTxBatchWrapper() {
	// secondMsg applies fn to the value of the second msg only.
	secondMsg := func(fn txEdit) txEdit {
		return body(func(bz []byte) []byte {
			fields := rawFields(bz)
			fields[1] = inField(bodyMessages, inField(anyValue, fn))(fields[1])
			return slices.Concat(fields...)
		})
	}

	testCases := []struct {
		name   string
		edit   txEdit
		expErr string
	}{
		{name: "canonical", edit: unchanged},
		{
			name:   "second msg with an extra field",
			edit:   secondMsg(appendBytes(bytesField(extraField, []byte("x")))),
			expErr: nonCanonical,
		},
		{
			name: "gas limit of the first msg only",
			edit: inField(txRawAuthInfo, inField(authFee, onField(feeGasLimit, func([]byte) []byte {
				return varintField(feeGasLimit, TestGasLimit)
			}))),
			expErr: nonCanonical,
		},
	}
	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			first := suite.fundedEthMsg()
			// A different sender, gas and gas price, so a check that repeats the first msg's fields cannot pass.
			from, priv := tests.NewAddrKey()
			to := tests.GenerateAddress()
			gasPrice := big.NewInt(20 * ethparams.InitialBaseFee)
			second := evmtypes.NewTx(suite.app.EvmKeeper.ChainID(), 0, &to, big.NewInt(2), TestGasLimit/2, gasPrice, nil, nil, nil, nil)
			second.From = from.Bytes()
			suite.Require().NoError(second.Sign(suite.ethSigner, tests.NewSigner(priv)))
			balance := new(big.Int).Mul(gasPrice, big.NewInt(int64(TestGasLimit)))
			suite.Require().NoError(suite.app.EvmKeeper.SetBalance(suite.ctx, from, *uint256.MustFromBig(balance), evmtypes.DefaultEVMDenom))

			suite.requireOutcome(tc.edit(suite.canonicalBytes(first, second)), tc.expErr)
		})
	}
}

func (suite *AnteTestSuite) TestPrepareProposalEthTxEncoding() {
	testCases := []struct {
		name    string
		edit    txEdit
		expKept bool
	}{
		{name: "keeps a canonical tx", edit: unchanged, expKept: true},
		{name: "drops a non-canonical tx", edit: body(appendBytes(bytesField(extraField, []byte("x"))))},
	}
	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			txBytes := tc.edit(suite.canonicalBytes(suite.fundedEthMsg()))
			tx, err := suite.clientCtx.TxConfig.TxDecoder()(txBytes)
			suite.Require().NoError(err)
			reencoded, err := suite.clientCtx.TxConfig.TxEncoder()(tx)
			suite.Require().NoError(err)
			suite.Require().Equal(txBytes, reencoded, "the mempool re-encodes txs, so the edit must survive it")
			// Inserted directly, since CheckTx never admits a non-canonical tx.
			suite.Require().NoError(suite.app.Mempool().Insert(suite.ctx, tx, mempool.InsertOption{}))

			header := suite.ctx.BlockHeader()
			res, err := suite.app.PrepareProposal(&abci.RequestPrepareProposal{
				Height: header.Height, MaxTxBytes: 1 << 20, ProposerAddress: header.ProposerAddress, Time: header.Time.Add(time.Second),
			})
			suite.Require().NoError(err)
			if tc.expKept {
				suite.Require().Equal([][]byte{txBytes}, res.Txs)
				return
			}
			suite.Require().Empty(res.Txs)
			suite.Require().Zero(suite.app.Mempool().CountTx())
		})
	}
}

func (suite *AnteTestSuite) TestBlobTxRejected() {
	testCases := []struct {
		name       string
		hasSidecar bool
	}{
		{name: "without sidecar"},
		{name: "with sidecar", hasSidecar: true},
	}
	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			from := suite.fundedEthMsg().From
			chainID := suite.app.EvmKeeper.ChainID()
			sidecar := ethtypes.NewBlobTxSidecar(ethtypes.BlobSidecarVersion0, []kzg4844.Blob{{}}, []kzg4844.Commitment{{}}, []kzg4844.Proof{{}})
			msg := evmtypes.NewTxWithData(&ethtypes.BlobTx{
				ChainID:    uint256.MustFromBig(chainID),
				GasTipCap:  uint256.NewInt(1),
				GasFeeCap:  uint256.NewInt(10 * ethparams.InitialBaseFee),
				Gas:        TestGasLimit,
				To:         tests.GenerateAddress(),
				Value:      uint256.NewInt(1),
				BlobFeeCap: uint256.NewInt(1),
				BlobHashes: sidecar.BlobHashes(),
				Sidecar:    sidecar,
			})
			msg.From = from
			suite.Require().NoError(msg.Sign(ethtypes.NewCancunSigner(chainID), tests.NewSigner(suite.priv)))
			if !tc.hasSidecar {
				msg.Raw = evmtypes.EthereumTx{Transaction: msg.Raw.WithoutBlobTxSidecar()}
			}
			suite.Require().Equal(tc.hasSidecar, msg.Raw.BlobTxSidecar() != nil)

			// ValidateEthBasic accepts these bytes; MsgEthereumTx.ValidateBasic, which baseapp runs before the ante handler, does not.
			suite.requireOutcome(suite.canonicalBytes(msg), "blob transactions are not supported")
		})
	}
}

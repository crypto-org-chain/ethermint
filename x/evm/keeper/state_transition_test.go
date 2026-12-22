package keeper_test

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	cmtcrypto "github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/tmhash"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	cmtversion "github.com/cometbft/cometbft/proto/tendermint/version"
	tmtypes "github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/params"
	"github.com/evmos/ethermint/evmd"
	rpctypes "github.com/evmos/ethermint/rpc/types"
	"github.com/evmos/ethermint/tests"
	"github.com/evmos/ethermint/testutil"
	utiltx "github.com/evmos/ethermint/testutil/tx"
	ethermint "github.com/evmos/ethermint/types"
	"github.com/evmos/ethermint/x/evm/keeper"
	"github.com/evmos/ethermint/x/evm/statedb"
	"github.com/evmos/ethermint/x/evm/types"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
	feemarkettypes "github.com/evmos/ethermint/x/feemarket/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type StateTransitionTestSuite struct {
	testutil.EVMTestSuiteWithAccountAndQueryClient
	mintFeeCollector bool
}

func (suite *StateTransitionTestSuite) SetupTest() {
	coins := sdk.NewCoins(sdk.NewCoin(types.DefaultEVMDenom, sdkmath.NewInt(int64(params.TxGas)-1)))

	t := suite.T()
	suite.SetupTestWithCb(t, func(a *evmd.EthermintApp, genesis evmd.GenesisState) evmd.GenesisState {
		feemarketGenesis := feemarkettypes.DefaultGenesisState()
		feemarketGenesis.Params.NoBaseFee = true
		genesis[feemarkettypes.ModuleName] = a.AppCodec().MustMarshalJSON(feemarketGenesis)
		acc := &ethermint.EthAccount{
			BaseAccount: authtypes.NewBaseAccount(sdk.AccAddress(suite.Address.Bytes()), nil, 0, 0),
			CodeHash:    common.BytesToHash(crypto.Keccak256(nil)).String(),
		}
		accs, err := authtypes.PackAccounts(authtypes.GenesisAccounts{acc})
		require.NoError(t, err)
		var authGenesis authtypes.GenesisState
		a.AppCodec().MustUnmarshalJSON(genesis[authtypes.ModuleName], &authGenesis)
		authGenesis.Accounts = append(authGenesis.Accounts, accs[0])
		genesis[authtypes.ModuleName] = a.AppCodec().MustMarshalJSON(&authGenesis)
		if suite.mintFeeCollector {
			// mint some coin to fee collector
			balances := []banktypes.Balance{
				{
					Address: suite.App.AccountKeeper.GetModuleAddress(authtypes.FeeCollectorName).String(),
					Coins:   coins,
				},
			}
			var bankGenesis banktypes.GenesisState
			suite.App.AppCodec().MustUnmarshalJSON(genesis[banktypes.ModuleName], &bankGenesis)
			// Update balances and total supply
			bankGenesis.Balances = append(bankGenesis.Balances, balances...)
			bankGenesis.Supply = bankGenesis.Supply.Add(coins...)
			genesis[banktypes.ModuleName] = suite.App.AppCodec().MustMarshalJSON(&bankGenesis)
		}
		return genesis
	})

	if suite.mintFeeCollector {
		suite.MintFeeCollectorVirtual(coins)
	}
}

func TestStateTransitionTestSuite(t *testing.T) {
	suite.Run(t, new(StateTransitionTestSuite))
}

func makeRandHeader(height uint64) tmtypes.Header {
	chainID := "test"
	t := time.Now()
	randBytes := cmtrand.Bytes(tmhash.Size)
	randAddress := cmtrand.Bytes(cmtcrypto.AddressSize)
	h := tmtypes.Header{
		Version:            cmtversion.Consensus{Block: version.BlockProtocol, App: 1},
		ChainID:            chainID,
		Height:             int64(height),
		Time:               t,
		LastBlockID:        tmtypes.BlockID{},
		LastCommitHash:     randBytes,
		DataHash:           randBytes,
		ValidatorsHash:     randBytes,
		NextValidatorsHash: randBytes,
		ConsensusHash:      randBytes,
		AppHash:            randBytes,
		LastResultsHash:    randBytes,
		EvidenceHash:       randBytes,
		ProposerAddress:    randAddress,
	}
	return h
}

func (suite *StateTransitionTestSuite) TestGetHashFn() {
	height := uint64(evmtypes.DefaultHeaderHashNum + 2)
	header := makeRandHeader(height)
	hash := header.Hash()

	testCases := []struct {
		msg      string
		height   uint64
		malleate func(int64)
		expHash  common.Hash
	}{
		{
			"use cached header hash",
			height,
			func(_ int64) {
				suite.Ctx = suite.Ctx.WithHeaderHash(hash)
			},
			common.BytesToHash(hash),
		},
		{
			"header after sdk50 found",
			height - 1,
			func(height int64) {
				suite.Ctx = suite.Ctx.WithBlockHeight(height).WithHeaderHash(header.Hash())
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
			},
			common.BytesToHash(hash),
		},
		{
			"header moved to the EIP-2935 contract",
			height - 1,
			func(height int64) {
				k := suite.App.EvmKeeper
				k.SetHeaderHash(suite.Ctx.WithBlockHeight(height).WithHeaderHash(header.Hash()))
				k.ProcessParentBlockHash(suite.Ctx.WithBlockHeight(height + 1))
				_, moved := k.GetHistoryContractHash(suite.Ctx, uint64(height))
				suite.Require().True(moved)
			},
			common.BytesToHash(hash),
		},
		{
			"header before sdk50 found",
			height - 1,
			func(height int64) {
				suite.App.StakingKeeper.SetHistoricalInfo(suite.Ctx, height, &stakingtypes.HistoricalInfo{
					Header: *header.ToProto(),
				})
			},
			common.BytesToHash(hash),
		},
		{
			"header in context not found with current height",
			height,
			func(_ int64) {},
			common.Hash{},
		},
		{
			"height greater than current height",
			height + 1,
			func(_ int64) {},
			common.Hash{},
		},
		{
			"header not found in stores",
			height - 1,
			func(_ int64) {},
			common.Hash{},
		},
	}
	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.msg), func() {
			suite.SetupTest() // reset
			tc.malleate(int64(tc.height))
			suite.Ctx = suite.Ctx.WithBlockHeight(header.Height)
			hash := suite.App.EvmKeeper.GetHashFn(suite.Ctx, evmtypes.DefaultHeaderHashNum)(tc.height)
			suite.Require().Equal(tc.expHash, hash)
		})
	}
}

func (suite *StateTransitionTestSuite) TestGetCoinbaseAddress() {
	valOpAddr := tests.GenerateAddress()

	// The validator is stored but the proposer's cons addr is only in the rotation lock.
	proposeWithLockedKey := func(kind stakingtypes.ConsAddrLockType) func() {
		return func() {
			valConsAddr, _ := tests.NewAddrKey()
			_, privkey := tests.NewAddrKey()
			pkAny, err := codectypes.NewAnyWithValue(privkey.PubKey())
			suite.Require().NoError(err)
			valAddr := sdk.ValAddress(valOpAddr.Bytes())
			suite.Require().NoError(suite.App.StakingKeeper.SetValidator(suite.Ctx, stakingtypes.Validator{
				OperatorAddress: valAddr.String(),
				ConsensusPubkey: pkAny,
			}))
			suite.Require().NoError(suite.App.StakingKeeper.SetRotationLockedConsAddr(suite.Ctx, valConsAddr.Bytes(), valAddr, kind))

			header := suite.Ctx.BlockHeader()
			header.ProposerAddress = valConsAddr.Bytes()
			suite.Ctx = suite.Ctx.WithBlockHeader(header).WithConsensusParams(*testutil.DefaultConsensusParams)
		}
	}

	testCases := []struct {
		msg         string
		malleate    func()
		expPass     bool
		expNotFound bool
	}{
		{
			"validator not found",
			func() {
				header := suite.Ctx.BlockHeader()
				header.ProposerAddress = []byte{1}
				suite.Ctx = suite.Ctx.WithBlockHeader(header).WithConsensusParams(*testutil.DefaultConsensusParams)
			},
			false,
			true,
		},
		{
			// A store or decode error must not be reported as a missing validator.
			"unreadable validator record",
			func() {
				valConsAddr, _ := tests.NewAddrKey()
				valAddr := sdk.ValAddress(valOpAddr.Bytes())
				store := suite.Ctx.KVStore(suite.App.GetKey(stakingtypes.StoreKey))
				store.Set(stakingtypes.GetValidatorByConsAddrKey(valConsAddr.Bytes()), valAddr)
				store.Set(stakingtypes.GetValidatorKey(valAddr), []byte{0xff})
				// The rotation-lock fallback must not mask the decode error.
				suite.Require().NoError(suite.App.StakingKeeper.SetRotationLockedConsAddr(suite.Ctx, valConsAddr.Bytes(), valAddr, stakingtypes.ConsAddrLockPendingTo))

				header := suite.Ctx.BlockHeader()
				header.ProposerAddress = valConsAddr.Bytes()
				suite.Ctx = suite.Ctx.WithBlockHeader(header).WithConsensusParams(*testutil.DefaultConsensusParams)
			},
			false,
			false,
		},
		{
			"unreadable rotation lock",
			func() {
				valConsAddr, _ := tests.NewAddrKey()
				store := suite.Ctx.KVStore(suite.App.GetKey(stakingtypes.StoreKey))
				store.Set(stakingtypes.GetRotationLockedConsAddrIndexKey(valConsAddr.Bytes()), []byte{0xff})

				header := suite.Ctx.BlockHeader()
				header.ProposerAddress = valConsAddr.Bytes()
				suite.Ctx = suite.Ctx.WithBlockHeader(header).WithConsensusParams(*testutil.DefaultConsensusParams)
			},
			false,
			false,
		},
		{
			"success",
			func() {
				valConsAddr, privkey := tests.NewAddrKey()

				pkAny, err := codectypes.NewAnyWithValue(privkey.PubKey())
				suite.Require().NoError(err)

				validator := stakingtypes.Validator{
					OperatorAddress: sdk.ValAddress(valOpAddr.Bytes()).String(),
					ConsensusPubkey: pkAny,
				}

				suite.App.StakingKeeper.SetValidator(suite.Ctx, validator)
				err = suite.App.StakingKeeper.SetValidatorByConsAddr(suite.Ctx, validator)
				suite.Require().NoError(err)

				header := suite.Ctx.BlockHeader()
				header.ProposerAddress = valConsAddr.Bytes()
				suite.Ctx = suite.Ctx.WithBlockHeader(header).WithConsensusParams(*testutil.DefaultConsensusParams)

				_, err = suite.App.StakingKeeper.GetValidatorByConsAddr(suite.Ctx, valConsAddr.Bytes())
				suite.Require().NoError(err)

				suite.Require().NotEmpty(suite.Ctx.BlockHeader().ProposerAddress)
			},
			true,
			false,
		},
		{
			// A rotated-in key can propose before ApplyConsKeyRotations indexes it.
			"rotated-in key not indexed yet",
			proposeWithLockedKey(stakingtypes.ConsAddrLockPendingTo),
			true,
			false,
		},
		{
			"rotated-out key",
			proposeWithLockedKey(stakingtypes.ConsAddrLockRotatedFrom),
			true,
			false,
		},
	}

	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.msg), func() {
			suite.SetupTest() // reset
			tc.malleate()
			coinbase, err := suite.App.EvmKeeper.GetCoinbaseAddress(suite.Ctx)
			if tc.expPass {
				suite.Require().NoError(err)
				suite.Require().Equal(valOpAddr, coinbase)
			} else {
				suite.Require().Error(err)
				suite.Require().Equal(tc.expNotFound, errors.Is(err, stakingtypes.ErrNoValidatorFound))
			}
		})
	}
}

// toWordSize returns the ceiled word size required for init code payment calculation.
func toWordSize(size uint64) uint64 {
	if size > math.MaxUint64-31 {
		return math.MaxUint64/32 + 1
	}

	return (size + 31) / 32
}

func (suite *StateTransitionTestSuite) TestGetEthIntrinsicGas() {
	testCases := []struct {
		name               string
		data               []byte
		accessList         ethtypes.AccessList
		height             int64
		isContractCreation bool
		noError            bool
		expGas             uint64
	}{
		{
			"no data, no accesslist, not contract creation, not homestead, not istanbul",
			nil,
			nil,
			1,
			false,
			true,
			params.TxGas,
		},
		{
			"with one zero data, no accesslist, not contract creation, not homestead, not istanbul",
			[]byte{0},
			nil,
			1,
			false,
			true,
			params.TxGas + params.TxDataZeroGas*1,
		},
		{
			"with one non zero data, no accesslist, not contract creation, not homestead, not istanbul",
			[]byte{1},
			nil,
			1,
			true,
			true,
			params.TxGas + params.TxDataNonZeroGasFrontier*1 + toWordSize(1)*params.InitCodeWordGas,
		},
		{
			"no data, one accesslist, not contract creation, not homestead, not istanbul",
			nil,
			[]ethtypes.AccessTuple{
				{},
			},
			1,
			false,
			true,
			params.TxGas + params.TxAccessListAddressGas,
		},
		{
			"no data, one accesslist with one storageKey, not contract creation, not homestead, not istanbul",
			nil,
			[]ethtypes.AccessTuple{
				{StorageKeys: make([]common.Hash, 1)},
			},
			1,
			false,
			true,
			params.TxGas + params.TxAccessListAddressGas + params.TxAccessListStorageKeyGas*1,
		},
		{
			"no data, no accesslist, is contract creation, is homestead, not istanbul",
			nil,
			nil,
			2,
			true,
			true,
			params.TxGasContractCreation,
		},
		{
			"with one zero data, no accesslist, not contract creation, is homestead, is istanbul",
			[]byte{1},
			nil,
			3,
			false,
			true,
			params.TxGas + params.TxDataNonZeroGasEIP2028*1,
		},
	}

	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.name), func() {
			suite.SetupTest() // reset

			params := suite.App.EvmKeeper.GetParams(suite.Ctx)
			ethCfg := params.ChainConfig.EthereumConfig(suite.App.EvmKeeper.ChainID())
			ethCfg.HomesteadBlock = big.NewInt(2)
			ethCfg.IstanbulBlock = big.NewInt(3)
			signer := ethtypes.LatestSignerForChainID(suite.App.EvmKeeper.ChainID())
			suite.Ctx = suite.Ctx.WithBlockHeight(tc.height).WithConsensusParams(*testutil.DefaultConsensusParams)
			nonce := suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address)
			m, err := newNativeMessage(
				nonce,
				suite.Ctx.BlockHeight(),
				suite.Address,
				ethCfg,
				suite.Signer,
				signer,
				ethtypes.AccessListTxType,
				tc.data,
				tc.accessList,
			)
			suite.Require().NoError(err)

			rules := ethCfg.Rules(big.NewInt(suite.Ctx.BlockHeight()), ethCfg.MergeNetsplitBlock != nil, uint64(suite.Ctx.BlockHeader().Time.Unix()))
			if tc.isContractCreation {
				m.To = nil
			}
			gas, err := suite.App.EvmKeeper.GetEthIntrinsicGas(m, rules)
			if tc.noError {
				suite.Require().NoError(err)
			} else {
				suite.Require().Error(err)
			}

			suite.Require().Equal(tc.expGas, gas)
		})
	}
}

func (suite *StateTransitionTestSuite) TestGasToRefund() {
	testCases := []struct {
		name           string
		gasconsumed    uint64
		refundQuotient uint64
		expGasRefund   uint64
		expPanic       bool
	}{
		{
			"gas refund 5",
			5,
			1,
			5,
			false,
		},
		{
			"gas refund 10",
			10,
			1,
			10,
			false,
		},
		{
			"gas refund availableRefund",
			11,
			1,
			10,
			false,
		},
		{
			"gas refund quotient 0",
			11,
			0,
			0,
			true,
		},
	}

	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.name), func() {
			suite.mintFeeCollector = true
			suite.SetupTest() // reset
			vmdb := suite.StateDB()
			vmdb.AddRefund(10)

			if tc.expPanic {
				panicF := func() {
					_ = keeper.GasToRefund(vmdb.GetRefund(), tc.gasconsumed, tc.refundQuotient)
				}
				suite.Require().Panics(panicF)
			} else {
				gr := keeper.GasToRefund(vmdb.GetRefund(), tc.gasconsumed, tc.refundQuotient)
				suite.Require().Equal(tc.expGasRefund, gr)
			}
		})
	}
	suite.mintFeeCollector = false
}

func (suite *StateTransitionTestSuite) TestRefundGas() {
	var (
		m   *core.Message
		err error
	)

	testCases := []struct {
		name           string
		leftoverGas    uint64
		refundQuotient uint64
		noError        bool
		expGasRefund   uint64
		malleate       func()
		// core.Message prices are unsigned, so a negative price is passed separately.
		gasPrice *big.Int
	}{
		{
			name:           "leftoverGas more than tx gas limit",
			leftoverGas:    params.TxGas + 1,
			refundQuotient: params.RefundQuotient,
			noError:        false,
			expGasRefund:   params.TxGas + 1,
		},
		{
			name:           "leftoverGas equal to tx gas limit, insufficient fee collector account",
			leftoverGas:    params.TxGas,
			refundQuotient: params.RefundQuotient,
			noError:        true,
			expGasRefund:   0,
		},
		{
			name:           "leftoverGas less than to tx gas limit",
			leftoverGas:    params.TxGas - 1,
			refundQuotient: params.RefundQuotient,
			noError:        true,
			expGasRefund:   0,
		},
		{
			name:           "no leftoverGas, refund half used gas ",
			leftoverGas:    0,
			refundQuotient: params.RefundQuotient,
			noError:        true,
			expGasRefund:   params.TxGas / params.RefundQuotient,
		},
		{
			name:           "negative gas price",
			leftoverGas:    0,
			refundQuotient: params.RefundQuotient,
			noError:        false,
			expGasRefund:   params.TxGas / params.RefundQuotient,
			gasPrice:       big.NewInt(-100),
		},
	}

	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.name), func() {
			suite.mintFeeCollector = true
			suite.SetupTest() // reset

			keeperParams := suite.App.EvmKeeper.GetParams(suite.Ctx)
			ethCfg := keeperParams.ChainConfig.EthereumConfig(suite.App.EvmKeeper.ChainID())
			signer := ethtypes.LatestSignerForChainID(suite.App.EvmKeeper.ChainID())
			vmdb := suite.StateDB()

			m, err = newNativeMessage(
				vmdb.GetNonce(suite.Address),
				suite.Ctx.BlockHeight(),
				suite.Address,
				ethCfg,
				suite.Signer,
				signer,
				ethtypes.AccessListTxType,
				nil,
				nil,
			)
			suite.Require().NoError(err)

			vmdb.AddRefund(params.TxGas)

			if tc.leftoverGas > m.GasLimit {
				return
			}

			if tc.malleate != nil {
				tc.malleate()
			}

			gasUsed := m.GasLimit - tc.leftoverGas
			refund := keeper.GasToRefund(vmdb.GetRefund(), gasUsed, tc.refundQuotient)
			suite.Require().Equal(tc.expGasRefund, refund)

			if tc.gasPrice != nil {
				err = suite.App.EvmKeeper.RefundGasWithPrice(suite.Ctx, m, refund, tc.gasPrice, "aphoton")
			} else {
				err = suite.App.EvmKeeper.RefundGas(suite.Ctx, m, refund, "aphoton")
			}
			if tc.noError {
				suite.Require().NoError(err)
			} else {
				suite.Require().Error(err)
			}
		})
	}
	suite.mintFeeCollector = false
}

func (suite *StateTransitionTestSuite) TestResetGasMeterAndConsumeGas() {
	testCases := []struct {
		name        string
		gasConsumed uint64
		gasUsed     uint64
		expPanic    bool
	}{
		{
			"gas consumed 5, used 5",
			5,
			5,
			false,
		},
		{
			"gas consumed 5, used 10",
			5,
			10,
			false,
		},
		{
			"gas consumed 10, used 10",
			10,
			10,
			false,
		},
		{
			"gas consumed 11, used 10, NegativeGasConsumed panic",
			11,
			10,
			true,
		},
		{
			"gas consumed 1, used 10, overflow panic",
			1,
			math.MaxUint64,
			true,
		},
	}

	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.name), func() {
			suite.SetupTest() // reset

			panicF := func() {
				gm := storetypes.NewGasMeter(10)
				gm.ConsumeGas(tc.gasConsumed, "")
				ctx := suite.Ctx.WithGasMeter(gm)
				suite.App.EvmKeeper.ResetGasMeterAndConsumeGas(ctx, tc.gasUsed)
			}

			if tc.expPanic {
				suite.Require().Panics(panicF)
			} else {
				suite.Require().NotPanics(panicF)
			}
		})
	}
}

func (suite *StateTransitionTestSuite) TestEVMConfig() {
	suite.SetupTest()
	cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, big.NewInt(9000), common.Hash{})
	suite.Require().NoError(err)
	suite.Require().Equal(types.DefaultParams(), cfg.Params)
	// london hardfork is enabled by default
	suite.Require().Equal(big.NewInt(0), cfg.BaseFee)
	suite.Require().Equal(suite.Address, cfg.CoinBase)
	suite.Require().Equal(types.DefaultParams().ChainConfig.EthereumConfig(big.NewInt(9000)), cfg.ChainConfig)
	suite.Require().Equal(new(big.Int), cfg.BlobBaseFee)
}

func (suite *StateTransitionTestSuite) TestContractDeployment() {
	contractAddress := suite.DeployTestContract(
		suite.T(),
		suite.Address,
		big.NewInt(10000000000000),
		false,
	)
	db := suite.StateDB()
	suite.Require().Greater(db.GetCodeSize(contractAddress), 0)
}

func (suite *StateTransitionTestSuite) TestJumpDestAnalysisSharedAcrossCalls() {
	const gasCap = 25_000_000
	type callResult struct {
		ret     []byte
		gasUsed uint64
	}
	testCases := []struct {
		name string
		call func(contract common.Address, data []byte, code hexutil.Bytes) callResult
	}{
		{
			name: "eth_call",
			call: func(contract common.Address, data []byte, code hexutil.Bytes) callResult {
				args, err := json.Marshal(&types.TransactionArgs{To: &contract, Data: (*hexutil.Bytes)(&data)})
				suite.Require().NoError(err)
				var overrides []byte
				if code != nil {
					overrides, err = json.Marshal(rpctypes.StateOverride{contract: {Code: &code}})
					suite.Require().NoError(err)
				}
				res, err := suite.EvmQueryClient.EthCall(suite.Ctx, &types.EthCallRequest{
					Args:            args,
					GasCap:          gasCap,
					ProposerAddress: suite.Ctx.BlockHeader().ProposerAddress,
					Overrides:       overrides,
				})
				suite.Require().NoError(err)
				suite.Require().Empty(res.VmError)
				return callResult{res.Ret, res.GasUsed}
			},
		},
		{
			name: "eth_simulateV1",
			call: func(contract common.Address, data []byte, code hexutil.Bytes) callResult {
				callJSON, err := json.Marshal(&types.TransactionArgs{To: &contract, Data: (*hexutil.Bytes)(&data)})
				suite.Require().NoError(err)
				block := rpctypes.SimBlock{Calls: []json.RawMessage{callJSON}}
				if code != nil {
					block.StateOverrides = &rpctypes.SimStateOverride{contract: {Code: &code}}
				}
				bz, err := json.Marshal(&rpctypes.SimulateV1Args{
					Opts: rpctypes.SimOpts{BlockStateCalls: []rpctypes.SimBlock{block}},
					BaseHeader: &ethtypes.Header{
						Number:     big.NewInt(suite.Ctx.BlockHeight()),
						Time:       uint64(suite.Ctx.BlockTime().Unix()),
						Difficulty: big.NewInt(0),
						GasLimit:   gasCap,
					},
				})
				suite.Require().NoError(err)
				res, err := suite.App.EvmKeeper.SimulateV1(suite.Ctx, &types.SimulateV1Request{
					Args:            bz,
					GasCap:          gasCap,
					ChainId:         suite.App.EvmKeeper.ChainID().Int64(),
					ProposerAddress: suite.Ctx.BlockHeader().ProposerAddress,
				})
				suite.Require().NoError(err)
				var blocks []struct {
					Calls []rpctypes.SimCallResult `json:"calls"`
				}
				suite.Require().NoError(json.Unmarshal(res.Result, &blocks))
				suite.Require().Len(blocks, 1)
				suite.Require().Len(blocks[0].Calls, 1)
				call := blocks[0].Calls[0]
				suite.Require().Equal(ethtypes.ReceiptStatusSuccessful, uint64(call.Status))
				return callResult{call.ReturnValue, uint64(call.GasUsed)}
			},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			contract := suite.DeployTestContract(suite.T(), suite.Address, big.NewInt(1000), false)
			codeHash := suite.StateDB().GetCodeHash(contract)
			suite.Require().Equal([]byte{0x60, 0x80, 0x60, 0x40}, suite.StateDB().GetCode(contract)[:4], "the override test relies on offset 3 being PUSH data")
			cache := suite.App.EvmKeeper.JumpDestCacheForTest()
			_, cached := cache.Load(codeHash)
			suite.Require().False(cached, "deployment runs initcode, not the runtime code")

			data, err := types.ERC20Contract.ABI.Pack("balanceOf", suite.Address)
			suite.Require().NoError(err)
			cold := tc.call(contract, data, nil)
			suite.Require().Equal(common.LeftPadBytes(big.NewInt(1000).Bytes(), 32), cold.ret)
			_, cached = cache.Load(codeHash)
			suite.Require().True(cached, "a call must leave its jumpdest analysis for later EVMs")

			warm := tc.call(contract, data, nil)
			suite.Require().Equal(cold, warm, "a cached analysis must not change the result or gas")

			// Jumps to offset 3 and returns 7; offset 3 is PUSH data in the real contract, so reusing its analysis would reject the jump.
			overrideCode := hexutil.Bytes{0x60, 0x03, 0x56, 0x5b, 0x60, 0x07, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}
			overridden := tc.call(contract, data, overrideCode)
			suite.Require().Equal(common.LeftPadBytes([]byte{7}, 32), overridden.ret)
			_, cached = cache.Load(crypto.Keccak256Hash(overrideCode))
			suite.Require().True(cached, "override code is cached under its own hash")

			after := tc.call(contract, data, nil)
			suite.Require().Equal(cold, after, "a code override must not change later calls")
		})
	}
}

func (suite *StateTransitionTestSuite) TestApplyMessage() {
	expectedGasUsed := params.TxGas
	var msg *core.Message

	_, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, big.NewInt(9000), common.Hash{})
	suite.Require().NoError(err)

	keeperParams := suite.App.EvmKeeper.GetParams(suite.Ctx)
	chainCfg := keeperParams.ChainConfig.EthereumConfig(suite.App.EvmKeeper.ChainID())
	signer := ethtypes.LatestSignerForChainID(suite.App.EvmKeeper.ChainID())
	vmdb := suite.StateDB()

	msg, err = newNativeMessage(
		vmdb.GetNonce(suite.Address),
		suite.Ctx.BlockHeight(),
		suite.Address,
		chainCfg,
		suite.Signer,
		signer,
		ethtypes.AccessListTxType,
		nil,
		nil,
	)
	suite.Require().NoError(err)

	tracer := suite.App.EvmKeeper.Tracer(suite.Ctx, *msg, chainCfg)
	res, err := suite.App.EvmKeeper.ApplyMessage(suite.Ctx, msg, tracer, true)

	suite.Require().NoError(err)
	suite.Require().Equal(expectedGasUsed, res.GasUsed)
	suite.Require().False(res.Failed())
}

func (suite *StateTransitionTestSuite) TestApplyMessageWithConfig_DebugTraceFee() {
	t := suite.T()
	suite.SetupTestWithCb(t, func(a *evmd.EthermintApp, genesis evmd.GenesisState) evmd.GenesisState {
		feemarketGenesis := feemarkettypes.DefaultGenesisState()
		feemarketGenesis.Params.EnableHeight = 1
		feemarketGenesis.Params.NoBaseFee = false
		genesis[feemarkettypes.ModuleName] = a.AppCodec().MustMarshalJSON(feemarketGenesis)
		return genesis
	})
	suite.mintFeeCollector = true
	suite.SetupTest()

	baseFee := big.NewInt(1_000_000_000)
	gasTipCap := big.NewInt(0)
	gasFeeCap := big.NewInt(5_000_000_000_000)
	gasLimit := uint64(2_000_000)
	effectiveGas := new(big.Int).Add(gasTipCap, baseFee)
	effectiveFee := new(big.Int).Mul(effectiveGas, new(big.Int).SetUint64(gasLimit))

	to := common.BigToAddress(big.NewInt(1))
	msg := &core.Message{
		From:      suite.Address,
		To:        &to,
		Nonce:     suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address),
		GasLimit:  gasLimit,
		GasPrice:  uint256.MustFromBig(gasFeeCap), // fee cap, not effective price
		GasFeeCap: uint256.MustFromBig(gasFeeCap),
		GasTipCap: uint256.MustFromBig(gasTipCap),
		Value:     uint256.NewInt(0),
		Data:      nil,
	}

	cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	cfg.BaseFee = baseFee
	cfg.TxConfig = suite.App.EvmKeeper.TxConfig(suite.Ctx, common.Hash{})

	var txStarts, txEnds, gasChanges int
	cfg.Tracer = &tracing.Hooks{
		OnTxStart: func(*tracing.VMContext, *ethtypes.Transaction, common.Address) {
			txStarts++
		},
		OnTxEnd: func(*ethtypes.Receipt, error) {
			txEnds++
		},
		OnGasChange: func(_, _ uint64, _ tracing.GasChangeReason) {
			gasChanges++
		},
	}
	cfg.DebugTrace = true

	// Debug tracing charges the effective fee, min(gasTipCap + baseFee,
	// gasFeeCap) * gasLimit. With the sender funded the trace succeeds and the
	// net balance change equals effectiveGasPrice * gasUsed. commit=true so the
	// charge is observable in the committed balance.
	startBal := new(big.Int).Mul(effectiveFee, big.NewInt(2))
	suite.Require().NoError(
		suite.App.EvmKeeper.SetBalance(suite.Ctx, suite.Address, *uint256.MustFromBig(startBal), types.DefaultEVMDenom),
	)
	res, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
	suite.Require().NoError(err, "debug trace must deduct effective fee, not fee cap * gas")
	suite.Require().Equal(1, txStarts, "tracer must observe tx start")
	suite.Require().Equal(1, txEnds, "tracer must observe tx end")
	suite.Require().Greater(gasChanges, 1, "tracer must observe gas changes through execution")
	gasChangesAfterSuccess := gasChanges

	expectedCharge := new(big.Int).Mul(effectiveGas, new(big.Int).SetUint64(res.GasUsed))
	expectedBal := new(big.Int).Sub(startBal, expectedCharge)
	gotBal := suite.App.EvmKeeper.GetBalance(suite.Ctx, suite.Address.Bytes(), types.DefaultEVMDenom)
	suite.Require().Equal(expectedBal.String(), gotBal.ToBig().String(),
		"net charge must equal effective gas price * gas used")

	// Underfunded sender (one unit below the effective fee). Without TraceReplay
	// (debug_traceCall) this is a genuine error and must abort, matching
	// go-ethereum. The tracer still starts/ends and only the initial gas snapshot
	// is recorded before the gas computation fails.
	oneLess := new(big.Int).Sub(effectiveFee, big.NewInt(1))
	suite.Require().NoError(
		suite.App.EvmKeeper.SetBalance(suite.Ctx, suite.Address, *uint256.MustFromBig(oneLess), types.DefaultEVMDenom),
	)
	_, err = suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
	suite.Require().Error(err, "debug_traceCall must abort when the sender is underfunded")
	suite.Require().Equal(2, txStarts, "tracer must run on insufficient-balance debug trace attempt")
	suite.Require().Equal(2, txEnds, "tracer must end tx even when gas computation fails")
	suite.Require().Equal(
		gasChangesAfterSuccess+1,
		gasChanges,
		"failed attempt should only record the initial gas snapshot before the gas computation fails",
	)
	gotBal = suite.App.EvmKeeper.GetBalance(suite.Ctx, suite.Address.Bytes(), types.DefaultEVMDenom)
	suite.Require().Equal(oneLess.String(), gotBal.ToBig().String(),
		"aborted trace must not change the balance")
	gasChangesAfterStrict := gasChanges

	// With TraceReplay set (the TraceTx/TraceBlock path) the same underfunded
	// sender must NOT abort: it logs, skips the fee, and still executes the tx.
	// No fee is charged and the matching refund is skipped, so the balance is
	// left untouched.
	cfg.TraceReplay = true
	suite.Require().NoError(
		suite.App.EvmKeeper.SetBalance(suite.Ctx, suite.Address, *uint256.MustFromBig(oneLess), types.DefaultEVMDenom),
	)
	_, err = suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
	suite.Require().NoError(err, "replay trace must not abort when the sender is underfunded")
	suite.Require().Equal(3, txStarts, "tracer must run on relaxed debug trace attempt")
	suite.Require().Equal(3, txEnds, "tracer must end tx on relaxed debug trace attempt")
	suite.Require().Greater(gasChanges, gasChangesAfterStrict,
		"relaxed trace must still execute and record gas changes")
	gotBal = suite.App.EvmKeeper.GetBalance(suite.Ctx, suite.Address.Bytes(), types.DefaultEVMDenom)
	suite.Require().Equal(oneLess.String(), gotBal.ToBig().String(),
		"no fee must be charged when the gas computation is relaxed")
}

func (suite *StateTransitionTestSuite) TestApplyMessageWithConfig() {
	var (
		msg             *core.Message
		err             error
		expectedGasUsed uint64
		config          *keeper.EVMConfig
		keeperParams    types.Params
		signer          ethtypes.Signer
		vmdb            *statedb.StateDB
		chainCfg        *params.ChainConfig
	)

	testCases := []struct {
		name     string
		malleate func()
		expErr   bool
	}{
		{
			"messsage applied ok",
			func() {
				msg, err = newNativeMessage(
					vmdb.GetNonce(suite.Address),
					suite.Ctx.BlockHeight(),
					suite.Address,
					chainCfg,
					suite.Signer,
					signer,
					ethtypes.AccessListTxType,
					nil,
					nil,
				)
				suite.Require().NoError(err)
			},
			false,
		},
		{
			"call contract tx with config param EnableCall = false",
			func() {
				config.Params.EnableCall = false
				msg, err = newNativeMessage(
					vmdb.GetNonce(suite.Address),
					suite.Ctx.BlockHeight(),
					suite.Address,
					chainCfg,
					suite.Signer,
					signer,
					ethtypes.AccessListTxType,
					nil,
					nil,
				)
				suite.Require().NoError(err)
			},
			true,
		},
		{
			"create contract tx with config param EnableCreate = false",
			func() {
				msg, err = suite.createContractGethMsg(vmdb.GetNonce(suite.Address), signer, big.NewInt(1))
				suite.Require().NoError(err)
				config.Params.EnableCreate = false
			},
			true,
		},
	}

	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.name), func() {
			suite.SetupTest()
			expectedGasUsed = params.TxGas

			config, err = suite.App.EvmKeeper.EVMConfig(suite.Ctx, big.NewInt(9000), common.Hash{})
			suite.Require().NoError(err)

			keeperParams = suite.App.EvmKeeper.GetParams(suite.Ctx)
			chainCfg = keeperParams.ChainConfig.EthereumConfig(suite.App.EvmKeeper.ChainID())
			signer = ethtypes.LatestSignerForChainID(suite.App.EvmKeeper.ChainID())
			vmdb = suite.StateDB()
			config.TxConfig = suite.App.EvmKeeper.TxConfig(suite.Ctx, common.Hash{})

			tc.malleate()
			result, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, config, true)
			if tc.expErr {
				suite.Require().Error(err)
				return
			}

			suite.Require().NoError(err)
			suite.Require().False(result.Failed())
			suite.Require().Equal(expectedGasUsed, result.GasUsed)
		})
	}
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationSurvivesFailedExecutionWithAndWithoutHooks() {
	testCases := []struct {
		name       string
		setupHooks func()
	}{
		{
			name: "no hooks",
		},
		{
			name: "hooks enabled",
			setupHooks: func() {
				suite.App.EvmKeeper.SetHooks(keeper.NewMultiEvmHooks(&LogRecordHook{}))
			},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			if tc.setupHooks != nil {
				tc.setupHooks()
			}

			failingTarget := common.HexToAddress("0x0000000000000000000000000000000000007702")
			delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
			authorityKey, err := crypto.GenerateKey()
			suite.Require().NoError(err)
			authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

			vmdb := suite.StateDB()
			vmdb.SetCode(failingTarget, []byte{0xfe}, 0)
			suite.Require().NoError(vmdb.Commit())

			msg := suite.buildSetCodeTx(failingTarget, authorityKey, delegate, 0, 100000)
			res, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, msg)
			suite.Require().NoError(err)
			suite.Require().True(res.Failed())
			suite.Require().NotEmpty(res.VmError)

			suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)
		})
	}
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationSurvivesPostHookFailure() {
	suite.SetupTest()
	suite.App.EvmKeeper.SetHooks(keeper.NewMultiEvmHooks(FailureHook{}))

	stateChangingTarget := common.HexToAddress("0x0000000000000000000000000000000000007703")
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
	authorityKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

	// PUSH1 0x02 PUSH1 0x01 SSTORE STOP
	targetCode := common.FromHex("0x600260015500")
	vmdb := suite.StateDB()
	vmdb.SetCode(stateChangingTarget, targetCode, 0)
	suite.Require().NoError(vmdb.Commit())

	msg := suite.buildSetCodeTx(stateChangingTarget, authorityKey, delegate, 0, 100000)
	res, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, msg)
	suite.Require().NoError(err)
	suite.Require().True(res.Failed())
	suite.Require().Equal(types.ErrPostTxProcessing.Error(), res.VmError)
	suite.Require().Empty(res.Logs)

	suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)
	storageValue := suite.StateDB().GetState(stateChangingTarget, common.BigToHash(big.NewInt(1)))
	suite.Require().Equal(common.Hash{}, storageValue, "posthook failure must still roll back ordinary EVM state")
}

func (suite *StateTransitionTestSuite) TestPrestateTracerSeesSetCodeAuthority() {
	suite.SetupTest()

	target := common.HexToAddress("0x00000000000000000000000000000000000c0ffe")
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")

	run := func(tracerCfg string) (map[string]json.RawMessage, string) {
		authorityKey, err := crypto.GenerateKey()
		suite.Require().NoError(err)
		authority := crypto.PubkeyToAddress(authorityKey.PublicKey)
		suite.Require().NoError(suite.App.EvmKeeper.SetBalance(
			suite.Ctx, authority, *uint256.NewInt(1_000_000), types.DefaultEVMDenom,
		))

		ethMsg := suite.buildSetCodeTx(target, authorityKey, delegate, 0, 100000)
		msg, err := ethMsg.AsMessage(nil)
		suite.Require().NoError(err)

		cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
		suite.Require().NoError(err)
		cfg.TxConfig = suite.App.EvmKeeper.TxConfig(suite.Ctx, common.Hash{})
		tracer, err := tracers.DefaultDirectory.New("prestateTracer", &tracers.Context{}, json.RawMessage(tracerCfg), cfg.ChainConfig)
		suite.Require().NoError(err)
		cfg.Tracer = tracer.Hooks

		res, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, false)
		suite.Require().NoError(err)
		suite.Require().False(res.Failed(), res.VmError)

		raw, err := tracer.GetResult()
		suite.Require().NoError(err)
		var out map[string]json.RawMessage
		suite.Require().NoError(json.Unmarshal(raw, &out))
		return out, strings.ToLower(authority.Hex())
	}

	prestate, authority := run(`{}`)
	suite.Require().Contains(prestate, authority, "authority must appear in prestate")

	diff, authority := run(`{"diffMode":true}`)
	var post map[string]struct {
		Nonce uint64        `json:"nonce"`
		Code  hexutil.Bytes `json:"code"`
	}
	suite.Require().NoError(json.Unmarshal(diff["post"], &post))
	suite.Require().Contains(post, authority, "authority must appear in diff post state")
	suite.Require().Equal(uint64(1), post[authority].Nonce)
	suite.Require().Equal(hexutil.Bytes(ethtypes.AddressToDelegation(delegate)), post[authority].Code)
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationNotCommittedOnCosmosLevelError() {
	suite.SetupTest()
	suite.App.EvmKeeper.SetHooks(keeper.NewMultiEvmHooks(&LogRecordHook{}))

	failingTarget := common.HexToAddress("0x0000000000000000000000000000000000007709")
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
	authorityKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

	vmdb := suite.StateDB()
	vmdb.SetCode(failingTarget, []byte{0xfe}, 0)
	suite.Require().NoError(vmdb.Commit())

	suite.App.EvmKeeper.SetTransientGasUsed(suite.Ctx, math.MaxUint64)

	msg := suite.buildSetCodeTx(failingTarget, authorityKey, delegate, 0, 100000)
	_, err = suite.App.EvmKeeper.EthereumTx(suite.Ctx, msg)
	suite.Require().Error(err)
	suite.Require().Contains(err.Error(), "failed to add transient gas used")

	vmdb = suite.StateDB()
	suite.Require().Zero(vmdb.GetNonce(authority))
	suite.Require().Empty(vmdb.GetCode(authority))
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationDurableCtxIgnoredWhenCommitFalse() {
	suite.SetupTest()

	target := common.HexToAddress("0x0000000000000000000000000000000000007707")
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
	authorityKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

	cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	cfg.DurableSetCodeAuthorizationCtx = &suite.Ctx

	msgEth := suite.buildSetCodeTx(target, authorityKey, delegate, 0, 100000)
	msg, err := msgEth.AsMessage(cfg.BaseFee)
	suite.Require().NoError(err)
	res, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, false)
	suite.Require().NoError(err)
	suite.Require().False(res.Failed())

	vmdb := suite.StateDB()
	suite.Require().Zero(vmdb.GetNonce(authority))
	suite.Require().Empty(vmdb.GetCode(authority))
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationDurableReplayDoesNotEmitEthereumEvents() {
	suite.SetupTest()

	target := common.HexToAddress("0x0000000000000000000000000000000000007708")
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
	authorityKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

	tmpCtx, commit := suite.Ctx.CacheContext()
	cfg, err := suite.App.EvmKeeper.EVMConfig(tmpCtx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	// Mirror the production ApplyTransaction setup: the durable authorization
	// context is a sibling cache branch of the parent ctx (not the parent
	// itself), so the durable replay runs into an isolated store the main
	// execution ctx cannot observe. Sharing the parent here would let the
	// durable commit's account writes collide with the main statedb commit
	// under the auth keeper's unique account-number index, since account
	// numbers are now generated deterministically per address.
	durableCtx, _ := suite.Ctx.CacheContext()
	cfg.DurableSetCodeAuthorizationCtx = &durableCtx

	var (
		authorizationNonceChanges int
		authorizationCodeChanges  int
		ethereumLogs              int
	)
	cfg.Tracer = &tracing.Hooks{
		OnNonceChangeV2: func(addr common.Address, _, _ uint64, reason tracing.NonceChangeReason) {
			if addr == authority && reason == tracing.NonceChangeAuthorization {
				authorizationNonceChanges++
			}
		},
		OnCodeChangeV2: func(addr common.Address, _ common.Hash, _ []byte, _ common.Hash, _ []byte, reason tracing.CodeChangeReason) {
			if addr == authority && reason == tracing.CodeChangeAuthorization {
				authorizationCodeChanges++
			}
		},
		OnLog: func(*ethtypes.Log) {
			ethereumLogs++
		},
	}

	msgEth := suite.buildSetCodeTx(target, authorityKey, delegate, 0, 100000)
	msg, err := msgEth.AsMessage(cfg.BaseFee)
	suite.Require().NoError(err)
	res, err := suite.App.EvmKeeper.ApplyMessageWithConfig(tmpCtx, msg, cfg, true)
	suite.Require().NoError(err)
	suite.Require().False(res.Failed())
	commit()

	suite.Require().Zero(authorizationNonceChanges)
	suite.Require().Zero(authorizationCodeChanges)
	suite.Require().Zero(ethereumLogs)
	suite.Require().Empty(res.Logs)
	suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationReplayByDifferentOuterSignerSkippedAfterFailedExecution() {
	testCases := []struct {
		name       string
		setupHooks func()
	}{
		{
			name: "no hooks",
		},
		{
			name: "hooks enabled",
			setupHooks: func() {
				suite.App.EvmKeeper.SetHooks(keeper.NewMultiEvmHooks(&LogRecordHook{}))
			},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			if tc.setupHooks != nil {
				tc.setupHooks()
			}

			failingTarget := common.HexToAddress("0x0000000000000000000000000000000000007704")
			successTarget := common.HexToAddress("0x0000000000000000000000000000000000007705")
			delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
			authorityKey, err := crypto.GenerateKey()
			suite.Require().NoError(err)
			replayKey, err := crypto.GenerateKey()
			suite.Require().NoError(err)
			authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

			vmdb := suite.StateDB()
			vmdb.SetCode(failingTarget, common.FromHex("0x60006000fd"), 0)
			suite.Require().NoError(vmdb.Commit())

			auth := suite.signSetCodeAuthorization(authorityKey, delegate, 0)
			firstMsg := suite.buildSetCodeTxWithAuth(failingTarget, suite.senderKey(), auth, 100000)
			firstRes, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, firstMsg)
			suite.Require().NoError(err)
			suite.Require().True(firstRes.Failed())
			suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)

			replayMsg := suite.buildSetCodeTxWithAuth(successTarget, replayKey, auth, 100000)
			replayRes, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, replayMsg)
			suite.Require().NoError(err)
			suite.Require().False(replayRes.Failed())

			suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)
		})
	}
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationReplayByDifferentOuterSignerSkippedAfterPostHookFailure() {
	suite.SetupTest()
	suite.App.EvmKeeper.SetHooks(keeper.NewMultiEvmHooks(&oneShotFailureHook{}))

	successTarget := common.HexToAddress("0x0000000000000000000000000000000000007706")
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
	authorityKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	replayKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

	auth := suite.signSetCodeAuthorization(authorityKey, delegate, 0)
	firstMsg := suite.buildSetCodeTxWithAuth(successTarget, suite.senderKey(), auth, 100000)
	firstRes, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, firstMsg)
	suite.Require().NoError(err)
	suite.Require().True(firstRes.Failed())
	suite.Require().Equal(types.ErrPostTxProcessing.Error(), firstRes.VmError)
	suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)

	replayMsg := suite.buildSetCodeTxWithAuth(successTarget, replayKey, auth, 100000)
	replayRes, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, replayMsg)
	suite.Require().NoError(err)
	suite.Require().False(replayRes.Failed())

	suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)
}

func (suite *StateTransitionTestSuite) TestSetCodeAuthorizationDrainCallRolledBackButAuthorizationConsumedOnPostHookFailure() {
	suite.SetupTest()
	suite.App.EvmKeeper.SetHooks(keeper.NewMultiEvmHooks(FailureHook{}))

	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
	victimBalance := uint256.NewInt(1000000000)
	authorityKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	outerKey, err := crypto.GenerateKey()
	suite.Require().NoError(err)
	authority := crypto.PubkeyToAddress(authorityKey.PublicKey)
	outer := crypto.PubkeyToAddress(outerKey.PublicKey)

	// CALL(CALLER, SELFBALANCE): a permissive delegate used by the PoC drain case.
	drainRuntime := common.FromHex("0x600060006000600047335af100")
	vmdb := suite.StateDB()
	vmdb.SetCode(delegate, drainRuntime, 0)
	vmdb.AddBalance(authority, victimBalance, 0)
	suite.Require().NoError(vmdb.Commit())

	auth := suite.signSetCodeAuthorization(authorityKey, delegate, 0)
	msg := suite.buildSetCodeTxWithAuth(authority, outerKey, auth, 200000)
	res, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, msg)
	suite.Require().NoError(err)
	suite.Require().True(res.Failed())
	suite.Require().Equal(types.ErrPostTxProcessing.Error(), res.VmError)

	suite.requireSetCodeAuthorizationConsumed(authority, delegate, 1)
	suite.Require().Equal(victimBalance.ToBig(), suite.App.EvmKeeper.GetEVMDenomBalance(suite.Ctx, authority))
	suite.Require().Zero(suite.App.EvmKeeper.GetEVMDenomBalance(suite.Ctx, outer).Sign())
}

// The delegate's code runs BALANCE(probe); comparing gas across probes tells whether
// the probe was warm. Gas limit stays low so the MinGasMultiplier floor doesn't mask
// the cold/warm delta.
func (suite *StateTransitionTestSuite) TestSetCodeDelegationTargetIsWarmed() {
	delegate := common.HexToAddress("0x000000000000000000000000000000000000dE1E")
	unrelated := common.HexToAddress("0x000000000000000000000000000000000000c01d")

	gasUsedProbing := func(probeOf func(authority common.Address) common.Address) uint64 {
		suite.SetupTest()

		authorityKey, err := crypto.GenerateKey()
		suite.Require().NoError(err)
		authority := crypto.PubkeyToAddress(authorityKey.PublicKey)

		vmdb := suite.StateDB()
		vmdb.SetCode(delegate, balanceProbeCode(probeOf(authority)), 0)
		suite.Require().NoError(vmdb.Commit())

		auth := suite.signSetCodeAuthorization(authorityKey, delegate, 0)
		msg := suite.buildSetCodeTxWithAuth(authority, suite.senderKey(), auth, 60000)
		res, err := suite.App.EvmKeeper.EthereumTx(suite.Ctx, msg)
		suite.Require().NoError(err)
		suite.Require().False(res.Failed(), res.VmError)
		return res.GasUsed
	}

	coldGas := gasUsedProbing(func(common.Address) common.Address { return unrelated })
	destinationGas := gasUsedProbing(func(authority common.Address) common.Address { return authority })
	delegateGas := gasUsedProbing(func(common.Address) common.Address { return delegate })

	coldWarmDelta := params.ColdAccountAccessCostEIP2929 - params.WarmStorageReadCostEIP2929
	suite.Require().Equal(coldWarmDelta, coldGas-destinationGas, "tx destination should be warm")
	suite.Require().Equal(destinationGas, delegateGas, "delegation target should be warm")
}

func balanceProbeCode(probe common.Address) []byte {
	code := append([]byte{byte(vm.PUSH20)}, probe.Bytes()...)
	return append(code, byte(vm.BALANCE), byte(vm.POP), byte(vm.STOP))
}

func (suite *StateTransitionTestSuite) buildSetCodeTx(
	to common.Address,
	authorityKey *ecdsa.PrivateKey,
	delegate common.Address,
	authorityNonce uint64,
	gasLimit uint64,
) *types.MsgEthereumTx {
	auth := suite.signSetCodeAuthorization(authorityKey, delegate, authorityNonce)
	return suite.buildSetCodeTxWithAuth(to, suite.senderKey(), auth, gasLimit)
}

func (suite *StateTransitionTestSuite) signSetCodeAuthorization(
	authorityKey *ecdsa.PrivateKey,
	delegate common.Address,
	authorityNonce uint64,
) ethtypes.SetCodeAuthorization {
	auth, err := ethtypes.SignSetCode(authorityKey, ethtypes.SetCodeAuthorization{
		ChainID: *uint256.MustFromBig(suite.App.EvmKeeper.ChainID()),
		Address: delegate,
		Nonce:   authorityNonce,
	})
	suite.Require().NoError(err)
	return auth
}

func (suite *StateTransitionTestSuite) buildSetCodeTxWithAuth(
	to common.Address,
	outerKey *ecdsa.PrivateKey,
	auth ethtypes.SetCodeAuthorization,
	gasLimit uint64,
) *types.MsgEthereumTx {
	outer := crypto.PubkeyToAddress(outerKey.PublicKey)
	tx := ethtypes.NewTx(&ethtypes.SetCodeTx{
		ChainID:   uint256.MustFromBig(suite.App.EvmKeeper.ChainID()),
		Nonce:     suite.App.EvmKeeper.GetNonce(suite.Ctx, outer),
		GasTipCap: uint256.NewInt(0),
		GasFeeCap: uint256.NewInt(0),
		Gas:       gasLimit,
		To:        to,
		Value:     uint256.NewInt(0),
		AuthList:  []ethtypes.SetCodeAuthorization{auth},
	})

	signer := ethtypes.NewPragueSigner(suite.App.EvmKeeper.ChainID())
	signedTx, err := ethtypes.SignTx(tx, signer, outerKey)
	suite.Require().NoError(err)

	msg := &types.MsgEthereumTx{}
	suite.Require().NoError(msg.FromSignedEthereumTx(signedTx, signer))
	return msg
}

func (suite *StateTransitionTestSuite) senderKey() *ecdsa.PrivateKey {
	senderKey, err := crypto.ToECDSA(suite.PrivKey.Key)
	suite.Require().NoError(err)
	return senderKey
}

func (suite *StateTransitionTestSuite) requireSetCodeAuthorizationConsumed(
	authority common.Address,
	delegate common.Address,
	expectedNonce uint64,
) {
	vmdb := suite.StateDB()
	suite.Require().Equal(expectedNonce, vmdb.GetNonce(authority))
	suite.Require().Equal(ethtypes.AddressToDelegation(delegate), vmdb.GetCode(authority))
}

type oneShotFailureHook struct {
	called bool
}

func (h *oneShotFailureHook) PostTxProcessing(ctx sdk.Context, msg *core.Message, receipt *ethtypes.Receipt) error {
	if h.called {
		return nil
	}
	h.called = true
	return fmt.Errorf("mock transient error")
}

func (suite *StateTransitionTestSuite) createContractGethMsg(nonce uint64, signer ethtypes.Signer, gasPrice *big.Int) (*core.Message, error) {
	ethMsg, err := utiltx.CreateContractMsgTx(nonce, signer, gasPrice, suite.Address, suite.Signer)
	if err != nil {
		return nil, err
	}
	return ethMsg.AsMessage(nil)
}

func (suite *StateTransitionTestSuite) TestGetProposerAddress() {
	var a sdk.ConsAddress
	address := sdk.ConsAddress(suite.Address.Bytes())
	proposerAddress := sdk.ConsAddress(suite.Ctx.BlockHeader().ProposerAddress)
	testCases := []struct {
		msg    string
		adr    sdk.ConsAddress
		expAdr sdk.ConsAddress
	}{
		{
			"proposer address provided",
			address,
			address,
		},
		{
			"nil proposer address provided",
			nil,
			proposerAddress,
		},
		{
			"typed nil proposer address provided",
			a,
			proposerAddress,
		},
	}
	for _, tc := range testCases {
		suite.Run(fmt.Sprintf("Case %s", tc.msg), func() {
			suite.Require().Equal(tc.expAdr, keeper.GetProposerAddress(suite.Ctx, tc.adr))
		})
	}
}

func (suite *StateTransitionTestSuite) TestBlobBaseFeeOpcode() {
	// Bytecode: BLOBBASEFEE(0x4a), PUSH1 0x00, MSTORE, PUSH1 0x20, PUSH1 0x00, RETURN
	// This pushes the blob base fee onto the stack, stores it at memory offset 0, and returns 32 bytes.
	blobBaseFeeCode := common.FromHex("4a60005260206000f3")
	targetAddr := common.HexToAddress("0x00000000000000000000000000000000000000bb")

	suite.Run("default zero", func() {
		suite.SetupTest()

		vmdb := suite.StateDB()
		vmdb.SetCode(targetAddr, blobBaseFeeCode, 0)
		suite.Require().NoError(vmdb.Commit())

		cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
		suite.Require().NoError(err)
		cfg.TxConfig = suite.App.EvmKeeper.TxConfig(suite.Ctx, common.Hash{})

		msg := &core.Message{
			To:        &targetAddr,
			From:      suite.Address,
			Nonce:     suite.StateDB().GetNonce(suite.Address),
			Value:     uint256.NewInt(0),
			GasLimit:  100000,
			GasPrice:  uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			GasTipCap: uint256.NewInt(0),
			Data:      nil,
		}

		result, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
		suite.Require().NoError(err)
		suite.Require().Empty(result.VmError, "BLOBBASEFEE opcode should not cause a VM error")

		suite.Require().Len(result.Ret, 32, "should return 32 bytes")
		expected := make([]byte, 32)
		suite.Require().Equal(expected, result.Ret, "BLOBBASEFEE should return 0")
	})

	suite.Run("block override", func() {
		suite.SetupTest()

		vmdb := suite.StateDB()
		vmdb.SetCode(targetAddr, blobBaseFeeCode, 0)
		suite.Require().NoError(vmdb.Commit())

		cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
		suite.Require().NoError(err)
		cfg.TxConfig = suite.App.EvmKeeper.TxConfig(suite.Ctx, common.Hash{})
		cfg.BlockOverrides = &rpctypes.BlockOverrides{
			BlobBaseFee: (*hexutil.Big)(big.NewInt(42)),
		}

		msg := &core.Message{
			To:        &targetAddr,
			From:      suite.Address,
			Nonce:     suite.StateDB().GetNonce(suite.Address),
			Value:     uint256.NewInt(0),
			GasLimit:  100000,
			GasPrice:  uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			GasTipCap: uint256.NewInt(0),
			Data:      nil,
		}

		result, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
		suite.Require().NoError(err)
		suite.Require().Empty(result.VmError, "BLOBBASEFEE opcode should not cause a VM error")

		suite.Require().Len(result.Ret, 32, "should return 32 bytes")
		expected := common.BigToHash(big.NewInt(42)).Bytes()
		suite.Require().Equal(expected, result.Ret, "BLOBBASEFEE should return overridden value 42")
	})
}

// TestPragueFloorDataGas verifies EIP-7623 floor data gas enforcement in ApplyMessageWithConfig.
// A transaction whose gasLimit >= intrinsicGas but < floorDataGas must be rejected,
// and when gasLimit >= floorDataGas the charged gas must be at least floorDataGas.
func (suite *StateTransitionTestSuite) TestPragueFloorDataGas() {
	suite.SetupTest()

	calldata := bytes.Repeat([]byte{0xff}, 1024)
	ethCfg := suite.App.EvmKeeper.GetParams(suite.Ctx).ChainConfig.EthereumConfig(suite.App.EvmKeeper.ChainID())
	rules := ethCfg.Rules(big.NewInt(suite.Ctx.BlockHeight()), ethCfg.MergeNetsplitBlock != nil, uint64(suite.Ctx.BlockHeader().Time.Unix()))
	intrinsicGas, err := suite.App.EvmKeeper.GetEthIntrinsicGas(&core.Message{To: &suite.Address, Data: calldata}, rules)
	suite.Require().NoError(err)
	floorDataGas, err := core.FloorDataGas(rules, suite.Address, &suite.Address, nil, calldata, nil)
	suite.Require().NoError(err)
	suite.Require().Less(intrinsicGas, floorDataGas, "test invariant: floor > intrinsic")

	to := suite.Address
	cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	cfg.TxConfig = suite.App.EvmKeeper.TxConfig(suite.Ctx, common.Hash{})

	suite.Require().True(cfg.Rules.IsPrague, "Prague must be active for this test")

	suite.Run("rejects gasLimit below floor", func() {
		msg := &core.Message{
			To:        &to,
			From:      suite.Address,
			Nonce:     suite.StateDB().GetNonce(suite.Address),
			Value:     uint256.NewInt(0),
			GasLimit:  intrinsicGas,
			GasPrice:  uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			GasTipCap: uint256.NewInt(0),
			Data:      calldata,
		}

		_, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
		suite.Require().Error(err, "must reject gasLimit < floorDataGas under Prague")
		suite.Require().Contains(err.Error(), "floor data gas")
	})

	suite.Run("accepts gasLimit at floor and charges floor gas", func() {
		msg := &core.Message{
			To:        &to,
			From:      suite.Address,
			Nonce:     suite.StateDB().GetNonce(suite.Address),
			Value:     uint256.NewInt(0),
			GasLimit:  floorDataGas, // exactly at floor
			GasPrice:  uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			GasTipCap: uint256.NewInt(0),
			Data:      calldata,
		}

		result, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
		suite.Require().NoError(err)
		suite.Require().False(result.Failed())
		// Charged gas must equal floorDataGas even though actual EVM execution cost < floor.
		suite.Require().GreaterOrEqual(result.GasUsed, floorDataGas,
			"gasUsed must be at least floorDataGas under Prague EIP-7623")
	})

	suite.Run("accepts gasLimit above floor and charges at least floor gas", func() {
		msg := &core.Message{
			To:        &to,
			From:      suite.Address,
			Nonce:     suite.StateDB().GetNonce(suite.Address),
			Value:     uint256.NewInt(0),
			GasLimit:  floorDataGas * 2, // well above floor
			GasPrice:  uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			GasTipCap: uint256.NewInt(0),
			Data:      calldata,
		}

		result, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
		suite.Require().NoError(err)
		suite.Require().False(result.Failed())
		suite.Require().GreaterOrEqual(result.GasUsed, floorDataGas,
			"gasUsed must be at least floorDataGas under Prague EIP-7623")
	})
}

// TestOsakaMaxTxGas verifies that the EIP-7825 per-tx gas cap applies to transactions
// once Osaka is active, but not to messages applied directly (eth_call, module calls).
func (suite *StateTransitionTestSuite) TestOsakaMaxTxGas() {
	suite.SetupTest()

	to := suite.Address
	cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	cfg.TxConfig = suite.App.EvmKeeper.TxConfig(suite.Ctx, common.Hash{})

	suite.Require().True(cfg.Rules.IsOsaka, "Osaka must be active for this test")

	newMsg := func(gasLimit uint64) *core.Message {
		return &core.Message{
			To:        &to,
			From:      suite.Address,
			Nonce:     suite.StateDB().GetNonce(suite.Address),
			Value:     uint256.NewInt(0),
			GasLimit:  gasLimit,
			GasPrice:  uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			GasTipCap: uint256.NewInt(0),
		}
	}

	suite.Run("ApplyTransaction rejects gasLimit above MaxTxGas", func() {
		signer := ethtypes.LatestSignerForChainID(suite.App.EvmKeeper.ChainID())
		tx, err := ethtypes.SignNewTx(suite.senderKey(), signer, &ethtypes.DynamicFeeTx{
			ChainID:   suite.App.EvmKeeper.ChainID(),
			Nonce:     suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address),
			GasTipCap: big.NewInt(0),
			GasFeeCap: big.NewInt(0),
			Gas:       params.MaxTxGas + 1,
			To:        &to,
			Value:     big.NewInt(0),
		})
		suite.Require().NoError(err)
		msgEth := &types.MsgEthereumTx{}
		suite.Require().NoError(msgEth.FromSignedEthereumTx(tx, signer))

		_, err = suite.App.EvmKeeper.ApplyTransaction(suite.Ctx, msgEth)
		suite.Require().ErrorIs(err, core.ErrGasLimitTooHigh)
	})

	suite.Run("accepts gasLimit at MaxTxGas", func() {
		result, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, newMsg(params.MaxTxGas), cfg, true)
		suite.Require().NoError(err)
		suite.Require().False(result.Failed())
	})

	suite.Run("messages applied directly are not capped", func() {
		result, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, newMsg(params.MaxTxGas+1), cfg, true)
		suite.Require().NoError(err)
		suite.Require().False(result.Failed())

		result, err = suite.App.EvmKeeper.ApplyMessage(suite.Ctx, newMsg(params.MaxTxGas+1), nil, false)
		suite.Require().NoError(err)
		suite.Require().False(result.Failed())
	})
}

// TestAmsterdamBestEffort smoke-tests the Amsterdam features ethermint supports:
// EIP-7708 transfer logs and EIP-8037 state gas, which
// is charged from the execution gas since ethermint keeps a single gas pool.
func (suite *StateTransitionTestSuite) TestAmsterdamBestEffort() {
	suite.SetupTest()
	// The block config is cached per block, so build the pre-Amsterdam one in a branch.
	preCtx, _ := suite.Ctx.CacheContext()
	preCfg, err := suite.App.EvmKeeper.EVMConfig(preCtx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	suite.Require().False(preCfg.Rules.IsAmsterdam)

	evmParams := suite.App.EvmKeeper.GetParams(suite.Ctx)
	zero := sdkmath.ZeroInt()
	evmParams.ChainConfig.AmsterdamTime = &zero
	suite.Require().Error(suite.App.EvmKeeper.SetParams(suite.Ctx, evmParams))
	// SetParams refuses Amsterdam, so write the params to the store directly.
	suite.Ctx.KVStore(suite.App.GetKey(types.StoreKey)).
		Set(types.KeyPrefixParams, suite.App.AppCodec().MustMarshal(&evmParams))

	cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	suite.Require().True(cfg.Rules.IsAmsterdam)

	suite.Require().NoError(suite.App.EvmKeeper.SetBalance(suite.Ctx, suite.Address, *uint256.NewInt(1e18), types.DefaultEVMDenom))

	suite.Run("value transfer emits an EIP-7708 log", func() {
		to := common.Address{0x77}
		msg := &core.Message{
			From:      suite.Address,
			To:        &to,
			Nonce:     suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address),
			Value:     uint256.NewInt(1000),
			GasLimit:  params.MaxTxGas,
			GasPrice:  uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			GasTipCap: uint256.NewInt(0),
		}
		res, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, msg, cfg, true)
		suite.Require().NoError(err)
		suite.Require().False(res.Failed(), res.VmError)
		suite.Require().Len(res.Logs, 1)
		suite.Require().Equal(ethtypes.EthTransferLog(suite.Address, to, uint256.NewInt(1000)).Topics, types.LogsToEthereum(res.Logs)[0].Topics)
	})

	suite.Run("contract deployment pays state gas", func() {
		// Init code PUSH1 0x20 PUSH1 0x00 RETURN deploys 32 zero bytes.
		newMsg := func() *core.Message {
			return &core.Message{
				From:      suite.Address,
				Nonce:     suite.App.EvmKeeper.GetNonce(suite.Ctx, suite.Address),
				Value:     uint256.NewInt(0),
				GasLimit:  params.MaxTxGas,
				GasPrice:  uint256.NewInt(0),
				GasFeeCap: uint256.NewInt(0),
				GasTipCap: uint256.NewInt(0),
				Data:      []byte{0x60, 0x20, 0x60, 0x00, 0xf3},
			}
		}
		// Report the actual gas used rather than the 50% gas-limit floor.
		preCfg.FeeMarketParams.MinGasMultiplier = sdkmath.LegacyZeroDec()
		cfg.FeeMarketParams.MinGasMultiplier = sdkmath.LegacyZeroDec()
		pre, err := suite.App.EvmKeeper.ApplyMessageWithConfig(preCtx, newMsg(), preCfg, false)
		suite.Require().NoError(err)
		suite.Require().False(pre.Failed(), pre.VmError)

		res, err := suite.App.EvmKeeper.ApplyMessageWithConfig(suite.Ctx, newMsg(), cfg, false)
		suite.Require().NoError(err)
		suite.Require().False(res.Failed(), res.VmError)
		// The code deposit is priced per state byte. The top-level account creation
		// state charge is not implemented yet.
		suite.Require().Greater(res.GasUsed, uint64(32*params.CostPerStateByte))
		suite.Require().NotEqual(pre.GasUsed, res.GasUsed)
	})
}

// TestEVMConfigRulesMatchInterpreter checks that the block config rules agree with
// the interpreter's even when merge_netsplit_block is unset.
func (suite *StateTransitionTestSuite) TestEVMConfigRulesMatchInterpreter() {
	suite.SetupTest()
	evmParams := suite.App.EvmKeeper.GetParams(suite.Ctx)
	evmParams.ChainConfig.MergeNetsplitBlock = nil
	suite.Require().NoError(suite.App.EvmKeeper.SetParams(suite.Ctx, evmParams))
	suite.App.EvmKeeper.RemoveParamsCache(suite.Ctx)

	cfg, err := suite.App.EvmKeeper.EVMConfig(suite.Ctx, suite.App.EvmKeeper.ChainID(), common.Hash{})
	suite.Require().NoError(err)
	evm := suite.App.EvmKeeper.NewEVM(suite.Ctx, &core.Message{From: suite.Address}, cfg, suite.StateDB())
	suite.Require().Equal(evm.GetRules(), cfg.Rules)
}

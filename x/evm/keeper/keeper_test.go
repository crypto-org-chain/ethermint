package keeper_test

import (
	_ "embed"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/client"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/evmos/ethermint/testutil"
	feemarkettypes "github.com/evmos/ethermint/x/feemarket/types"

	"github.com/evmos/ethermint/encoding"
	"github.com/evmos/ethermint/evmd"
	ethermint "github.com/evmos/ethermint/types"
	"github.com/evmos/ethermint/x/evm/statedb"
	"github.com/evmos/ethermint/x/evm/types"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethparams "github.com/ethereum/go-ethereum/params"
)

type KeeperTestSuite struct {
	testutil.EVMTestSuiteWithAccountAndQueryClient
	// for generate test tx
	clientCtx client.Context
	ethSigner ethtypes.Signer

	enableFeemarket bool
	enableLondonHF  bool
	denom           string
}

func TestKeeperTestSuite(t *testing.T) {
	s := new(KeeperTestSuite)
	s.enableFeemarket = false
	s.enableLondonHF = true
	suite.Run(t, s)
}

func (suite *KeeperTestSuite) SetupTest() {
	suite.EVMTestSuiteWithAccountAndQueryClient.SetupTestWithCb(suite.T(), func(app *evmd.EthermintApp, genesis evmd.GenesisState) evmd.GenesisState {
		feemarketGenesis := feemarkettypes.DefaultGenesisState()
		if suite.enableFeemarket {
			feemarketGenesis.Params.EnableHeight = 1
			feemarketGenesis.Params.NoBaseFee = false
		} else {
			feemarketGenesis.Params.NoBaseFee = true
		}
		genesis[feemarkettypes.ModuleName] = app.AppCodec().MustMarshalJSON(feemarketGenesis)
		if !suite.enableLondonHF {
			evmGenesis := types.DefaultGenesisState()
			maxInt := sdkmath.NewInt(math.MaxInt64)
			evmGenesis.Params.ChainConfig.LondonBlock = &maxInt
			evmGenesis.Params.ChainConfig.ArrowGlacierBlock = &maxInt
			evmGenesis.Params.ChainConfig.GrayGlacierBlock = &maxInt
			evmGenesis.Params.ChainConfig.MergeNetsplitBlock = &maxInt
			evmGenesis.Params.ChainConfig.ShanghaiTime = &maxInt
			evmGenesis.Params.ChainConfig.CancunTime = &maxInt
			evmGenesis.Params.ChainConfig.PragueTime = &maxInt
			evmGenesis.Params.ChainConfig.OsakaTime = &maxInt
			genesis[types.ModuleName] = app.AppCodec().MustMarshalJSON(evmGenesis)
		}
		return genesis
	})
	encodingConfig := encoding.MakeConfig()
	suite.clientCtx = client.Context{}.WithTxConfig(encodingConfig.TxConfig)
	suite.ethSigner = ethtypes.LatestSignerForChainID(suite.App.EvmKeeper.ChainID())
	suite.denom = types.DefaultEVMDenom
}

func (suite *KeeperTestSuite) TestBaseFee() {
	testCases := []struct {
		name            string
		enableLondonHF  bool
		enableFeemarket bool
		expectBaseFee   *big.Int
	}{
		{"not enable london HF, not enable feemarket", false, false, nil},
		{"enable london HF, not enable feemarket", true, false, big.NewInt(0)},
		{"enable london HF, enable feemarket", true, true, big.NewInt(1000000000)},
		{"not enable london HF, enable feemarket", false, true, nil},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.enableFeemarket = tc.enableFeemarket
			suite.enableLondonHF = tc.enableLondonHF
			suite.SetupTest()
			suite.App.EvmKeeper.BeginBlock(suite.Ctx)
			params := suite.App.EvmKeeper.GetParams(suite.Ctx)
			ethCfg := params.ChainConfig.EthereumConfig(suite.App.EvmKeeper.ChainID())
			baseFee := suite.App.EvmKeeper.GetBaseFee(suite.Ctx, ethCfg)
			suite.Require().Equal(tc.expectBaseFee, baseFee)
		})
	}
	suite.enableFeemarket = false
	suite.enableLondonHF = true
}

func (suite *KeeperTestSuite) TestGetAccountStorage() {
	testCases := []struct {
		name     string
		malleate func() common.Address
	}{
		{
			"Only one account that's not a contract (no storage)",
			nil,
		},
		{
			"Two accounts - one contract (with storage), one wallet",
			func() common.Address {
				supply := big.NewInt(100)
				contractAddr := suite.DeployTestContract(suite.T(), suite.Address, supply, suite.enableFeemarket)
				return contractAddr
			},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			var contractAddr common.Address
			if tc.malleate != nil {
				contractAddr = tc.malleate()
			}

			var results []struct {
				addr    common.Address
				storage types.Storage
			}
			suite.App.AccountKeeper.IterateAccounts(suite.Ctx, func(account sdk.AccountI) bool {
				ethAccount, ok := account.(ethermint.EthAccountI)
				if !ok {
					// ignore non EthAccounts
					return false
				}

				addr := ethAccount.EthAddress()
				storage := suite.App.EvmKeeper.GetAccountStorage(suite.Ctx, addr)
				results = append(results, struct {
					addr    common.Address
					storage types.Storage
				}{addr, storage})
				return false
			})

			isPreinstall := func(addr common.Address) bool {
				for _, p := range types.DefaultPreinstalls {
					if strings.EqualFold(addr.Hex(), p.Address) {
						return true
					}
				}
				return false
			}

			for _, r := range results {
				if isPreinstall(r.addr) {
					// skip preinstall
					continue
				}
				if r.addr == contractAddr {
					suite.Require().NotEqual(0, len(r.storage),
						"expected account address %s to have non-zero amount of storage slots, got %d",
						r.addr.Hex(), len(r.storage),
					)
				} else {
					suite.Require().Len(r.storage, 0,
						"expected account address %s to have %d storage slots, got %d",
						r.addr.Hex(), 0, len(r.storage),
					)
				}
			}
		})
	}
}

func (suite *KeeperTestSuite) TestAddPreinstallsRejectsReservedAddresses() {
	for _, tc := range []struct {
		name string
		addr common.Address
	}{
		{"system address", ethparams.SystemAddress},
		{"default precompile", common.BytesToAddress([]byte{0x01})},
	} {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			err := suite.App.EvmKeeper.AddPreinstalls(suite.Ctx, []types.Preinstall{{
				Name:    "reserved",
				Address: tc.addr.Hex(),
				Code:    "0x6001",
			}})
			suite.Require().ErrorIs(err, types.ErrInvalidPreinstall)
		})
	}
}

func (suite *KeeperTestSuite) TestAddPreinstallsAddressPolicy() {
	refused := common.HexToAddress("0x00000000000000000000000000000000000B0b00")
	allowed := common.HexToAddress("0x00000000000000000000000000000000000A11cE")
	errRefused := errors.New("refused")
	preinstall := func(addr common.Address) types.Preinstall {
		return types.Preinstall{Name: "test", Address: addr.Hex(), Code: "0x6001"}
	}
	hasCode := func(addr common.Address) bool {
		acct := suite.App.EvmKeeper.GetAccount(suite.Ctx, addr)
		return acct != nil && acct.IsContract()
	}

	for _, tc := range []struct {
		name    string
		targets []common.Address
		expErr  error
	}{
		{"allowed", []common.Address{allowed}, nil},
		{"refused", []common.Address{refused}, errRefused},
		{"refused after allowed", []common.Address{allowed, refused}, errRefused},
	} {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			suite.App.EvmKeeper.SetPreinstallAddressPolicy(func(_ sdk.Context, addr common.Address) error {
				if addr == refused {
					return errRefused
				}
				return nil
			})

			var preinstalls []types.Preinstall
			for _, addr := range tc.targets {
				preinstalls = append(preinstalls, preinstall(addr))
			}
			err := suite.App.EvmKeeper.AddPreinstalls(suite.Ctx, preinstalls)
			if tc.expErr != nil {
				suite.Require().ErrorIs(err, tc.expErr)
			} else {
				suite.Require().NoError(err)
				suite.Require().True(hasCode(allowed))
			}
			suite.Require().False(hasCode(refused))
		})
	}

	suite.Require().Panics(func() {
		suite.App.EvmKeeper.SetPreinstallAddressPolicy(func(sdk.Context, common.Address) error { return nil })
	})
}

func (suite *KeeperTestSuite) deployHistoryContract() {
	for _, p := range types.DefaultPreinstalls {
		if common.HexToAddress(p.Address) == ethparams.HistoryStorageAddress {
			suite.Require().NoError(suite.App.EvmKeeper.AddPreinstalls(suite.Ctx, []types.Preinstall{p}))
			return
		}
	}
	suite.FailNow("EIP-2935 preinstall not found")
}

func (suite *KeeperTestSuite) TestHeaderHashLookup() {
	const height = uint64(25)
	hash := common.BytesToHash([]byte("block 25"))
	staleHash := common.BytesToHash([]byte("older block in the same slot"))
	slotOf := func(window uint64) common.Hash {
		var slot common.Hash
		slot[31] = byte(height % window)
		return slot
	}
	defaultSlot := func() common.Hash {
		return slotOf(suite.App.EvmKeeper.GetParams(suite.Ctx).EffectiveHistoryServeWindow())
	}
	block := func(h uint64) sdk.Context { return suite.Ctx.WithBlockHeight(int64(h)) }
	removeContract := func() {
		suite.Require().NoError(suite.App.EvmKeeper.DeleteAccount(suite.Ctx, ethparams.HistoryStorageAddress))
	}
	testCases := []struct {
		name            string
		malleate        func()
		expContractHash common.Hash
		expHeaderHash   common.Hash
	}{
		{
			name:          "pending until the next block starts",
			malleate:      func() { suite.App.EvmKeeper.SetHeaderHash(suite.Ctx) },
			expHeaderHash: hash,
		},
		{
			name: "pending hash wins over the stale contract slot",
			malleate: func() {
				suite.App.EvmKeeper.SetState(suite.Ctx, ethparams.HistoryStorageAddress, defaultSlot(), staleHash.Bytes())
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
			},
			expContractHash: staleHash,
			expHeaderHash:   hash,
		},
		{
			name: "moved into the history contract when the next block starts",
			malleate: func() {
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 1))
			},
			expContractHash: hash,
			expHeaderHash:   hash,
		},
		{
			name: "moved by BeginBlock before the prune when HeaderHashNum is 1",
			malleate: func() {
				params := suite.App.EvmKeeper.GetParams(suite.Ctx)
				params.HeaderHashNum = 1
				suite.Require().NoError(suite.App.EvmKeeper.SetParams(suite.Ctx, params))
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.Require().NoError(suite.App.EvmKeeper.BeginBlock(block(height + 1)))
			},
			expContractHash: hash,
			expHeaderHash:   hash,
		},
		{
			name: "moved only once",
			malleate: func() {
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 1))
				suite.App.EvmKeeper.SetState(suite.Ctx, ethparams.HistoryStorageAddress, defaultSlot(), staleHash.Bytes())
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 1))
			},
			expContractHash: staleHash,
			expHeaderHash:   staleHash,
		},
		{
			name: "not moved by a block other than the next",
			malleate: func() {
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 2))
			},
			expHeaderHash: hash,
		},
		{
			name: "moved into the slot of a custom window",
			malleate: func() {
				params := suite.App.EvmKeeper.GetParams(suite.Ctx)
				params.HistoryServeWindow = 10
				suite.Require().NoError(suite.App.EvmKeeper.SetParams(suite.Ctx, params))
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 1))
				suite.Require().Equal(hash, suite.App.EvmKeeper.GetState(suite.Ctx, ethparams.HistoryStorageAddress, slotOf(10)))
			},
			expContractHash: hash,
			expHeaderHash:   hash,
		},
		{
			name: "moved into the default slot when the window is unset",
			malleate: func() {
				params := suite.App.EvmKeeper.GetParams(suite.Ctx)
				params.HistoryServeWindow = 0
				suite.Require().NoError(suite.App.EvmKeeper.SetParams(suite.Ctx, params))
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 1))
				suite.Require().Equal(hash, suite.App.EvmKeeper.GetState(suite.Ctx, ethparams.HistoryStorageAddress, slotOf(types.DefaultHistoryServeWindow)))
			},
			expContractHash: hash,
			expHeaderHash:   hash,
		},
		{
			name: "kept in the legacy store without a history contract",
			malleate: func() {
				removeContract()
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 1))
			},
			expHeaderHash: hash,
		},
		{
			name: "moved once the history contract is deployed",
			malleate: func() {
				removeContract()
				suite.App.EvmKeeper.SetHeaderHash(suite.Ctx)
				suite.deployHistoryContract()
				suite.App.EvmKeeper.ProcessParentBlockHash(block(height + 1))
			},
			expContractHash: hash,
			expHeaderHash:   hash,
		},
		{
			name:     "not stored",
			malleate: func() {},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			suite.Ctx = suite.Ctx.WithBlockHeight(int64(height)).WithHeaderHash(hash.Bytes())
			tc.malleate()

			window := suite.App.EvmKeeper.GetParams(suite.Ctx).HistoryServeWindow
			got, found := suite.App.EvmKeeper.GetHistoryContractHash(suite.Ctx, height, window)
			suite.Require().Equal(tc.expContractHash, got)
			suite.Require().Equal(tc.expContractHash != common.Hash{}, found)
			suite.Require().Equal(tc.expHeaderHash, suite.App.EvmKeeper.GetHeaderHash(suite.Ctx, height, window))
		})
	}
}

func (suite *KeeperTestSuite) TestGetAccountOrEmpty() {
	empty := statedb.Account{
		CodeHash: types.EmptyCodeHash,
	}

	supply := big.NewInt(100)

	testCases := []struct {
		name     string
		addr     func() common.Address
		expEmpty bool
	}{
		{
			"unexisting account - get empty",
			func() common.Address {
				return common.Address{}
			},
			true,
		},
		{
			"existing contract account",
			func() common.Address {
				return suite.DeployTestContract(suite.T(), suite.Address, supply, suite.enableFeemarket)
			},
			false,
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			res := suite.App.EvmKeeper.GetAccountOrEmpty(suite.Ctx, tc.addr())
			if tc.expEmpty {
				suite.Require().Equal(empty, res)
			} else {
				suite.Require().NotEqual(empty, res)
			}
		})
	}
}

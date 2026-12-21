package keeper_test

import (
	"encoding/json"
	"math/big"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethparams "github.com/ethereum/go-ethereum/params"
	"github.com/evmos/ethermint/testutil"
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

func (suite *ABCITestSuite) TestHistoryContractHidesCurrentBlockHash() {
	suite.SetupTest()
	k := suite.App.EvmKeeper
	window := k.GetParams(suite.Ctx).EffectiveHistoryServeWindow()
	height := window + 5
	oldest := height - window
	oldHash := common.BytesToHash([]byte("oldest block"))
	curHash := common.BytesToHash([]byte("current block"))

	queryHistory := func(ctx sdk.Context, num uint64) []byte {
		input := hexutil.Bytes(common.BigToHash(new(big.Int).SetUint64(num)).Bytes())
		args, err := json.Marshal(&evmtypes.TransactionArgs{
			To:   &ethparams.HistoryStorageAddress,
			Data: &input,
		})
		suite.Require().NoError(err)
		res, err := k.EthCall(ctx, &evmtypes.EthCallRequest{
			Args:            args,
			GasCap:          25_000_000,
			ProposerAddress: ctx.BlockHeader().ProposerAddress,
		})
		suite.Require().NoError(err)
		suite.Require().Empty(res.VmError)
		return res.Ret
	}

	oldCtx := suite.Ctx.WithBlockHeight(int64(oldest)).WithHeaderHash(oldHash.Bytes())
	suite.Require().NoError(k.EndBlock(oldCtx))

	ctx := suite.Ctx.WithBlockHeight(int64(height)).WithHeaderHash(curHash.Bytes())
	suite.Require().NoError(k.BeginBlock(ctx))
	suite.Require().Equal(oldHash.Bytes(), queryHistory(ctx, oldest))

	suite.Require().NoError(k.EndBlock(ctx))
	next := ctx.WithBlockHeight(int64(height + 1))
	suite.Require().Equal(curHash.Bytes(), queryHistory(next, height))
}

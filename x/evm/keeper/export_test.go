package keeper

import (
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum/common"

	"github.com/evmos/ethermint/x/evm/types"
)

// SetQueryMaxGasLimitForTest sets the queryMaxGasLimit field for use in tests.
func (k *Keeper) SetQueryMaxGasLimitForTest(limit uint64) {
	k.queryMaxGasLimit = limit
}

// GetAccessListExcludesForTest exposes getAccessListExcludes to tests.
func (k Keeper) GetAccessListExcludesForTest(ctx sdk.Context, args types.TransactionArgs, cfg *EVMConfig) (map[common.Address]struct{}, error) {
	return k.getAccessListExcludes(ctx, args, cfg)
}

// SetTraceCapsForTest lowers the trace caps and returns a func that restores them.
func SetTraceCapsForTest(timeout time.Duration, limit int32) (restore func()) {
	prevTimeout, prevLimit := maxTraceTimeout, maxTraceLimit
	maxTraceTimeout, maxTraceLimit = timeout, limit
	return func() { maxTraceTimeout, maxTraceLimit = prevTimeout, prevLimit }
}

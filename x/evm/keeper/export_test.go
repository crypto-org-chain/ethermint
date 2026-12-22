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

// SetTraceTimeoutCapForTest sets the trace timeout cap for use in tests.
func (k *Keeper) SetTraceTimeoutCapForTest(timeout time.Duration) {
	k.traceCaps.timeout = timeout
}

// MaxTraceTimeoutForTest and MaxTraceLimitForTest expose the trace caps NewKeeper sets.
const MaxTraceTimeoutForTest, MaxTraceLimitForTest = maxTraceTimeout, maxTraceLimit

// TraceCapsForTest returns the trace timeout and StructLogger output caps.
func (k Keeper) TraceCapsForTest() (time.Duration, int32) {
	return k.traceCaps.timeout, k.traceCaps.limit
}

// SetTraceLimitCapForTest sets the StructLogger output cap for use in tests.
func (k *Keeper) SetTraceLimitCapForTest(limit int32) {
	k.traceCaps.limit = limit
}

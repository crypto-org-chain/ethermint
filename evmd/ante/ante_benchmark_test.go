package ante_test

import (
	"math/big"
	"testing"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/evmos/ethermint/ante/cache"
	"github.com/evmos/ethermint/evmd/ante"
	"github.com/evmos/ethermint/tests"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
)

func BenchmarkEthAnteHandler(b *testing.B) {
	testCases := []struct {
		name             string
		checkTx, recheck bool
	}{
		{"CheckTx", true, false},
		{"ReCheckTx", true, true},
		{"DeliverTx", false, false},
	}
	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			s := &AnteTestSuite{enableLondonHF: true}
			// The suite needs a *testing.T; a failed setup assertion ends the benchmark without a message.
			s.SetT(&testing.T{})
			s.SetupTest()

			addr, priv := tests.NewAddrKey()
			s.app.AccountKeeper.SetAccount(s.ctx, s.app.AccountKeeper.NewAccountWithAddress(s.ctx, addr.Bytes()))
			s.app.EvmKeeper.SetBalance(s.ctx, addr, *uint256.NewInt(1e19), evmtypes.DefaultEVMDenom)
			s.app.FeeMarketKeeper.SetBaseFee(s.ctx, big.NewInt(100))

			to := tests.GenerateAddress()
			msg := evmtypes.NewTx(s.app.EvmKeeper.ChainID(), 0, &to, big.NewInt(10), 100000, nil, big.NewInt(1e10), big.NewInt(1e9), nil, &ethtypes.AccessList{})
			msg.From = addr.Bytes()
			tx := s.CreateTestTx(msg, priv, 1, false)

			opts := s.handlerOptions()
			// A no-op nonce cache keeps every CheckTx on the full nonce check instead of the replacement shortcut.
			opts.AnteCache = cache.NewAnteCache(-1)
			opts.SenderCache = cache.NewSenderCache(5000)
			handler, err := ante.NewAnteHandler(opts)
			require.NoError(b, err)

			// Warm the sender cache, as the first CheckTx does before ReCheckTx and DeliverTx.
			warmCtx, _ := s.ctx.WithIsCheckTx(true).CacheContext()
			_, err = handler(warmCtx, tx, false)
			require.NoError(b, err)

			ctx := s.ctx.WithIsCheckTx(tc.checkTx).WithIsReCheckTx(tc.recheck)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cacheCtx, _ := ctx.CacheContext()
				if _, err := handler(cacheCtx, tx, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

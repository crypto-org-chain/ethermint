package interfaces_test

import (
	"math/big"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/evmos/ethermint/ante/interfaces"
	"github.com/evmos/ethermint/encoding"
	"github.com/evmos/ethermint/tests"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
)

func BenchmarkValidateEthBasic(b *testing.B) {
	const gas = uint64(21000)
	encodingConfig := encoding.MakeConfig()
	evmtypes.RegisterInterfaces(encodingConfig.InterfaceRegistry)
	params := evmtypes.DefaultParams()
	chainID := big.NewInt(9000)
	gasPrice := big.NewInt(10)
	baseFee := big.NewInt(1)
	from, priv := tests.NewAddrKey()
	to := tests.GenerateAddress()

	benchCases := []struct {
		name     string
		numMsgs  int
		calldata int
	}{
		{name: "msgs=1", numMsgs: 1},
		{name: "msgs=10", numMsgs: 10},
		{name: "msgs=1/calldata=128KiB", numMsgs: 1, calldata: 128 << 10},
	}
	for _, bc := range benchCases {
		msgs := make([]*evmtypes.MsgEthereumTx, bc.numMsgs)
		for i := range msgs {
			msgs[i] = evmtypes.NewTx(chainID, uint64(i), &to, big.NewInt(1), gas, gasPrice, nil, nil, make([]byte, bc.calldata), nil)
			msgs[i].From = from.Bytes()
			require.NoError(b, msgs[i].Sign(ethtypes.LatestSignerForChainID(chainID), tests.NewSigner(priv)))
		}

		txBytes, err := evmtypes.CanonicalTxBytes(msgs, params.EvmDenom)
		require.NoError(b, err)
		tx, err := encodingConfig.TxConfig.TxDecoder()(txBytes)
		require.NoError(b, err)
		ctx := sdk.Context{}.WithTxBytes(txBytes)

		b.Run(bc.name+"/validate", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := interfaces.ValidateEthBasic(ctx, tx, &params, baseFee); err != nil {
					b.Fatal(err)
				}
			}
		})

		// The share of validate spent on rebuilding the canonical bytes.
		b.Run(bc.name+"/canonical_bytes", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := evmtypes.CanonicalTxBytes(msgs, params.EvmDenom); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

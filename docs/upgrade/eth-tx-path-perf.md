# Eth tx path performance changes

## State machine

- Removing the per-BLOCKHASH `GetParams` read changes SDK gas wherever the EVM
  runs on a finite KV gas meter, such as a chain's own `CallEVM` from a Cosmos
  message. Ship it at an upgrade height.
- Eth txs keep the same gas used and state: the eth ante charges no KV gas.

## API changes

| Before | After |
| --- | --- |
| `EVMResult.Logs []*evmtypes.Log` | `EVMResult.Logs []*ethtypes.Log`; drop `.ToEthereum()` calls |
| `GetHashFn(ctx, headerHashNum)` | `GetHashFn(ctx, headerHashNum, window)` |
| `GetHeaderHash(ctx, height)` | `GetHeaderHash(ctx, height, window)` |
| `GetHistoryContractHash(ctx, height)` | `GetHistoryContractHash(ctx, height, window)` |
| `DeductFees(bank, ctx, acc sdk.AccountI, fees)` | `DeductFees(bank, ctx, addr sdk.AccAddress, fees)` |
| `CheckEthCanTransfer(ctx, tx, baseFee, rules, evmKeeper, evmParams)` | `CheckEthFeeCapAndValue(tx, baseFee, rules)` |

- `window` is the `HistoryServeWindow` param; zero means the default.
- `types.AccountKeeper` now requires `HasAccount`. The SDK account keeper has
  it; custom keepers and mocks must add it.
- `CheckEthFeeCapAndValue` no longer checks the sender's balance. Run it after
  `VerifyEthAccount` in the same context, which checks the balance covers the
  value plus the gas.

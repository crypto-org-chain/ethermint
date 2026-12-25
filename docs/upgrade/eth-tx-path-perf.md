# Eth tx path performance changes

## State machine

- Removing the per-BLOCKHASH `GetParams` read changes SDK gas wherever the EVM
  runs on a finite KV gas meter, such as a chain's own `CallEVM` from a Cosmos
  message. Ship it at an upgrade height.
- Eth txs keep the same gas used and state: the eth ante charges no KV gas.
- BLOCKHASH, `GetHeaderHash` and `GetHistoryContractHash` read
  `HistoryServeWindow` from the block config that BeginBlock caches, not from
  live params. A `MsgUpdateParams` that changes the window mid-block now takes
  effect from the next block, not for later txs in the same block.

## API changes

| Before | After |
| --- | --- |
| `EVMResult.Logs []*evmtypes.Log` | `EVMResult.Logs []*ethtypes.Log`; drop `.ToEthereum()` calls |
| `GetHashFn(ctx, headerHashNum)` | `GetHashFn(ctx, &params)` |
| `GetHeaderHash(ctx, height)` | `GetHeaderHash(ctx, height, &params)` |
| `GetHistoryContractHash(ctx, height)` | `GetHistoryContractHash(ctx, height, &params)` |
| `DeductFees(bank, ctx, acc sdk.AccountI, fees)` | `DeductFees(bank, ctx, addr sdk.AccAddress, fees)` |
| `CheckEthCanTransfer(ctx, tx, baseFee, rules, evmKeeper, evmParams)` | `CheckEthFeeCapAndValue(tx, baseFee, rules)` |

- `params` is the EVM `Params`, such as the block config's. All three read its
  `HistoryServeWindow` (zero means the default); `GetHashFn` also reads
  `HeaderHashNum`.
- `types.AccountKeeper` now requires `HasAccount`. The SDK account keeper has
  it; custom keepers and mocks must add it.
- `DeductTxCostsFromUserBalance` checks the sender with `HasAccount`, not
  `GetAccount`. On a metered KV gas config this charges slightly different
  gas, so a downstream ante should keep `SetupEthContext` before it.
- `CheckEthFeeCapAndValue` no longer checks the sender's balance. The ante
  handler must also run `VerifyEthAccount`, which checks the balance covers the
  value plus the gas, before it deducts fees.

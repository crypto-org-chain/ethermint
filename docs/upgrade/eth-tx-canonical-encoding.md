# Canonical encoding for Ethereum txs

## What changed

The ante handler accepts an Ethereum tx only in its canonical cosmos encoding:
the bytes that `MsgEthereumTx.BuildTx` encodes to, which
`evmtypes.CanonicalTxBytes` returns. Any other encoding is rejected, usually with
`eth tx is not canonically encoded`.

This is a consensus rule with no height gate, so the binary decides which rule
applies.

## Rolling out

- **Ship it in a coordinated upgrade.** Every node, validator or not, must switch
  binaries at the same upgrade height. Don't ship it in a patch release that
  nodes install one by one, because the two binaries can compute different app
  hashes.
- **Sync old blocks with the old binary.** The new binary applies the rule to
  blocks from before the upgrade too. To sync from genesis, run each binary up to
  its upgrade height, for example with Cosmovisor. A node that starts from a
  snapshot or state sync at or after the upgrade height needs only the new
  binary.

## Who is affected

- **JSON-RPC users** (`eth_sendRawTransaction`): no change, the node builds the
  tx with `CanonicalTxBytes`.
- **Code that builds the cosmos tx itself** (custom clients, benchmark and test
  tools): the bytes must match `CanonicalTxBytes` exactly. Build with `BuildTx`
  and the SDK tx encoder, or compare your encoder's output against
  `CanonicalTxBytes` in a test.
- **Code that matches error messages**: the per-field wrapper errors (memo,
  fee, gas limit and so on) are gone; those txs now fail with
  `eth tx is not canonically encoded`.
- **`BuildTx` callers**: it now returns an error for an invalid EVM denom.
- **`ValidateEthBasic` callers**: the context must carry the encoded tx
  (`ctx.WithTxBytes`), as baseapp sets it.

## The canonical tx

- Each message is a `MsgEthereumTx` with only `from` and `raw` set.
- The body has the messages and one `ExtensionOptionsEthereumTx` extension
  option with no value, and nothing else: no memo, timeout or other options.
- The fee is the sum of each message's gas price times gas, in the EVM denom.
  For a dynamic fee tx the gas price is the fee cap. A zero fee is an empty
  amount.
- The gas limit is the sum of each message's gas.
- There are no signer infos and no signatures.
- Fields are in proto field order, with standard protobuf encoding and no default
  values.

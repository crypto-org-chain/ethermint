// Copyright 2021 Evmos Foundation
// This file is part of Evmos' Ethermint library.
//
// The Ethermint library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The Ethermint library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the Ethermint library. If not, see https://github.com/evmos/ethermint/blob/main/LICENSE
package keeper

import (
	"context"
	"errors"
	"fmt"

	cmttypes "github.com/cometbft/cometbft/types"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	ethermint "github.com/evmos/ethermint/types"
	"github.com/evmos/ethermint/x/evm/statedb"
	"github.com/evmos/ethermint/x/evm/types"
	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// NewEVM generates a go-ethereum VM from the provided Message fields and the chain parameters
// (ChainConfig and module Params). It additionally sets the validator operator address as the
// coinbase address to make it available for the COINBASE opcode, even though there is no
// beneficiary of the coinbase transaction (since we're not mining).
//
// NOTE: the RANDOM opcode is currently not supported since it requires
// RANDAO implementation. See https://github.com/evmos/ethermint/pull/1520#pullrequestreview-1200504697
// for more information.
func (k *Keeper) NewEVM(
	ctx sdk.Context,
	msg *core.Message,
	cfg *EVMConfig,
	stateDB vm.StateDB,
) *vm.EVM {
	blockCtx := vm.BlockContext{
		CanTransfer:      core.CanTransfer,
		Transfer:         statedb.Transfer,
		GetHash:          k.GetHashFn(ctx, cfg.Params.HeaderHashNum),
		Coinbase:         cfg.CoinBase,
		GasLimit:         ethermint.BlockGasLimit(ctx),
		BlockNumber:      cfg.BlockNumber,
		Time:             cfg.BlockTime,
		Difficulty:       cfg.Difficulty,
		BaseFee:          cfg.BaseFee,
		Random:           cfg.Random,
		BlobBaseFee:      cfg.BlobBaseFee,
		CostPerStateByte: params.CostPerStateByte,
	}
	if cfg.BlockOverrides != nil {
		cfg.BlockOverrides.Apply(&blockCtx)
	}
	if cfg.Tracer == nil {
		cfg.Tracer = k.Tracer(ctx, *msg, cfg.ChainConfig)
	}
	vmConfig := k.VMConfig(ctx, cfg)
	// Start with cached default precompiles; add custom ones per-tx (they may depend on tx context).
	contracts := cfg.DefaultPrecompiles
	if len(k.customContractFns) > 0 {
		contracts = make(map[common.Address]vm.PrecompiledContract, len(cfg.DefaultPrecompiles)+len(k.customContractFns))
		for addr, c := range cfg.DefaultPrecompiles {
			contracts[addr] = c
		}
		for _, fn := range k.customContractFns {
			c := fn(ctx, cfg.Rules)
			contracts[c.Address()] = c
		}
	}
	evm := vm.NewEVM(blockCtx, stateDB, cfg.ChainConfig, vmConfig)
	evm.SetTxContext(core.NewEVMTxContext(msg))
	evm.SetPrecompiles(contracts)
	return evm
}

// GetHashFn implements vm.GetHashFunc for Ethermint. It returns hash for 3 cases:
//  1. The requested height matches current block height from the context.
//  2. The requested height is below current block height, follow EIP-2935.
//  3. The requested height is above current block height, return empty
func (k Keeper) GetHashFn(ctx sdk.Context, headerHashNum uint64) vm.GetHashFunc {
	return func(num64 uint64) common.Hash {
		h, err := ethermint.SafeInt64(num64)
		if err != nil {
			return common.Hash{}
		}
		upper, err := ethermint.SafeUint64(ctx.BlockHeight())
		if err != nil {
			return common.Hash{}
		}
		if upper == num64 {
			headerHash := ctx.HeaderHash()
			if len(headerHash) > 0 {
				return common.BytesToHash(headerHash)
			}
		}
		// Align check with https://github.com/ethereum/go-ethereum/blob/release/1.11/core/vm/instructions.go#L433
		var lower uint64
		if upper <= headerHashNum {
			lower = 0
		} else {
			lower = upper - headerHashNum
		}

		if upper > num64 {
			// The requested height is historical, query EIP-2935 contract storage
			headerHash := k.GetHeaderHash(ctx, num64)
			if headerHash.Cmp(common.Hash{}) != 0 {
				return headerHash
			} else if num64 >= lower {
				// Pre upgrade case
				// In case EIP-2935 is not supported and data cannot be found, we fetch historical info
				histInfo, err := k.stakingKeeper.GetHistoricalInfo(ctx, h)
				if err != nil {
					k.Logger(ctx).Debug("historical info not found", "height", h, "err", err.Error())
					return common.Hash{}
				}
				header, err := cmttypes.HeaderFromProto(&histInfo.Header)
				if err != nil {
					k.Logger(ctx).Error("failed to cast tendermint header from proto", "error", err)
					return common.Hash{}
				}
				return common.BytesToHash(header.Hash())
			}
		}
		return common.Hash{}
	}
}

// ApplyTransaction runs and attempts to perform a state transition with the given transaction (i.e Message), that will
// only be persisted (committed) to the underlying KVStore if the transaction does not fail.
//
// # Gas tracking
//
// Ethereum consumes gas according to the EVM opcodes instead of general reads and writes to store. Because of this, the
// state transition needs to ignore the SDK gas consumption mechanism defined by the GasKVStore and instead consume the
// amount of gas used by the VM execution. The amount of gas used is tracked by the EVM and returned in the execution
// result.
//
// Prior to the execution, the starting tx gas meter is saved and replaced with an infinite gas meter in a new context
// in order to ignore the SDK gas consumption config values (read, write, has, delete).
// After the execution, the gas used from the message execution will be added to the starting gas consumed, taking into
// consideration the amount of gas returned. Finally, the context is updated with the EVM gas consumed value prior to
// returning.
//
// For relevant discussion see: https://github.com/cosmos/cosmos-sdk/discussions/9072
func (k *Keeper) ApplyTransaction(ctx sdk.Context, msgEth *types.MsgEthereumTx) (*types.EVMResult, error) {
	ethTx := msgEth.AsTransaction()
	cfg, err := k.EVMConfig(ctx, k.eip155ChainID, ethTx.Hash())
	if err != nil {
		return nil, errorsmod.Wrap(err, "failed to load evm config")
	}

	msg, err := msgEth.AsMessage(cfg.BaseFee)
	if err != nil {
		return nil, errorsmod.Wrap(err, "failed to convert ethereum tx to message")
	}
	// Repeated from the ante handler, which custom ante chains may omit.
	if err := CheckMaxTxGas(msg.GasLimit, cfg.Rules); err != nil {
		return nil, err
	}
	// snapshot to contain the tx processing and post processing in same scope
	var commit func()
	var commitDurableAuthorization func()
	tmpCtxCommitted := false
	tmpCtx := ctx
	if k.hooks != nil {
		// Create a cache context to revert state when tx hooks fails,
		// the cache context is only committed when both tx and hooks executed successfully.
		// Didn't use `Snapshot` because the context stack has exponential complexity on certain operations,
		// thus restricted to be used only inside `ApplyMessage`.
		tmpCtx, commit = ctx.CacheContext()

		// Keep the EIP-7702 authorization effects in a separate cache so they
		// survive a later EVM/post-hook failure that discards tmpCtx. Only needed
		// for txs that actually carry authorizations.
		if len(msg.SetCodeAuthorizations) > 0 {
			var durableAuthorizationCtx sdk.Context
			durableAuthorizationCtx, commitDurableAuthorization = ctx.CacheContext()
			cfg.DurableSetCodeAuthorizationCtx = &durableAuthorizationCtx
		}
	}

	// pass true to commit the StateDB
	res, err := k.ApplyMessageWithConfig(tmpCtx, msg, cfg, true)
	if err != nil {
		return nil, errorsmod.Wrap(err, "failed to apply ethereum core message")
	}

	logs := types.LogsToEthereum(res.Logs)

	// Compute block bloom filter
	if len(logs) > 0 {
		bloom := ethtypes.Bloom{}
		for _, log := range logs {
			bloom.Add(log.Address.Bytes())
			for _, topic := range log.Topics {
				bloom.Add(topic[:])
			}
		}
		k.SetTxBloom(tmpCtx, bloom.Big())
	}

	var contractAddr common.Address
	if msg.To == nil {
		contractAddr = crypto.CreateAddress(msg.From, msg.Nonce)
	}

	receipt := &ethtypes.Receipt{
		Type:            ethTx.Type(),
		PostState:       nil, // TODO: intermediate state root
		Logs:            logs,
		TxHash:          cfg.TxConfig.TxHash,
		ContractAddress: contractAddr,
		GasUsed:         res.GasUsed,
		BlockHash:       cfg.TxConfig.BlockHash,
		BlockNumber:     cfg.BlockNumber,
	}

	if !res.Failed() {
		receipt.Status = ethtypes.ReceiptStatusSuccessful
		// Only call hooks if tx executed successfully.
		if err = k.PostTxProcessing(tmpCtx, msg, receipt); err != nil {
			// If hooks return error, revert the whole tx.
			res.VmError = types.ErrPostTxProcessing.Error()
			k.Logger(ctx).Error("tx post processing failed", "error", err)

			// If the tx failed in post processing hooks, we should clear the logs
			res.Logs = nil
		} else if commit != nil {
			// PostTxProcessing is successful, commit the tmpCtx
			commit()
			tmpCtxCommitted = true
			// Since the post-processing can alter the log, we need to update the result
			res.Logs = types.NewLogsFromEth(receipt.Logs)
		}
	}

	// Get the tracer and add OnGasChange hook for gas refund
	leftoverGas := msg.GasLimit - res.GasUsed

	// refund gas in order to match the Ethereum gas consumption instead of the default SDK one.
	if err = k.RefundGas(ctx, msg, leftoverGas, cfg.Params.EvmDenom); err != nil {
		return nil, errorsmod.Wrapf(err, "failed to refund leftover gas to sender %s", msg.From)
	}

	cfg.GetTracer().EmitGasChange(tracing.Gas{Execution: leftoverGas}, tracing.Gas{}, tracing.GasChangeTxLeftOverReturned)

	totalGasUsed, err := k.AddTransientGasUsed(ctx, res.GasUsed)
	if err != nil {
		return nil, errorsmod.Wrap(err, "failed to add transient gas used")
	}

	if commitDurableAuthorization != nil && !tmpCtxCommitted {
		commitDurableAuthorization()
	}

	// reset the gas meter for current cosmos transaction
	k.ResetGasMeterAndConsumeGas(ctx, totalGasUsed)

	return res, nil
}

// ApplyMessage calls ApplyMessageWithConfig with an empty TxConfig.
func (k *Keeper) ApplyMessage(ctx sdk.Context, msg *core.Message, tracer *tracing.Hooks, commit bool) (*types.EVMResult, error) {
	cfg, err := k.EVMConfig(ctx, k.eip155ChainID, common.Hash{})
	if err != nil {
		return nil, errorsmod.Wrap(err, "failed to load evm config")
	}

	cfg.Tracer = tracer
	result, err := k.ApplyMessageWithConfig(ctx, msg, cfg, commit)
	if err != nil {
		return nil, err
	}

	return result, nil
}

// CheckMaxTxGas enforces the EIP-7825 per-tx gas cap for Osaka. Exported so the ante
// handler can reuse it to reject oversized txs before they enter the mempool.
func CheckMaxTxGas(gasLimit uint64, rules params.Rules) error {
	if !rules.IsOsaka || gasLimit <= params.MaxTxGas {
		return nil
	}
	return errorsmod.Wrapf(core.ErrGasLimitTooHigh, "cap: %d, tx: %d", params.MaxTxGas, gasLimit)
}

// ApplyMessageWithConfig computes the new state by applying the given message against the existing state.
// If the message fails, the VM execution error with the reason will be returned to the client
// and the transaction won't be committed to the store.
//
// # Reverted state
//
// The snapshot and rollback are supported by the `statedb.StateDB`.
//
// # Different Callers
//
// It's called in three scenarios:
// 1. `ApplyTransaction`, in the transaction processing flow.
// 2. `EthCall/EthEstimateGas` grpc query handler.
// 3. Called by other native modules directly.
//
// # Prechecks and Preprocessing
//
// All relevant state transition prechecks for the MsgEthereumTx are performed on the AnteHandler,
// prior to running the transaction against the state. The prechecks run are the following:
//
// 1. the nonce of the message caller is correct
// 2. caller has enough balance to cover transaction fee(gaslimit * gasprice)
// 3. the amount of gas required is available in the block
// 4. the purchased gas is enough to cover intrinsic usage
// 5. there is no overflow when calculating intrinsic gas
// 6. caller has enough balance to cover asset transfer for **topmost** call
//
// The preprocessing steps performed by the AnteHandler are:
//
// 1. set up the initial access list (iff fork > Berlin)
//
// # Tracer parameter
//
// It should be a `vm.Tracer` object or nil, if pass `nil`, it'll create a default one based on keeper options.
//
// This is expected used in debug_trace* where AnteHandler is not executed
//
// # Commit parameter
//
// If commit is true, the `StateDB` will be committed, otherwise discarded.
//
// # debugTrace parameter
//
// The message is applied with steps to mimic AnteHandler
//  1. deduct gasLimit * gasPrice (effective gas price) through the fee collector, then refund unused
//     gas after execution — same path as CheckEthGasConsume and ApplyTransaction.
//  2. sender nonce is incremented by 1 before execution
func (k *Keeper) ApplyMessageWithConfig(
	ctx sdk.Context,
	msg *core.Message,
	cfg *EVMConfig,
	commit bool,
) (result *types.EVMResult, err error) {
	var (
		ret     []byte // return bytes from evm execution
		vmErr   error  // vm errors do not effect consensus and are therefore not assigned to err
		gasUsed uint64 // for tracing
	)

	// return error if contract creation or call are disabled through governance
	if !cfg.Params.EnableCreate && msg.To == nil {
		return nil, errorsmod.Wrap(types.ErrCreateDisabled, "failed to create new contract")
	} else if !cfg.Params.EnableCall && msg.To != nil {
		return nil, errorsmod.Wrap(types.ErrCallDisabled, "failed to call contract")
	}
	if err := validateSystemSender(msg); err != nil {
		return nil, err
	}

	stateDB := statedb.NewWithParams(ctx, k, cfg.TxConfig, cfg.Params.EvmDenom)
	var evm *vm.EVM
	if cfg.Overrides != nil {
		if err := cfg.Overrides.Apply(stateDB); err != nil {
			return nil, errorsmod.Wrap(err, "failed to apply state override")
		}
	}
	tracingStateDB := vm.StateDB(stateDB)
	if hooks := cfg.Tracer; hooks != nil {
		tracingStateDB = statedb.NewHookedState(stateDB, hooks)
	}
	evm = k.NewEVM(ctx, msg, cfg, tracingStateDB)
	defer evm.Release()
	if cfg.CancelOnCtxDone {
		if ctx.Context().Err() != nil {
			evm.Cancel()
		}
		stop := context.AfterFunc(ctx.Context(), evm.Cancel)
		defer stop()
	}
	// Allow the tracer captures the tx level events, mainly the gas consumption.
	leftoverGas := msg.GasLimit
	sender := msg.From
	tracer := cfg.GetTracer()
	// skipGasRefund is needed to tolerate a legacy-bug gas miscount during debug
	// tracing.
	skipGasRefund := false

	if tracer != nil {
		defer func() {
			if tracer.OnTxEnd != nil {
				tracer.OnTxEnd(&ethtypes.Receipt{GasUsed: gasUsed}, err)
			}
		}()

		tracer.EmitGasChange(tracing.Gas{}, tracing.Gas{Execution: msg.GasLimit}, tracing.GasChangeTxInitialBalance)

		if tracer.OnTxStart != nil {
			tracer.OnTxStart(evm.GetVMContext(), txForTracer(msg), msg.From)
		}

		if cfg.DebugTrace {
			feeAmt, err := debugTraceFeeAmount(msg, cfg.BaseFee)
			if err != nil {
				return nil, err
			}
			stateDB.SubBalance(sender, feeAmt, tracing.BalanceDecreaseGasBuy)
			if err := stateDB.Error(); err != nil {
				if !cfg.TraceReplay {
					return nil, err
				}
				// Replaying an already-included tx: tolerate a legacy-bug gas
				// miscount so the trace can continue
				k.Logger(ctx).Warn(
					"debug trace: gas computation failed, continuing trace without charging gas fee",
					"sender", sender.Hex(),
					"fee", feeAmt.String(),
					"height", ctx.BlockHeight(),
					"err", err.Error(),
				)
				stateDB.ClearError()
				skipGasRefund = true
			}
			tracingStateDB.SetNonce(sender, stateDB.GetNonce(sender)+1, tracing.NonceChangeEoACall)
		}
	}

	rules := cfg.Rules

	contractCreation := msg.To == nil
	intrinsicGas, err := k.GetEthIntrinsicGas(msg, rules)
	if err != nil {
		// should have already been checked on Ante Handler
		return nil, errorsmod.Wrap(err, "intrinsic gas failed")
	}

	// Should check again even if it is checked on Ante Handler, because eth_call don't go through Ante Handler.
	if leftoverGas < intrinsicGas {
		// eth_estimateGas will check for this exact error
		return nil, errorsmod.Wrap(core.ErrIntrinsicGas, "apply message")
	}
	leftoverGas -= intrinsicGas
	tracer.EmitGasChange(tracing.Gas{Execution: msg.GasLimit}, tracing.Gas{Execution: leftoverGas}, tracing.GasChangeTxIntrinsicGas)

	// Enforce EIP-7623 floor data gas for Prague in all execution contexts,
	// including eth_call and FinalizeBlock paths that bypass the ante handler.
	var floorDataGas uint64
	if rules.IsPrague {
		floorDataGas, err = core.FloorDataGas(rules, msg.From, msg.To, msg.Value, msg.Data, msg.AccessList)
		if err != nil {
			return nil, errorsmod.Wrap(err, "floor data gas")
		}
		if msg.GasLimit < floorDataGas {
			return nil, errorsmod.Wrapf(core.ErrFloorDataGas,
				"gas %d, minimum needed %d", msg.GasLimit, floorDataGas)
		}
	}

	// access list preparation is moved from ante handler to here, because it's needed when `ApplyMessage` is called
	// under contexts where ante handlers are not run, for example `eth_call` and `eth_estimateGas`.
	// Check whether the init code size has been exceeded.
	if contractCreation {
		if err := vm.CheckMaxInitCodeSize(&rules, uint64(len(msg.Data))); err != nil {
			return nil, err
		}
	}

	// Execute the preparatory steps for state transition which includes:
	// - prepare accessList(post-berlin)
	// - reset transient storage(eip 1153)
	stateDB.Prepare(rules, msg.From, cfg.CoinBase, msg.To, vm.ActivePrecompiles(rules), msg.AccessList)

	if contractCreation {
		oldNonce := stateDB.GetNonce(sender)
		// take over the nonce management from evm:
		// - reset sender's nonce to msg.Nonce() before calling evm.
		// nonce is preincremented in antehandler, so we need to reset it here.
		// this is to ensure the nonce is correct for the creation of the contract.
		stateDB.SetNonce(sender, msg.Nonce, tracing.NonceChangeUnspecified)
		var result vm.GasBudget
		ret, _, result, vmErr = evm.Create(sender, msg.Data, vm.NewGasBudget(leftoverGas, 0), msg.Value)
		leftoverGas = remainingGas(result)
		// evm.Create() increments nonce from msg.Nonce to (msg.Nonce + 1 + nestedCreates)
		// We need: oldNonce + nestedCreates
		afterCreateNonce := stateDB.GetNonce(sender)
		nestedCreates := afterCreateNonce - msg.Nonce - 1
		// setting nonce to the updated value is essential
		// as there may be subsequent evm call messages which doesn't increase nonce
		stateDB.SetNonce(sender, oldNonce+nestedCreates, tracing.NonceChangeUnspecified)
	} else {
		if msg.SetCodeAuthorizations != nil {
			// Track validated authorizations together with the authority recovered
			// during validation, so the durable replay below can reuse it.
			type validAuth struct {
				auth      ethtypes.SetCodeAuthorization
				authority common.Address
			}
			var validAuths []validAuth
			for _, auth := range msg.SetCodeAuthorizations {
				// Note errors are ignored, we simply skip invalid authorizations here.
				authority, err := k.applyAuthorization(&auth, stateDB)
				if err != nil {
					k.Logger(ctx).Debug("failed to apply authorization", "error", err, "authorization", auth)
					continue
				}
				validAuths = append(validAuths, validAuth{auth: auth, authority: authority})
			}

			if commit && cfg.DurableSetCodeAuthorizationCtx != nil && len(validAuths) > 0 {
				durableStateDB := statedb.NewWithParams(*cfg.DurableSetCodeAuthorizationCtx, k, cfg.TxConfig, cfg.Params.EvmDenom)
				for _, va := range validAuths {
					// Replay the already-validated effects; this cannot fail, so it
					// mirrors the main loop's skip-on-invalid behavior without ever
					// turning an EVM-level outcome into a cosmos-level tx error.
					k.applyDurableAuthorization(&va.auth, va.authority, durableStateDB)
				}
				if err := durableStateDB.Commit(); err != nil {
					return nil, errorsmod.Wrap(err, "failed to commit durable EIP-7702 authorization stateDB")
				}
			}
		}
		warmDelegationTarget(stateDB, *msg.To)
		// based on geth, nonce should be preincremented before evm call execution
		// which is already done on the antehandler
		var result vm.GasBudget
		ret, result, vmErr = evm.Call(sender, *msg.To, msg.Data, vm.NewGasBudget(leftoverGas, 0), msg.Value)
		leftoverGas = remainingGas(result)
	}

	// An aborted run stops as if it hit STOP, so its result must not be reported.
	if evm.Cancelled() { //nolint:misspell // geth API
		return nil, fmt.Errorf("%w: %w", types.ErrExecutionAborted, context.Cause(ctx.Context()))
	}

	refundQuotient := params.RefundQuotient

	// After EIP-3529: refunds are capped to gasUsed / 5
	if rules.IsLondon {
		refundQuotient = params.RefundQuotientEIP3529
	}

	// calculate gas refund
	if msg.GasLimit < leftoverGas {
		return nil, errorsmod.Wrap(types.ErrGasOverflow, "apply message")
	}
	// refund gas
	temporaryGasUsed := msg.GasLimit - leftoverGas
	peakGasUsed := temporaryGasUsed
	refund := GasToRefund(stateDB.GetRefund(), temporaryGasUsed, refundQuotient)
	leftoverGas += refund

	tracer.EmitGasChange(tracing.Gas{Execution: leftoverGas - refund}, tracing.Gas{Execution: leftoverGas}, tracing.GasChangeTxRefunds)

	// Apply EIP-7623 post-execution floor: enforce on post-refund gas used.
	// leftoverGas already includes the refund at this point, so
	// (msg.GasLimit - leftoverGas) is the post-refund gas used.
	if rules.IsPrague && msg.GasLimit-leftoverGas < floorDataGas {
		prev := leftoverGas
		leftoverGas = msg.GasLimit - floorDataGas
		peakGasUsed = max(peakGasUsed, floorDataGas)
		tracer.EmitGasChange(tracing.Gas{Execution: prev}, tracing.Gas{Execution: leftoverGas}, tracing.GasChangeTxDataFloor)
	}
	temporaryGasUsed = msg.GasLimit - leftoverGas

	// EVM execution error needs to be available for the JSON-RPC client
	var vmError string
	if vmErr != nil {
		vmError = vmErr.Error()
	}

	// calculate a minimum amount of gas to be charged to sender if GasLimit
	// is considerably higher than GasUsed to stay more aligned with Tendermint gas mechanics
	// for more info https://github.com/evmos/ethermint/issues/1085
	limit, err := ethermint.SafeInt64(msg.GasLimit)
	if err != nil {
		return nil, err
	}
	gasLimit := sdkmath.LegacyNewDec(limit)
	minGasMultiplier := cfg.FeeMarketParams.MinGasMultiplier
	if minGasMultiplier.IsNil() {
		// in case we are executing eth_call on a legacy block, returns a zero value.
		minGasMultiplier = sdkmath.LegacyZeroDec()
	}
	minimumGasUsed := gasLimit.Mul(minGasMultiplier)

	if msg.GasLimit < leftoverGas {
		return nil, errorsmod.Wrapf(types.ErrGasOverflow, "message gas limit < leftover gas (%d < %d)", msg.GasLimit, leftoverGas)
	}
	tempGasUsed, err := ethermint.SafeInt64(temporaryGasUsed)
	if err != nil {
		return nil, err
	}

	gasUsed = sdkmath.LegacyMaxDec(minimumGasUsed, sdkmath.LegacyNewDec(tempGasUsed)).TruncateInt().Uint64()
	// reset leftoverGas, to be used by the tracer
	leftoverGas = msg.GasLimit - gasUsed

	if cfg.DebugTrace && !skipGasRefund {
		if tracer != nil {
			refund := uint256.NewInt(1).Mul(
				uint256.MustFromBig(debugTraceGasPrice(msg, cfg.BaseFee)),
				uint256.NewInt(leftoverGas),
			)
			stateDB.AddBalance(sender, refund, tracing.BalanceIncreaseGasReturn)
		}
	}

	// Taken before Commit, which burns the balances these hooks report.
	emitSelfDestructHooks := func() {}
	if hooked, ok := tracingStateDB.(*statedb.HookedStateDB); ok {
		emitSelfDestructHooks = hooked.SelfDestructHooks()
	}

	// The dirty states in `StateDB` is either committed or discarded after return
	if commit {
		if err := stateDB.Commit(); err != nil {
			// A state conflict between the outer EVM and a nested native action is an
			// EVM-level failure: surface it as a VmError so the transaction is included
			// in the block with status=0 rather than rejected at the cosmos message level.
			// All other commit errors (infrastructure failures) remain cosmos-level errors.
			//
			// Note: estimateGas and eth_call do not hit this path because commit is
			// false for simulations, so they will succeed even when a real execution
			// would produce a state conflict.
			if errors.Is(err, statedb.ErrStateConflict) {
				return &types.EVMResult{
					GasUsed:              gasUsed,
					VmError:              statedb.ErrStateConflict.Error(),
					Hash:                 cfg.TxConfig.TxHash.Hex(),
					BlockHash:            ctx.HeaderHash(),
					ExecutionGasUsed:     temporaryGasUsed,
					ExecutionPeakGasUsed: peakGasUsed,
				}, nil
			}

			return nil, errorsmod.Wrap(err, "failed to commit stateDB")
		}
	}
	emitSelfDestructHooks()

	return &types.EVMResult{
		GasUsed:              gasUsed,
		VmError:              vmError,
		Ret:                  ret,
		Logs:                 types.NewLogsFromEth(stateDB.Logs()),
		Hash:                 cfg.TxConfig.TxHash.Hex(),
		BlockHash:            ctx.HeaderHash(),
		ExecutionGasUsed:     temporaryGasUsed,
		ExecutionPeakGasUsed: peakGasUsed,
	}, nil
}

// warmDelegationTarget mirrors geth's convenience warming of the tx destination's
// EIP-7702 delegation target. It must run after authorizations are applied, since
// the delegation may have been installed by this very transaction.
func warmDelegationTarget(stateDB vm.StateDB, to common.Address) {
	if addr, ok := ethtypes.ParseDelegation(stateDB.GetCode(to)); ok {
		stateDB.AddAddressToAccessList(addr)
	}
}

// txForTracer rebuilds a transaction from msg for tracing.Hooks.OnTxStart. The
// signed tx is not available here (eth_call/traceCall have none), but tracers
// read its fee fields and EIP-7702 authorizations.
func txForTracer(msg *core.Message) *ethtypes.Transaction {
	gasFeeCap, gasTipCap := msg.GasFeeCap, msg.GasTipCap
	if gasFeeCap == nil {
		gasFeeCap = msg.GasPrice
	}
	if gasTipCap == nil {
		gasTipCap = msg.GasPrice
	}
	if len(msg.SetCodeAuthorizations) > 0 && msg.To != nil {
		return ethtypes.NewTx(&ethtypes.SetCodeTx{
			Nonce:      msg.Nonce,
			GasTipCap:  orZero(gasTipCap),
			GasFeeCap:  orZero(gasFeeCap),
			Gas:        msg.GasLimit,
			To:         *msg.To,
			Value:      orZero(msg.Value),
			Data:       msg.Data,
			AccessList: msg.AccessList,
			AuthList:   msg.SetCodeAuthorizations,
		})
	}
	return ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		Nonce:      msg.Nonce,
		GasTipCap:  orZero(gasTipCap).ToBig(),
		GasFeeCap:  orZero(gasFeeCap).ToBig(),
		Gas:        msg.GasLimit,
		To:         msg.To,
		Value:      orZero(msg.Value).ToBig(),
		Data:       msg.Data,
		AccessList: msg.AccessList,
	})
}

func orZero(v *uint256.Int) *uint256.Int {
	if v == nil {
		return new(uint256.Int)
	}
	return v
}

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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	ethparams "github.com/ethereum/go-ethereum/params"

	rpctypes "github.com/evmos/ethermint/rpc/types"
	ethermint "github.com/evmos/ethermint/types"
	"github.com/evmos/ethermint/x/evm/statedb"
	"github.com/evmos/ethermint/x/evm/types"
)

var _ types.QueryServer = Keeper{}

const (
	defaultTraceTimeout       = 5 * time.Second
	maxTraceTimeout           = 30 * time.Second
	maxTraceLimit       int32 = 256 << 20 // bytes of StructLogger output
)

// traceCaps bounds the caller-chosen timeout and StructLogger output of each traced tx.
type traceCaps struct {
	timeout time.Duration
	limit   int32
}

// Account implements the Query/Account gRPC method
func (k Keeper) Account(c context.Context, req *types.QueryAccountRequest) (*types.QueryAccountResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	if err := ethermint.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}

	addr := common.HexToAddress(req.Address)

	ctx := sdk.UnwrapSDKContext(c)
	acct := k.GetAccountOrEmpty(ctx, addr)
	balance := k.GetEVMDenomBalance(ctx, addr)

	return &types.QueryAccountResponse{
		Balance:  balance.String(),
		CodeHash: common.BytesToHash(acct.CodeHash).Hex(),
		Nonce:    acct.Nonce,
	}, nil
}

func (k Keeper) CosmosAccount(c context.Context, req *types.QueryCosmosAccountRequest) (*types.QueryCosmosAccountResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	if err := ethermint.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}

	ctx := sdk.UnwrapSDKContext(c)

	ethAddr := common.HexToAddress(req.Address)
	cosmosAddr := sdk.AccAddress(ethAddr.Bytes())

	account := k.accountKeeper.GetAccount(ctx, cosmosAddr)
	res := types.QueryCosmosAccountResponse{
		CosmosAddress: cosmosAddr.String(),
	}

	if account != nil {
		res.Sequence = account.GetSequence()
		res.AccountNumber = account.GetAccountNumber()
	}

	return &res, nil
}

// ValidatorAccount implements the Query/Balance gRPC method
func (k Keeper) ValidatorAccount(c context.Context, req *types.QueryValidatorAccountRequest) (*types.QueryValidatorAccountResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	consAddr, err := sdk.ConsAddressFromBech32(req.ConsAddress)
	if err != nil {
		return nil, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}

	ctx := sdk.UnwrapSDKContext(c)

	operator, err := k.validatorOperator(ctx, consAddr)
	if err != nil {
		return nil, fmt.Errorf("validator not found for %s, %w", consAddr.String(), err)
	}
	accAddr := sdk.AccAddress(operator)
	res := types.QueryValidatorAccountResponse{
		AccountAddress: accAddr.String(),
	}

	account := k.accountKeeper.GetAccount(ctx, accAddr)
	if account != nil {
		res.Sequence = account.GetSequence()
		res.AccountNumber = account.GetAccountNumber()
	}

	return &res, nil
}

// Balance implements the Query/Balance gRPC method
func (k Keeper) Balance(c context.Context, req *types.QueryBalanceRequest) (*types.QueryBalanceResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	if err := ethermint.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument,
			types.ErrZeroAddress.Error(),
		)
	}

	ctx := sdk.UnwrapSDKContext(c)

	balanceInt := k.GetEVMDenomBalance(ctx, common.HexToAddress(req.Address))

	return &types.QueryBalanceResponse{
		Balance: balanceInt.String(),
	}, nil
}

// Storage implements the Query/Storage gRPC method
func (k Keeper) Storage(c context.Context, req *types.QueryStorageRequest) (*types.QueryStorageResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	if err := ethermint.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument,
			types.ErrZeroAddress.Error(),
		)
	}

	ctx := sdk.UnwrapSDKContext(c)

	address := common.HexToAddress(req.Address)
	key := common.HexToHash(req.Key)

	state := k.GetState(ctx, address, key)
	stateHex := state.Hex()

	return &types.QueryStorageResponse{
		Value: stateHex,
	}, nil
}

// Code implements the Query/Code gRPC method
func (k Keeper) Code(c context.Context, req *types.QueryCodeRequest) (*types.QueryCodeResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	if err := ethermint.ValidateAddress(req.Address); err != nil {
		return nil, status.Error(
			codes.InvalidArgument,
			types.ErrZeroAddress.Error(),
		)
	}

	ctx := sdk.UnwrapSDKContext(c)

	address := common.HexToAddress(req.Address)
	acct := k.GetAccount(ctx, address)
	var code []byte
	if acct != nil && acct.IsContract() {
		code = k.GetCode(ctx, common.BytesToHash(acct.CodeHash))
	}

	return &types.QueryCodeResponse{
		Code: code,
	}, nil
}

// Params implements the Query/Params gRPC method
func (k Keeper) Params(c context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(c)
	params := k.GetParams(ctx)

	return &types.QueryParamsResponse{
		Params: params,
	}, nil
}

// EthCall implements eth_call rpc api.
func (k Keeper) EthCall(c context.Context, req *types.EthCallRequest) (*types.EthCallResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx = ctx.WithProposer(GetProposerAddress(ctx, req.ProposerAddress))

	var args types.TransactionArgs
	err := json.Unmarshal(req.Args, &args)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	chainID, err := getChainID(ctx, req.ChainId)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cfg, err := k.EVMConfig(ctx, chainID, common.Hash{})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	cfg.CancelOnCtxDone = true

	var overrides rpctypes.StateOverride
	if len(req.Overrides) > 0 {
		if err := json.Unmarshal(req.Overrides, &overrides); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		cfg.Overrides = &overrides
	}

	// ApplyMessageWithConfig expect correct nonce set in msg
	nonce := k.GetNonce(ctx, args.GetFrom())
	args.Nonce = (*hexutil.Uint64)(&nonce)

	// Enforce the gas limit cap
	gasCap := req.GasCap
	if k.queryMaxGasLimit != GasNoLimit {
		if gasCap == 0 {
			gasCap = k.queryMaxGasLimit
		} else if k.queryMaxGasLimit < gasCap {
			gasCap = k.queryMaxGasLimit
		}
	}

	msg, err := args.ToMessage(gasCap, cfg.BaseFee)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// pass false to not commit StateDB
	res, err := k.ApplyMessageWithConfig(ctx, msg, cfg, false)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return res.ToEthCallResponse(), nil
}

// EstimateGas implements eth_estimateGas rpc api.
func (k Keeper) EstimateGas(c context.Context, req *types.EthCallRequest) (*types.EstimateGasResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx = ctx.WithProposer(GetProposerAddress(ctx, req.ProposerAddress))
	chainID, err := getChainID(ctx, req.ChainId)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if req.GasCap < ethparams.TxGas {
		return nil, status.Error(codes.InvalidArgument, "gas cap cannot be lower than 21,000")
	}

	var args types.TransactionArgs
	err = json.Unmarshal(req.Args, &args)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Enforce the gas limit cap
	gasCap := req.GasCap
	if k.queryMaxGasLimit != GasNoLimit {
		if gasCap == 0 {
			gasCap = k.queryMaxGasLimit
		} else if k.queryMaxGasLimit < gasCap {
			gasCap = k.queryMaxGasLimit
		}
	}

	// Binary search the gas requirement, as it may be higher than the amount used
	var (
		lo = ethparams.TxGas - 1
		hi uint64
	)

	// Determine the highest gas limit can be used during the estimation.
	if args.Gas != nil && uint64(*args.Gas) >= ethparams.TxGas {
		hi = uint64(*args.Gas)
	} else {
		// Query block gas limit
		params := ctx.ConsensusParams()
		if params.Block != nil && params.Block.MaxGas > 0 {
			hi, err = ethermint.SafeUint64(params.Block.MaxGas)
			if err != nil {
				return nil, err
			}
		} else {
			hi = req.GasCap
		}
	}

	// TODO: Recap the highest gas limit with account's available balance.

	// Recap the highest gas allowance with specified gascap.
	if gasCap != 0 && hi > gasCap {
		hi = gasCap
	} else {
		gasCap = hi
	}

	// Cap hi to MaxInt64 since gas calculations use int64 internally
	if hi > math.MaxInt64 {
		hi = math.MaxInt64
	}

	cfg, err := k.EVMConfig(ctx, chainID, common.Hash{})
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to load evm config")
	}
	cfg.CancelOnCtxDone = true

	var overrides rpctypes.StateOverride
	if len(req.Overrides) > 0 {
		if err := json.Unmarshal(req.Overrides, &overrides); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		cfg.Overrides = &overrides
	}

	// ApplyMessageWithConfig expect correct nonce set in msg
	nonce := k.GetNonce(ctx, args.GetFrom())
	args.Nonce = (*hexutil.Uint64)(&nonce)

	if cfg.Rules.IsOsaka && hi > ethparams.MaxTxGas {
		hi = ethparams.MaxTxGas
	}

	// convert the tx args to an ethereum message
	msg, err := args.ToMessage(gasCap, cfg.BaseFee)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// NOTE: the errors from the executable below should be consistent with go-ethereum,
	// so we don't wrap them with the gRPC status code

	// Create a helper to check if a gas allowance results in an executable transaction
	executable := func(gas uint64) (vmError bool, rsp *types.EVMResult, err error) {
		// update the message with the new gas value
		msg.GasLimit = gas

		// pass false to not commit StateDB
		rsp, err = k.ApplyMessageWithConfig(ctx, msg, cfg, false)
		if err != nil {
			if errors.Is(err, core.ErrIntrinsicGas) {
				return true, nil, nil // Special case, raise gas limit
			}
			return true, nil, err // Bail out
		}
		return rsp.Failed(), rsp, nil
	}

	// We first execute the transaction at the highest allowable gas limit, since if this fails we
	// can return error immediately.
	failed, result, err := executable(hi)
	if err != nil {
		return nil, err
	}
	if failed {
		if result != nil && result.VmError != vm.ErrOutOfGas.Error() {
			if result.VmError == vm.ErrExecutionReverted.Error() {
				return &types.EstimateGasResponse{
					Ret:     result.Ret,
					VmError: result.VmError,
				}, nil
			}
			return nil, errors.New(result.VmError)
		}
		// Otherwise, the specified gas cap is too low
		return nil, fmt.Errorf("gas required exceeds allowance (%d)", hi)
	}

	// For almost any transaction, the gas consumed by the unconstrained execution
	// above lower-bounds the gas limit required for it to succeed. One exception
	// is those that explicitly check gas remaining in order to execute within a
	// given limit, but we probably don't want to return the lowest possible gas
	// limit for these cases anyway.
	// Use ExecutionGasUsed (actual gas before minGasMultiplier adjustment) for accurate estimation.
	if result.ExecutionGasUsed > 0 {
		lo = result.ExecutionGasUsed - 1
	}

	// Execute the binary search and hone in on an executable gas limit
	hi, err = types.BinSearch(lo, hi, executable)
	if err != nil {
		return nil, err
	}
	return &types.EstimateGasResponse{Gas: hi}, nil
}

type traceRequest interface {
	comparable
	GetTraceConfig() *types.TraceConfig
	GetBlockNumber() int64
	GetBlockTime() time.Time
	GetBlockHash() string
	GetChainId() int64
	GetProposerAddress() sdk.ConsAddress
}

func execTrace[T traceRequest](
	c context.Context,
	req T,
	k Keeper,
	baseFee *big.Int,
	msgCb func(
		ctx sdk.Context,
		cfg *EVMConfig,
		traceConfig *types.TraceConfig,
	) (*core.Message, error),
) ([]byte, error) {
	var zero T
	if req == zero {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	if traceConfig := req.GetTraceConfig(); traceConfig != nil && traceConfig.Limit < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "output limit cannot be negative, got %d", traceConfig.Limit)
	}

	// get the context of block beginning
	contextHeight := req.GetBlockNumber()
	if contextHeight < 1 {
		// 0 is a special value in `ContextWithHeight`
		contextHeight = 1
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx = ctx.WithBlockHeight(contextHeight)
	ctx = ctx.WithBlockTime(req.GetBlockTime())
	ctx = ctx.WithHeaderHash(common.Hex2Bytes(req.GetBlockHash()))
	ctx = ctx.WithProposer(GetProposerAddress(ctx, req.GetProposerAddress()))

	chainID, err := getChainID(ctx, req.GetChainId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cfg, err := k.EVMConfig(ctx, chainID, common.Hash{})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to load evm config: %s", err.Error())
	}
	cfg.CancelOnCtxDone = true

	if baseFee != nil {
		cfg.BaseFee = baseFee
	}

	msg, err := msgCb(ctx, cfg, req.GetTraceConfig())
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	result, _, err := k.prepareTrace(ctx, cfg, msg, req.GetTraceConfig(), false)
	if err != nil {
		// error will be returned with detail status from traceTx
		return nil, err
	}

	resultData, err := json.Marshal(result)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return resultData, nil
}

// TraceTx configures a new tracer according to the provided configuration, and
// executes the given message in the provided environment. The return value will
// be tracer dependent.
func (k Keeper) TraceTx(c context.Context, req *types.QueryTraceTxRequest) (*types.QueryTraceTxResponse, error) {
	var baseFee *big.Int
	if req == nil || req.Msg == nil {
		return nil, status.Error(codes.InvalidArgument, "request and message cannot be empty")
	}
	if req.BaseFee != nil && !req.BaseFee.IsNil() {
		baseFee = req.BaseFee.BigInt()
	}
	resultData, err := execTrace(
		c,
		req,
		k,
		baseFee,
		func(ctx sdk.Context, cfg *EVMConfig, traceConfig *types.TraceConfig) (*core.Message, error) {
			// Predecessors are caller-supplied, so a looping one must not outlive the trace timeout.
			timeout, err := k.traceCaps.parseTimeout(traceConfig.GetTimeout())
			if err != nil {
				return nil, err
			}
			replayCtx, cancel := context.WithTimeout(ctx.Context(), timeout)
			defer cancel()

			// The replay runs on the parent block's state, so store the parent hash first, as geth's tracers do.
			k.ProcessParentBlockHash(ctx)
			signer := ethtypes.MakeSigner(cfg.ChainConfig, big.NewInt(ctx.BlockHeight()), uint64(ctx.BlockTime().Unix())) //#nosec G115
			// Predecessors only rebuild state, so run them untraced like geth. The hooks
			// must stay non-nil: DebugTrace charges the gas fee only when a tracer is set.
			cfg.Tracer = &tracing.Hooks{}
			cfg.DebugTrace = true
			cfg.TraceReplay = traceConfig.GetTraceReplay()
			for i, tx := range req.Predecessors {
				ethTx := tx.AsTransaction()
				msg, err := core.TransactionToMessage(ethTx, signer, cfg.BaseFee)
				if err != nil {
					k.Logger(ctx).Debug("trace: skipping predecessor, failed to convert tx to message",
						"index", i, "hash", ethTx.Hash().Hex(), "err", err.Error())
					continue
				}
				cfg.TxConfig.TxHash = ethTx.Hash()
				cfg.TxConfig.TxIndex, err = ethermint.SafeUint(i)
				if err != nil {
					k.Logger(ctx).Debug("trace: skipping predecessor, invalid tx index",
						"index", i, "hash", ethTx.Hash().Hex(), "err", err.Error())
					continue
				}
				rsp, err := k.ApplyMessageWithConfig(ctx.WithContext(replayCtx), msg, cfg, true)
				if errors.Is(err, types.ErrExecutionAborted) {
					return nil, traceAbortError(replayCtx, err)
				}
				if err != nil {
					k.Logger(ctx).Error("trace: predecessor replay failed, trace state may be incomplete",
						"index", i, "hash", ethTx.Hash().Hex(), "err", err.Error())
					continue
				}
				cfg.TxConfig.LogIndex += uint(len(rsp.Logs))
			}

			tx := req.Msg.AsTransaction()
			cfg.TxConfig.TxHash = tx.Hash()
			if len(req.Predecessors) > 0 {
				cfg.TxConfig.TxIndex++
			}

			return core.TransactionToMessage(tx, signer, cfg.BaseFee)
		},
	)
	if err != nil {
		return nil, err
	}

	return &types.QueryTraceTxResponse{
		Data: resultData,
	}, nil
}

// TraceBlock configures a new tracer according to the provided configuration, and
// executes the given message in the provided environment for all the transactions in the queried block.
// The return value will be tracer dependent.
func (k Keeper) TraceBlock(c context.Context, req *types.QueryTraceBlockRequest) (*types.QueryTraceBlockResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	if req.TraceConfig != nil && req.TraceConfig.Limit < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "output limit cannot be negative, got %d", req.TraceConfig.Limit)
	}

	// get the context of block beginning
	contextHeight := req.BlockNumber
	if contextHeight < 1 {
		// 0 is a special value in `ContextWithHeight`
		contextHeight = 1
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx = ctx.WithBlockHeight(contextHeight)
	ctx = ctx.WithBlockTime(req.BlockTime)
	ctx = ctx.WithHeaderHash(common.Hex2Bytes(req.BlockHash))
	ctx = ctx.WithProposer(GetProposerAddress(ctx, req.ProposerAddress))
	chainID, err := getChainID(ctx, req.ChainId)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// The replay runs on the parent block's state, so store the parent hash first, as geth's tracers do.
	k.ProcessParentBlockHash(ctx)

	cfg, err := k.EVMConfig(ctx, chainID, common.Hash{})
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to load evm config")
	}
	cfg.TraceReplay = req.TraceConfig.GetTraceReplay()
	cfg.CancelOnCtxDone = true
	signer := ethtypes.MakeSigner(cfg.ChainConfig, big.NewInt(ctx.BlockHeight()), uint64(ctx.BlockTime().Unix())) //#nosec G115
	txsLength := len(req.Txs)
	results := make([]*types.TxTraceResult, 0, txsLength)
	aborted := false

	for i, tx := range req.Txs {
		result := types.TxTraceResult{}
		ethTx := tx.AsTransaction()
		cfg.TxConfig.TxHash = ethTx.Hash()
		result.TxHash = ethTx.Hash()
		cfg.TxConfig.TxIndex, err = ethermint.SafeUint(i)
		if err != nil {
			return nil, err
		}
		// An aborted tx is not committed, so later txs would run on the wrong state.
		if aborted {
			result.Error = status.Error(codes.Aborted, "skipped: an earlier transaction trace was aborted").Error()
			results = append(results, &result)
			continue
		}
		msg, err := core.TransactionToMessage(ethTx, signer, cfg.BaseFee)
		if err != nil {
			result.Error = status.Error(codes.Internal, err.Error()).Error()
		} else {
			traceResult, logIndex, err := k.prepareTrace(ctx, cfg, msg, req.TraceConfig, true)
			if err != nil {
				result.Error = err.Error()
				aborted = status.Code(err) == codes.DeadlineExceeded || c.Err() != nil
			} else {
				cfg.TxConfig.LogIndex = logIndex
				result.Result = traceResult
			}
		}
		results = append(results, &result)
	}

	resultData, err := json.Marshal(results)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryTraceBlockResponse{
		Data: resultData,
	}, nil
}

// TraceCall configures a new tracer according to the provided configuration, and
// executes the given call in the provided environment. The return value will
// be tracer dependent.
func (k Keeper) TraceCall(c context.Context, req *types.QueryTraceCallRequest) (*types.QueryTraceCallResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request cannot be empty")
	}
	resultData, err := execTrace(
		c,
		req,
		k,
		nil,
		func(ctx sdk.Context, cfg *EVMConfig, _ *types.TraceConfig) (*core.Message, error) {
			var args types.TransactionArgs
			err := json.Unmarshal(req.Args, &args)
			if err != nil {
				return nil, err
			}

			// ApplyMessageWithConfig expect correct nonce set in msg
			nonce := k.GetNonce(ctx, args.GetFrom())
			args.Nonce = (*hexutil.Uint64)(&nonce)

			// Enforce the gas limit cap
			gasCap := req.GasCap
			if k.queryMaxGasLimit != GasNoLimit {
				if gasCap == 0 {
					gasCap = k.queryMaxGasLimit
				} else if k.queryMaxGasLimit < gasCap {
					gasCap = k.queryMaxGasLimit
				}
			}

			msg, err := args.ToMessage(gasCap, cfg.BaseFee)
			if err != nil {
				return nil, err
			}
			return msg, nil
		},
	)
	if err != nil {
		return nil, err
	}

	return &types.QueryTraceCallResponse{
		Data: resultData,
	}, nil
}

func newTacer(
	logConfig *logger.Config,
	chainConfig *ethparams.ChainConfig,
	txConfig statedb.TxConfig,
	traceConfig *types.TraceConfig,
) (*tracers.Tracer, error) {
	sLogger := logger.NewStructLogger(logConfig)
	tracer := &tracers.Tracer{
		Hooks:     sLogger.Hooks(),
		GetResult: sLogger.GetResult,
		Stop:      sLogger.Stop,
	}

	if traceConfig != nil && traceConfig.Tracer != "" {
		txIndex, err := ethermint.SafeInt(txConfig.TxIndex)
		if err != nil {
			return nil, err
		}
		tCtx := &tracers.Context{
			BlockHash: txConfig.BlockHash,
			TxIndex:   txIndex,
			TxHash:    txConfig.TxHash,
		}
		var cfg json.RawMessage
		if traceConfig.TracerJsonConfig != "" {
			cfg = json.RawMessage(traceConfig.TracerJsonConfig)
		}
		tracer, err := tracers.DefaultDirectory.New(traceConfig.Tracer, tCtx, cfg, chainConfig)
		if err != nil {
			return nil, err
		}
		return tracer, nil
	}
	return tracer, nil
}

// prepareTrace prepare trace on one Ethereum message, it returns a tuple: (traceResult, nextLogIndex, error).
func (k *Keeper) prepareTrace(
	ctx sdk.Context,
	cfg *EVMConfig,
	msg *core.Message,
	traceConfig *types.TraceConfig,
	commitMessage bool,
) (*interface{}, uint, error) {
	txConfig := cfg.TxConfig
	// Assemble the structured logger or the JavaScript tracer
	var (
		tracer    *tracers.Tracer
		overrides *ethparams.ChainConfig
		err       error
	)

	if traceConfig == nil {
		traceConfig = &types.TraceConfig{}
	}

	if traceConfig.Overrides != nil {
		overrides = traceConfig.Overrides.EthereumConfig(cfg.ChainConfig.ChainID)
	}

	logConfig := logger.Config{
		EnableMemory:     traceConfig.EnableMemory,
		DisableStorage:   traceConfig.DisableStorage,
		DisableStack:     traceConfig.DisableStack,
		EnableReturnData: traceConfig.EnableReturnData,
		Limit:            k.traceCaps.outputLimit(traceConfig.Limit),
		Overrides:        overrides,
	}

	timeout, err := k.traceCaps.parseTimeout(traceConfig.Timeout)
	if err != nil {
		return nil, 0, err
	}

	tracer, err = newTacer(&logConfig, cfg.ChainConfig, txConfig, traceConfig)
	if err != nil {
		return nil, 0, status.Error(codes.Internal, err.Error())
	}

	// Handle timeouts and RPC cancellations
	deadlineCtx, cancel := context.WithTimeout(ctx.Context(), timeout)
	defer cancel()

	go func() {
		<-deadlineCtx.Done()
		if errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
			tracer.Stop(errors.New("execution timeout"))
		}
	}()

	if traceConfig.StateOverrides != nil {
		var stateOverrides rpctypes.StateOverride
		if err := json.Unmarshal(traceConfig.StateOverrides, &stateOverrides); err != nil {
			return nil, 0, status.Error(codes.InvalidArgument, err.Error())
		}

		cfg.Overrides = &stateOverrides
	}

	if traceConfig.BlockOverrides != nil {
		var blockOverrides rpctypes.BlockOverrides
		if err := json.Unmarshal(traceConfig.BlockOverrides, &blockOverrides); err != nil {
			return nil, 0, status.Error(codes.InvalidArgument, err.Error())
		}

		cfg.BlockOverrides = &blockOverrides
	}

	cfg.Tracer = tracer.Hooks
	cfg.DebugTrace = true
	res, err := k.ApplyMessageWithConfig(ctx.WithContext(deadlineCtx), msg, cfg, commitMessage)
	if err != nil {
		return nil, 0, traceAbortError(deadlineCtx, err)
	}

	var result interface{}
	result, err = tracer.GetResult()
	if err != nil {
		return nil, 0, status.Error(codes.Internal, err.Error())
	}

	return &result, txConfig.LogIndex + uint(len(res.Logs)), nil
}

// traceAbortError reports a run aborted by deadlineCtx's timeout as DeadlineExceeded, and any other error as Internal.
func traceAbortError(deadlineCtx context.Context, err error) error {
	if errors.Is(err, types.ErrExecutionAborted) && errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, "execution timeout")
	}
	return status.Error(codes.Internal, err.Error())
}

func (c traceCaps) parseTimeout(requested string) (time.Duration, error) {
	if requested == "" {
		return defaultTraceTimeout, nil
	}
	timeout, err := time.ParseDuration(requested)
	if err != nil {
		return 0, status.Errorf(codes.InvalidArgument, "timeout value: %s", err.Error())
	}
	return min(timeout, c.timeout), nil
}

// outputLimit caps 0 too, which the struct logger reads as unlimited.
func (c traceCaps) outputLimit(requested int32) int {
	if requested <= 0 || requested > c.limit {
		return int(c.limit)
	}
	return int(requested)
}

// BaseFee implements the Query/BaseFee gRPC method
func (k Keeper) BaseFee(c context.Context, _ *types.QueryBaseFeeRequest) (*types.QueryBaseFeeResponse, error) {
	ctx := sdk.UnwrapSDKContext(c)

	params := k.GetParams(ctx)
	ethCfg := params.ChainConfig.EthereumConfig(k.eip155ChainID)
	baseFee := k.GetBaseFee(ctx, ethCfg)

	res := &types.QueryBaseFeeResponse{}
	if baseFee != nil {
		aux := sdkmath.NewIntFromBigInt(baseFee)
		res.BaseFee = &aux
	}

	return res, nil
}

// SimulateV1 implements the eth_simulateV1 gRPC method.
func (k Keeper) SimulateV1(c context.Context, req *types.SimulateV1Request) (*types.SimulateV1Response, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx = ctx.WithProposer(GetProposerAddress(ctx, req.ProposerAddress))

	var payload rpctypes.SimulateV1Args
	if err := json.Unmarshal(req.Args, &payload); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if payload.BaseHeader == nil {
		return nil, status.Error(codes.InvalidArgument, "missing base header")
	}

	if len(payload.Opts.BlockStateCalls) == 0 {
		return nil, status.Error(codes.InvalidArgument, "blockStateCalls must not be empty")
	}
	if len(payload.Opts.BlockStateCalls) > rpctypes.MaxSimulateBlocks {
		return nil, status.Error(codes.InvalidArgument, "too many blocks in blockStateCalls")
	}

	chainID, err := getChainID(ctx, req.ChainId)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	blockCfg, err := k.EVMBlockConfig(ctx, chainID)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Enforce the gas limit cap
	gasCap := req.GasCap
	if k.queryMaxGasLimit != GasNoLimit {
		if gasCap == 0 {
			gasCap = k.queryMaxGasLimit
		} else if k.queryMaxGasLimit < gasCap {
			gasCap = k.queryMaxGasLimit
		}
	}

	baseHeader := ethtypes.CopyHeader(payload.BaseHeader)
	if baseHeader.GasLimit == 0 {
		baseHeader.GasLimit = gasCap
	}

	txConfig := statedb.NewEmptyTxConfig(common.BytesToHash(ctx.HeaderHash()))
	stateDB := statedb.NewWithParams(ctx, &k, txConfig, blockCfg.Params.EvmDenom)

	sim := &Simulator{
		keeper:         &k,
		state:          stateDB,
		base:           baseHeader,
		chainConfig:    blockCfg.ChainConfig,
		budget:         rpctypes.NewGasBudget(gasCap),
		traceTransfers: payload.Opts.TraceTransfers,
		validate:       payload.Opts.Validation,
		fullTx:         payload.Opts.ReturnFullTransactions,
	}

	results, err := sim.Execute(ctx, payload.Opts.BlockStateCalls)
	if err != nil {
		// Return the error via dedicated fields so the caller doesn't need to
		// re-parse the result bytes to distinguish success from failure.
		errCode := rpctypes.ErrCodeInternalError
		if e, ok := err.(interface{ ErrorCode() int }); ok {
			errCode = e.ErrorCode()
		}
		return &types.SimulateV1Response{
			ErrorMessage: err.Error(),
			ErrorCode:    int32(errCode), //nolint:gosec // G115: error codes are small constants, overflow not possible
		}, nil
	}

	resultData, err := json.Marshal(results)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.SimulateV1Response{
		Result: resultData,
	}, nil
}

// getChainID parse chainID from current context if not provided
func getChainID(ctx sdk.Context, chainID int64) (*big.Int, error) {
	if chainID == 0 {
		return ethermint.ParseChainID(ctx.ChainID())
	}
	return big.NewInt(chainID), nil
}

func (k Keeper) CreateAccessList(c context.Context, request *types.EthCallRequest) (*types.CreateAccessListResponse, error) {
	if request == nil {
		return nil, status.Error(codes.InvalidArgument, "empty request")
	}

	ctx := sdk.UnwrapSDKContext(c)
	ctx = ctx.WithProposer(GetProposerAddress(ctx, request.ProposerAddress))

	var args types.TransactionArgs
	err := json.Unmarshal(request.Args, &args)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	chainID, err := getChainID(ctx, request.ChainId)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cfg, err := k.EVMConfig(ctx, chainID, common.Hash{})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	cfg.CancelOnCtxDone = true
	var overrides rpctypes.StateOverride
	if len(request.Overrides) > 0 {
		if err := json.Unmarshal(request.Overrides, &overrides); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		cfg.Overrides = &overrides
	}
	// ApplyMessageWithConfig expect correct nonce set in msg
	if args.Nonce == nil {
		nonce := hexutil.Uint64(k.GetNonce(ctx, args.GetFrom()))
		args.Nonce = &nonce
	}
	// Enforce the gas limit cap
	gasCap := request.GasCap
	if k.queryMaxGasLimit != GasNoLimit {
		if gasCap == 0 {
			gasCap = k.queryMaxGasLimit
		} else if k.queryMaxGasLimit < gasCap {
			gasCap = k.queryMaxGasLimit
		}
	}

	addressesToExclude, err := k.getAccessListExcludes(ctx, args, cfg)
	if err != nil {
		k.Logger(ctx).Error("failed to get access list excludes", "error", err)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// Create an initial tracer
	prevTracer := logger.NewAccessListTracer(nil, addressesToExclude)
	if args.AccessList != nil {
		prevTracer = logger.NewAccessListTracer(*args.AccessList, addressesToExclude)
	}
	// iteratively expand the access list (max allowed interation 10 for safety)
	for i := 0; i < 10; i++ {
		// Retrieve the current access list to expand
		accessList := prevTracer.AccessList()
		args.AccessList = &accessList
		msg, err := args.ToMessage(gasCap, cfg.BaseFee)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		// Apply the transaction with the access list tracer
		newTracer := logger.NewAccessListTracer(accessList, addressesToExclude)
		cfg.Tracer = newTracer.Hooks()
		res, err := k.ApplyMessageWithConfig(ctx, msg, cfg, false)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}

		// Check if access list has converged (no new addresses/slots accessed)
		if newTracer.Equal(prevTracer) {
			k.Logger(ctx).Info("access list converged", "accessList", accessList)
			result := types.AccessListResult{
				AccessList: accessList,
				GasUsed:    hexutil.Uint64(res.GasUsed),
				Error:      res.VmError,
			}
			bz, err := json.Marshal(&result)
			return &types.CreateAccessListResponse{
				Data: bz,
			}, err
		}
		prevTracer = newTracer
	}
	return nil, status.Error(codes.Internal, "access list did not converge")
}

// getAccessListExcludes returns the addresses to exclude from the access list.
// This includes the sender account, the target account (or the created contract), precompiles,
// and any addresses in the authorization list.
func (k Keeper) getAccessListExcludes(ctx sdk.Context, args types.TransactionArgs, cfg *EVMConfig) (map[common.Address]struct{}, error) {
	// exclude sender and precompiles
	addressesToExclude := make(map[common.Address]struct{})
	addressesToExclude[args.GetFrom()] = struct{}{}
	if args.To != nil {
		addressesToExclude[*args.To] = struct{}{}
	} else if args.Nonce != nil {
		addressesToExclude[crypto.CreateAddress(args.GetFrom(), uint64(*args.Nonce))] = struct{}{}
	}

	rules := cfg.Rules
	precompiles := vm.ActivePrecompiles(rules)
	for _, addr := range precompiles {
		addressesToExclude[addr] = struct{}{}
	}

	if len(args.AuthorizationList) > 0 {
		if args.Gas == nil {
			return nil, errors.New("gas must be set when using authorization list")
		}
		maxAuthorizations := uint64(*args.Gas) / ethparams.CallNewAccountGas
		if uint64(len(args.AuthorizationList)) > maxAuthorizations {
			k.Logger(ctx).Error("insufficient gas to process all authorizations", "maxAuthorizations", maxAuthorizations)
			return nil, errors.New("insufficient gas to process all authorizations")
		}
	}

	for _, auth := range args.AuthorizationList {
		// validate authorization (duplicating stateTransition.validateAuthorization() logic from geth: https://github.com/ethereum/go-ethereum/blob/bf8f63dcd27e178bd373bfe41ea718efee2851dd/core/state_transition.go#L575)
		nonceOverflow := auth.Nonce+1 < auth.Nonce
		invalidChainID := !auth.ChainID.IsZero() && auth.ChainID.CmpBig(cfg.ChainConfig.ChainID) != 0
		if nonceOverflow || invalidChainID {
			k.Logger(ctx).Error("invalid authorization", "auth", auth)
			continue
		}
		if authority, err := auth.Authority(); err == nil {
			addressesToExclude[authority] = struct{}{}
		}
	}

	k.Logger(ctx).Debug("access list excludes created", "addressesToExclude", addressesToExclude)
	return addressesToExclude, nil
}

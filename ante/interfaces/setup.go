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
package interfaces

import (
	"bytes"
	"errors"
	"math/big"

	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
)

// SetupEthContext is adapted from SetUpContextDecorator from cosmos-sdk, it ignores gas consumption
// by setting the gas meter to infinite
func SetupEthContext(ctx sdk.Context) (newCtx sdk.Context, err error) {
	// We need to setup an empty gas config so that the gas is consistent with Ethereum.
	newCtx = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()).
		WithKVGasConfig(storetypes.GasConfig{}).
		WithTransientKVGasConfig(storetypes.GasConfig{})

	return newCtx, nil
}

// ValidateEthBasic handles basic validation of tx. ctx must carry its encoded bytes, as baseapp sets them.
func ValidateEthBasic(ctx sdk.Context, tx sdk.Tx, evmParams *evmtypes.Params, baseFee *big.Int) error {
	// no need to validate basic on recheck tx, call next antehandler
	if ctx.IsReCheckTx() {
		return nil
	}

	msgs := tx.GetMsgs()
	if msgs == nil {
		return errorsmod.Wrap(errortypes.ErrUnknownRequest, "invalid transaction. Transaction without messages")
	}

	if t, ok := tx.(sdk.HasValidateBasic); ok {
		err := t.ValidateBasic()
		// ErrNoSignatures is fine with eth tx
		if err != nil && !errors.Is(err, errortypes.ErrNoSignatures) {
			return errorsmod.Wrap(err, "tx basic validation failed")
		}
	}

	enableCreate := evmParams.GetEnableCreate()
	enableCall := evmParams.GetEnableCall()
	allowUnprotectedTxs := evmParams.GetAllowUnprotectedTxs()

	ethMsgs := make([]*evmtypes.MsgEthereumTx, 0, len(msgs))
	for _, msg := range msgs {
		msgEthTx, ok := msg.(*evmtypes.MsgEthereumTx)
		if !ok {
			return errorsmod.Wrapf(errortypes.ErrUnknownRequest, "invalid message type %T, expected %T", msg, (*evmtypes.MsgEthereumTx)(nil))
		}
		ethMsgs = append(ethMsgs, msgEthTx)

		tx := msgEthTx.AsTransaction()
		// return error if contract creation or call are disabled through governance
		if !enableCreate && tx.To() == nil {
			return errorsmod.Wrap(evmtypes.ErrCreateDisabled, "failed to create new contract")
		} else if !enableCall && tx.To() != nil {
			return errorsmod.Wrap(evmtypes.ErrCallDisabled, "failed to call contract")
		}

		if baseFee == nil && tx.Type() == ethtypes.DynamicFeeTxType {
			return errorsmod.Wrap(ethtypes.ErrTxTypeNotSupported, "dynamic fee tx not supported")
		}

		if !allowUnprotectedTxs && !tx.Protected() {
			return errorsmod.Wrapf(
				errortypes.ErrNotSupported,
				"rejected unprotected Ethereum transaction. Please EIP155 sign your transaction to protect it against replay-attacks")
		}

		// Check that EIP-7702 authorization list signatures are well formed.
		if tx.SetCodeAuthorizations() != nil {
			if tx.To() == nil {
				return errorsmod.Wrapf(errortypes.ErrInvalidRequest, "EIP-7702 set code transaction cannot be contract creation (sender %v)", msgEthTx.From)
			}
			if len(tx.SetCodeAuthorizations()) == 0 {
				return errorsmod.Wrapf(errortypes.ErrInvalidRequest, "EIP-7702 authorization list cannot be empty (sender %v)", msgEthTx.From)
			}
		}
	}

	// The tx bytes must be the encoding derived from the eth msgs. Empty tx bytes never match.
	canonical, err := evmtypes.CanonicalTxBytes(ethMsgs, evmParams.GetEvmDenom())
	if err != nil {
		return errorsmod.Wrap(errortypes.ErrInvalidRequest, err.Error())
	}
	if !bytes.Equal(ctx.TxBytes(), canonical) {
		return errorsmod.Wrap(errortypes.ErrInvalidRequest, "eth tx is not canonically encoded, encode the tx built by MsgEthereumTx.BuildTx")
	}

	return nil
}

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
package server

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/cometbft/cometbft/libs/service"
	rpcclient "github.com/cometbft/cometbft/rpc/client"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cometbft/cometbft/types"

	ethermint "github.com/evmos/ethermint/types"
)

const (
	ServiceName = "EVMIndexerService"

	NewBlockWaitTimeout = 60 * time.Second

	// https://github.com/cometbft/cometbft/blob/v0.37.4/rpc/core/env.go#L193
	NotFoundErr          = "is not available"
	ErrorBackoffDuration = 1 * time.Second

	unsubscribeTimeout = 5 * time.Second
)

// EVMIndexerService indexes transactions for json-rpc service.
type EVMIndexerService struct {
	service.BaseService

	txIdxr   ethermint.EVMTxIndexer
	client   rpcclient.Client
	allowGap bool
	// errorBackoff is ErrorBackoffDuration, overridable so tests can tell an interruptible backoff from a sleep.
	errorBackoff time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// NewEVMIndexerService returns a new service instance.
func NewEVMIndexerService(
	txIdxr ethermint.EVMTxIndexer,
	client rpcclient.Client,
	allowGap bool,
) *EVMIndexerService {
	ctx, cancel := context.WithCancel(context.Background())
	is := &EVMIndexerService{
		txIdxr:       txIdxr,
		client:       client,
		allowGap:     allowGap,
		errorBackoff: ErrorBackoffDuration,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
	}
	is.BaseService = *service.NewBaseService(nil, ServiceName, is)
	return is
}

// OnStart implements service.Service by subscribing for new blocks and
// indexing them in the background until the service is stopped.
func (eis *EVMIndexerService) OnStart() error {
	status, err := eis.client.Status(eis.ctx)
	if err != nil {
		return err
	}
	latestBlock := status.SyncInfo.LatestBlockHeight

	lastBlock, err := eis.txIdxr.LastIndexedBlock()
	if err != nil {
		return err
	}
	if lastBlock == -1 {
		lastBlock = latestBlock
	} else if lastBlock < status.SyncInfo.EarliestBlockHeight {
		if !eis.allowGap {
			panic("Block gap detected, please recover the missing data")
		}
		// to avoid infinite failed to fetch block error when lastBlock is smaller than earliest
		lastBlock = status.SyncInfo.EarliestBlockHeight
	}
	// to avoid height must be greater than 0 error
	if lastBlock <= 0 {
		lastBlock = 1
	}

	// Unbuffered, so the subscription is never canceled for not pulling messages fast
	// enough; in exchange it must be drained until unsubscribed, or it blocks the event bus.
	blockHeadersChan, err := eis.client.Subscribe(
		eis.ctx,
		ServiceName,
		types.QueryForEvent(types.EventNewBlockHeader).String(),
		0,
	)
	if err != nil {
		return err
	}

	go eis.run(blockHeadersChan, latestBlock, lastBlock)
	return nil
}

// OnStop implements service.Service. Use Wait to block until indexing has stopped.
func (eis *EVMIndexerService) OnStop() {
	// Unsubscribe while the header reader still drains the subscription.
	ctx, cancel := context.WithTimeout(context.Background(), unsubscribeTimeout)
	defer cancel()
	if err := eis.client.UnsubscribeAll(ctx, ServiceName); err != nil {
		eis.Logger.Error("failed to unsubscribe from new block headers", "err", err)
	}
	eis.cancel()
}

// Wait blocks until the service has stopped and no longer writes to the indexer; call it only after Start succeeded.
func (eis *EVMIndexerService) Wait() {
	<-eis.done
}

func (eis *EVMIndexerService) run(headers <-chan ctypes.ResultEvent, latestBlock, lastBlock int64) {
	defer close(eis.done)

	// Holds only the newest height, so the header reader never waits on the indexer.
	newHeights := make(chan int64, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { eis.forwardHeights(headers, newHeights) })

	for {
		select {
		case h := <-newHeights:
			latestBlock = max(latestBlock, h)
		default:
		}
		if latestBlock <= lastBlock {
			// nothing to index. wait for signal of new block
			select {
			case <-eis.ctx.Done():
				return
			case h := <-newHeights:
				latestBlock = max(latestBlock, h)
			case <-time.After(NewBlockWaitTimeout):
			}
			continue
		}
		var (
			err         error
			block       *ctypes.ResultBlock
			blockResult *ctypes.ResultBlockResults
		)
		for i := lastBlock + 1; i <= latestBlock; i++ {
			if eis.ctx.Err() != nil {
				return
			}
			block, err = eis.client.Block(eis.ctx, &i)
			if err != nil {
				if eis.allowGap && strings.Contains(err.Error(), NotFoundErr) {
					continue
				}
				eis.Logger.Error("failed to fetch block", "height", i, "err", err)
				break
			}
			blockResult, err = eis.client.BlockResults(eis.ctx, &i)
			if err != nil {
				if eis.allowGap && strings.Contains(err.Error(), NotFoundErr) {
					continue
				}
				eis.Logger.Error("failed to fetch block result", "height", i, "err", err)
				break
			}
			if err := eis.txIdxr.IndexBlock(block.Block, blockResult.TxsResults); err != nil {
				eis.Logger.Error("failed to index block", "height", i, "err", err)
			}
			lastBlock = blockResult.Height
		}
		if err != nil {
			select {
			case <-eis.ctx.Done():
				return
			case <-time.After(eis.errorBackoff):
			}
		}
	}
}

func (eis *EVMIndexerService) forwardHeights(headers <-chan ctypes.ResultEvent, newHeights chan int64) {
	for {
		select {
		case <-eis.ctx.Done():
			return
		case msg := <-headers:
			header, ok := msg.Data.(types.EventDataNewBlockHeader)
			if !ok {
				continue
			}
			// The only sender, so after dropping a stale height the send cannot block.
			select {
			case <-newHeights:
			default:
			}
			newHeights <- header.Header.Height
		}
	}
}

package server

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	rpcclient "github.com/cometbft/cometbft/rpc/client"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	tmtypes "github.com/cometbft/cometbft/types"
	"github.com/stretchr/testify/suite"

	ethermint "github.com/evmos/ethermint/types"
)

type fakeIndexerClient struct {
	rpcclient.Client
	headers      chan ctypes.ResultEvent
	blockErr     error
	unsubscribed atomic.Bool
}

func (c *fakeIndexerClient) Status(context.Context) (*ctypes.ResultStatus, error) {
	return &ctypes.ResultStatus{SyncInfo: ctypes.SyncInfo{LatestBlockHeight: 1}}, nil
}

func (c *fakeIndexerClient) Subscribe(context.Context, string, string, ...int) (<-chan ctypes.ResultEvent, error) {
	return c.headers, nil
}

func (c *fakeIndexerClient) UnsubscribeAll(context.Context, string) error {
	c.unsubscribed.Store(true)
	return nil
}

func (c *fakeIndexerClient) Block(_ context.Context, h *int64) (*ctypes.ResultBlock, error) {
	if c.blockErr != nil {
		return nil, c.blockErr
	}
	return &ctypes.ResultBlock{Block: &tmtypes.Block{Header: tmtypes.Header{Height: *h}}}, nil
}

func (c *fakeIndexerClient) BlockResults(_ context.Context, h *int64) (*ctypes.ResultBlockResults, error) {
	return &ctypes.ResultBlockResults{Height: *h}, nil
}

type recordingIndexer struct {
	ethermint.EVMTxIndexer
	mu      sync.Mutex
	heights []int64
}

func (i *recordingIndexer) LastIndexedBlock() (int64, error) { return 1, nil }

func (i *recordingIndexer) IndexBlock(b *tmtypes.Block, _ []*abci.ExecTxResult) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.heights = append(i.heights, b.Height)
	return nil
}

func (i *recordingIndexer) indexed() []int64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return slices.Clone(i.heights)
}

type IndexerServiceTestSuite struct {
	suite.Suite
}

func TestIndexerServiceTestSuite(t *testing.T) {
	suite.Run(t, new(IndexerServiceTestSuite))
}

func (s *IndexerServiceTestSuite) TestIndexAndStop() {
	const lastHeight = 50
	testCases := []struct {
		name        string
		blockErr    error
		wantIndexed []int64
	}{
		{"indexes every announced block", nil, heightRange(2, lastHeight)},
		{"stops during fetch error backoff", errors.New("boom"), nil},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			client := &fakeIndexerClient{headers: make(chan ctypes.ResultEvent), blockErr: tc.blockErr}
			idx := &recordingIndexer{}
			svc := NewEVMIndexerService(idx, client, false)
			s.Require().NoError(svc.Start())

			for h := int64(2); h <= lastHeight; h++ {
				client.headers <- ctypes.ResultEvent{Data: tmtypes.EventDataNewBlockHeader{Header: tmtypes.Header{Height: h}}}
			}
			if tc.wantIndexed != nil {
				s.Require().Eventually(func() bool { return len(idx.indexed()) == len(tc.wantIndexed) },
					5*time.Second, 10*time.Millisecond)
			}

			s.Require().NoError(svc.Stop())
			stopped := make(chan struct{})
			go func() {
				svc.Wait()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				s.FailNow("indexer service did not stop")
			}
			s.Require().True(client.unsubscribed.Load())
			s.Require().Equal(tc.wantIndexed, idx.indexed())
		})
	}
}

func heightRange(from, to int64) []int64 {
	heights := make([]int64, 0, to-from+1)
	for h := from; h <= to; h++ {
		heights = append(heights, h)
	}
	return heights
}

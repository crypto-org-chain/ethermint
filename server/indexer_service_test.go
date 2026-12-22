package server

import (
	"context"
	"errors"
	"slices"
	"sync"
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
	headers        chan ctypes.ResultEvent
	statusErr      error
	subscribeErr   error
	blockErr       error
	unsubscribed   bool
	unsubscribeErr error
}

func (c *fakeIndexerClient) Status(context.Context) (*ctypes.ResultStatus, error) {
	if c.statusErr != nil {
		return nil, c.statusErr
	}
	return &ctypes.ResultStatus{SyncInfo: ctypes.SyncInfo{LatestBlockHeight: 1}}, nil
}

func (c *fakeIndexerClient) Subscribe(context.Context, string, string, ...int) (<-chan ctypes.ResultEvent, error) {
	return c.headers, c.subscribeErr
}

// Like the CometBFT event bus, a header published before the unsubscribe blocks it until someone reads it.
func (c *fakeIndexerClient) UnsubscribeAll(ctx context.Context, _ string) error {
	c.unsubscribed = true
	select {
	case c.headers <- newHeader(1):
	case <-ctx.Done():
		c.unsubscribeErr = ctx.Err()
	}
	return c.unsubscribeErr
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
				client.headers <- newHeader(h)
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
			s.Require().True(client.unsubscribed)
			s.Require().NoError(client.unsubscribeErr, "the subscription was not drained while unsubscribing")
			s.Require().Equal(tc.wantIndexed, idx.indexed())
		})
	}
}

func (s *IndexerServiceTestSuite) TestStartError() {
	boom := errors.New("boom")
	testCases := []struct {
		name     string
		malleate func(*fakeIndexerClient)
	}{
		{"status fails", func(c *fakeIndexerClient) { c.statusErr = boom }},
		{"subscribe fails", func(c *fakeIndexerClient) { c.subscribeErr = boom }},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			client := &fakeIndexerClient{headers: make(chan ctypes.ResultEvent)}
			tc.malleate(client)
			svc := NewEVMIndexerService(&recordingIndexer{}, client, false)
			s.Require().ErrorIs(svc.Start(), boom)
			s.Require().False(svc.IsRunning())
		})
	}
}

func newHeader(height int64) ctypes.ResultEvent {
	return ctypes.ResultEvent{Data: tmtypes.EventDataNewBlockHeader{Header: tmtypes.Header{Height: height}}}
}

func heightRange(from, to int64) []int64 {
	heights := make([]int64, 0, to-from+1)
	for h := from; h <= to; h++ {
		heights = append(heights, h)
	}
	return heights
}

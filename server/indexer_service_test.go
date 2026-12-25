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
	"github.com/cometbft/cometbft/libs/service"
	rpcclient "github.com/cometbft/cometbft/rpc/client"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	tmtypes "github.com/cometbft/cometbft/types"
	"github.com/stretchr/testify/suite"

	ethermint "github.com/evmos/ethermint/types"
)

type fakeIndexerClient struct {
	rpcclient.Client
	headers        chan ctypes.ResultEvent
	latestHeight   int64
	statusErr      error
	subscribeErr   error
	blockErr       error
	unsubscribed   bool
	unsubscribeErr error
	lastFetched    atomic.Int64
	holdAt         int64
	release        chan struct{}
}

func (c *fakeIndexerClient) Status(context.Context) (*ctypes.ResultStatus, error) {
	if c.statusErr != nil {
		return nil, c.statusErr
	}
	return &ctypes.ResultStatus{SyncInfo: ctypes.SyncInfo{LatestBlockHeight: max(c.latestHeight, 1)}}, nil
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
	c.lastFetched.Store(*h)
	if *h == c.holdAt {
		<-c.release
	}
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
		malleate    func(c *fakeIndexerClient, svc *EVMIndexerService)
		stopWhen    func(c *fakeIndexerClient, idx *recordingIndexer) bool
		wantIndexed []int64
	}{
		{
			name: "indexes every announced block",
			stopWhen: func(_ *fakeIndexerClient, idx *recordingIndexer) bool {
				return len(idx.indexed()) == lastHeight-1
			},
			wantIndexed: heightRange(2, lastHeight),
		},
		{
			// A backoff longer than the stop budget, so only an interruptible wait passes.
			name: "stops during fetch error backoff",
			malleate: func(c *fakeIndexerClient, svc *EVMIndexerService) {
				c.blockErr = errors.New("boom")
				svc.errorBackoff = time.Minute
			},
			stopWhen: func(c *fakeIndexerClient, _ *recordingIndexer) bool { return c.lastFetched.Load() > 0 },
		},
		{
			// The client ignores ctx like CometBFT's local client, so only the loop's own check stops the catch-up.
			name: "stops mid catch-up",
			malleate: func(c *fakeIndexerClient, _ *EVMIndexerService) {
				c.latestHeight = lastHeight
				c.holdAt = 10
			},
			stopWhen:    func(c *fakeIndexerClient, _ *recordingIndexer) bool { return c.lastFetched.Load() == 10 },
			wantIndexed: heightRange(2, 10),
		},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			client := &fakeIndexerClient{headers: make(chan ctypes.ResultEvent), release: make(chan struct{})}
			idx := &recordingIndexer{}
			svc := NewEVMIndexerService(idx, client, false)
			if tc.malleate != nil {
				tc.malleate(client, svc)
			}
			releaseBlock := sync.OnceFunc(func() { close(client.release) })
			// On a failed assertion, unblock the held fetch so the run goroutine can exit.
			s.T().Cleanup(releaseBlock)
			s.Require().NoError(svc.Start())

			for h := int64(2); h <= lastHeight; h++ {
				s.send(client, newHeader(h))
			}
			s.Require().Eventually(func() bool { return tc.stopWhen(client, idx) }, 5*time.Second, 10*time.Millisecond)

			stopped := make(chan error, 1)
			go func() { stopped <- svc.Stop() }()
			// Stop waits for the held fetch; release it only once canceled, so the loop's own check ends the catch-up.
			s.Require().Eventually(func() bool { return svc.ctx.Err() != nil }, 5*time.Second, 10*time.Millisecond)
			releaseBlock()
			select {
			case err := <-stopped:
				s.Require().NoError(err)
				select {
				case <-svc.done:
				default:
					s.FailNow("Stop returned while indexing was still running")
				}
			case <-time.After(5 * time.Second):
				s.FailNow("indexer service did not stop")
			}
			s.Require().True(client.unsubscribed)
			s.Require().NoError(client.unsubscribeErr, "the subscription was not drained while unsubscribing")
			s.Require().Equal(tc.wantIndexed, idx.indexed())
		})
	}
}

func (s *IndexerServiceTestSuite) TestHeadersDrainWhileIndexing() {
	const lastHeight = 50
	client := &fakeIndexerClient{headers: make(chan ctypes.ResultEvent), release: make(chan struct{}), latestHeight: 2, holdAt: 2}
	idx := &recordingIndexer{}
	svc := NewEVMIndexerService(idx, client, false)
	s.Require().NoError(svc.Start())
	s.T().Cleanup(func() { _ = svc.Stop() })
	releaseBlock := sync.OnceFunc(func() { close(client.release) })
	// Cleanups run last-in first-out, so a failed run releases the held fetch before Stop waits on it.
	s.T().Cleanup(releaseBlock)
	s.Require().Eventually(func() bool { return client.lastFetched.Load() == 2 }, 5*time.Second, 10*time.Millisecond)

	for h := int64(2); h <= lastHeight; h++ {
		s.send(client, newHeader(h))
		if h == lastHeight/2 {
			s.send(client, ctypes.ResultEvent{Data: tmtypes.EventDataTx{}})
		}
	}

	releaseBlock()
	s.Require().Eventually(func() bool { return slices.Equal(idx.indexed(), heightRange(2, lastHeight)) },
		5*time.Second, 10*time.Millisecond, "the indexer did not catch up to the latest announced height")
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
			// OnStop waits for the indexing loop, which never started.
			s.Require().ErrorIs(svc.Stop(), service.ErrNotStarted)
		})
	}
}

func (s *IndexerServiceTestSuite) send(c *fakeIndexerClient, ev ctypes.ResultEvent) {
	select {
	case c.headers <- ev:
	case <-time.After(5 * time.Second):
		s.FailNow("the header reader waited on the indexer")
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

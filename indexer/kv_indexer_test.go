package indexer_test

import (
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	tmlog "cosmossdk.io/log/v2"
	abci "github.com/cometbft/cometbft/abci/types"
	tmtypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/evmos/ethermint/crypto/ethsecp256k1"
	"github.com/evmos/ethermint/indexer"
	"github.com/evmos/ethermint/tests"
	"github.com/evmos/ethermint/testutil/config"
	"github.com/evmos/ethermint/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestKVIndexer(t *testing.T) {
	priv, err := ethsecp256k1.GenerateKey()
	require.NoError(t, err)
	from := common.BytesToAddress(priv.PubKey().Address().Bytes())
	signer := tests.NewSigner(priv)
	ethSigner := ethtypes.LatestSignerForChainID(nil)

	to := common.BigToAddress(big.NewInt(1))
	tx := types.NewTx(
		nil, 0, &to, big.NewInt(1000), 21000, nil, nil, nil, nil, nil,
	)
	tx.From = from.Bytes()
	require.NoError(t, tx.Sign(ethSigner, signer))
	txHash := tx.AsTransaction().Hash()

	encodingConfig := config.MakeConfigForTest(nil)
	clientCtx := client.Context{}.WithTxConfig(encodingConfig.TxConfig).WithCodec(encodingConfig.Codec)

	// build cosmos-sdk wrapper tx
	tmTx, err := tx.BuildTx(clientCtx.TxConfig.NewTxBuilder(), "aphoton")
	require.NoError(t, err)
	txBz, err := clientCtx.TxConfig.TxEncoder()(tmTx)
	require.NoError(t, err)

	// build an invalid wrapper tx
	builder := clientCtx.TxConfig.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(tx))
	tmTx2 := builder.GetTx()
	txBz2, err := clientCtx.TxConfig.TxEncoder()(tmTx2)
	require.NoError(t, err)

	testCases := []struct {
		name        string
		block       *tmtypes.Block
		blockResult []*abci.ExecTxResult
		expSuccess  bool
	}{
		{
			"success, format 1",
			&tmtypes.Block{Header: tmtypes.Header{Height: 1}, Data: tmtypes.Data{Txs: []tmtypes.Tx{txBz}}},
			[]*abci.ExecTxResult{
				{
					Code: 0,
					Events: []abci.Event{
						{Type: types.EventTypeEthereumTx, Attributes: []abci.EventAttribute{
							{Key: "ethereumTxHash", Value: txHash.Hex()},
							{Key: "txIndex", Value: "0"},
							{Key: "amount", Value: "1000"},
							{Key: "txGasUsed", Value: "21000"},
							{Key: "txHash", Value: ""},
							{Key: "recipient", Value: "0x775b87ef5D82ca211811C1a02CE0fE0CA3a455d7"},
						}},
					},
				},
			},
			true,
		},
		{
			"success, format 2",
			&tmtypes.Block{Header: tmtypes.Header{Height: 1}, Data: tmtypes.Data{Txs: []tmtypes.Tx{txBz}}},
			[]*abci.ExecTxResult{
				{
					Code: 0,
					Events: []abci.Event{
						{Type: types.EventTypeEthereumTx, Attributes: []abci.EventAttribute{
							{Key: "ethereumTxHash", Value: txHash.Hex()},
							{Key: "txIndex", Value: "0"},
						}},
						{Type: types.EventTypeEthereumTx, Attributes: []abci.EventAttribute{
							{Key: "ethereumTxHash", Value: txHash.Hex()},
							{Key: "amount", Value: "1000"},
							{Key: "txGasUsed", Value: "21000"},
							{Key: "txHash", Value: "14A84ED06282645EFBF080E0B7ED80D8D8D6A36337668A12B5F229F81CDD3F57"},
							{Key: "recipient", Value: "0x775b87ef5D82ca211811C1a02CE0fE0CA3a455d7"},
						}},
					},
				},
			},
			true,
		},
		{
			"success, exceed block gas limit",
			&tmtypes.Block{Header: tmtypes.Header{Height: 1}, Data: tmtypes.Data{Txs: []tmtypes.Tx{txBz}}},
			[]*abci.ExecTxResult{
				{
					Code:   11,
					Log:    "out of gas in location: block gas meter; gasWanted: 21000",
					Events: []abci.Event{},
				},
			},
			true,
		},
		{
			"fail, failed eth tx",
			&tmtypes.Block{Header: tmtypes.Header{Height: 1}, Data: tmtypes.Data{Txs: []tmtypes.Tx{txBz}}},
			[]*abci.ExecTxResult{
				{
					Code:   15,
					Log:    "nonce mismatch",
					Events: []abci.Event{},
				},
			},
			false,
		},
		{
			"fail, invalid events",
			&tmtypes.Block{Header: tmtypes.Header{Height: 1}, Data: tmtypes.Data{Txs: []tmtypes.Tx{txBz}}},
			[]*abci.ExecTxResult{
				{
					Code:   0,
					Events: []abci.Event{},
				},
			},
			false,
		},
		{
			"fail, not eth tx",
			&tmtypes.Block{Header: tmtypes.Header{Height: 1}, Data: tmtypes.Data{Txs: []tmtypes.Tx{txBz2}}},
			[]*abci.ExecTxResult{
				{
					Code:   0,
					Events: []abci.Event{},
				},
			},
			false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db := dbm.NewMemDB()
			idxer := indexer.NewKVIndexer(db, tmlog.NewNopLogger(), clientCtx)

			err = idxer.IndexBlock(tc.block, tc.blockResult)
			require.NoError(t, err)
			if !tc.expSuccess {
				first, err := idxer.FirstIndexedBlock()
				require.NoError(t, err)
				require.Equal(t, int64(-1), first)

				last, err := idxer.LastIndexedBlock()
				require.NoError(t, err)
				require.Equal(t, int64(-1), last)
			} else {
				first, err := idxer.FirstIndexedBlock()
				require.NoError(t, err)
				require.Equal(t, tc.block.Header.Height, first)

				last, err := idxer.LastIndexedBlock()
				require.NoError(t, err)
				require.Equal(t, tc.block.Header.Height, last)

				res1, err := idxer.GetByTxHash(txHash)
				require.NoError(t, err)
				require.NotNil(t, res1)
				res2, err := idxer.GetByBlockAndIndex(1, 0)
				require.NoError(t, err)
				require.Equal(t, res1, res2)
			}
		})
	}
}

type blockingGetDB struct {
	*dbm.MemDB
	inGet           chan struct{}
	release         chan struct{}
	getsInFlight    atomic.Int32
	closedDuringGet atomic.Bool
}

func (db *blockingGetDB) Get(key []byte) ([]byte, error) {
	db.getsInFlight.Add(1)
	defer db.getsInFlight.Add(-1)
	db.inGet <- struct{}{}
	<-db.release
	return db.MemDB.Get(key)
}

func (db *blockingGetDB) Close() error {
	if db.getsInFlight.Load() > 0 {
		db.closedDuringGet.Store(true)
	}
	return db.MemDB.Close()
}

func TestKVIndexerClose(t *testing.T) {
	testCases := []struct {
		name string
		call func(idxer *indexer.KVIndexer) error
	}{
		{"GetByTxHash", func(idxer *indexer.KVIndexer) error {
			_, err := idxer.GetByTxHash(common.Hash{})
			return err
		}},
		{"GetByBlockAndIndex", func(idxer *indexer.KVIndexer) error {
			_, err := idxer.GetByBlockAndIndex(1, 0)
			return err
		}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db := &blockingGetDB{
				MemDB:   dbm.NewMemDB(),
				inGet:   make(chan struct{}, 1),
				release: make(chan struct{}),
			}
			// GetByBlockAndIndex goes on to look up this hash while Close is pending.
			require.NoError(t, db.MemDB.Set(indexer.TxIndexKey(1, 0), common.Hash{1}.Bytes()))
			idxer := indexer.NewKVIndexer(db, tmlog.NewNopLogger(), client.Context{})

			readDone := make(chan error, 1)
			go func() { readDone <- tc.call(idxer) }()
			<-db.inGet

			closeDone := make(chan error, 1)
			go func() { closeDone <- idxer.Close() }()
			require.Never(t, func() bool { return len(closeDone) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
				"Close returned while a read was in flight")

			close(db.release)
			require.Eventually(t, func() bool { return len(readDone) > 0 }, 5*time.Second, 10*time.Millisecond,
				"the read deadlocked behind the pending Close")
			require.Error(t, <-readDone, "the DB holds no tx result")
			require.NoError(t, <-closeDone)
			require.False(t, db.closedDuringGet.Load(), "the DB was closed under an in-flight read")

			require.ErrorIs(t, tc.call(idxer), indexer.ErrClosed)
			_, err := idxer.LastIndexedBlock()
			require.ErrorIs(t, err, indexer.ErrClosed)
			_, err = idxer.FirstIndexedBlock()
			require.ErrorIs(t, err, indexer.ErrClosed)
			require.ErrorIs(t, idxer.IndexBlock(&tmtypes.Block{}, nil), indexer.ErrClosed)
			require.NoError(t, idxer.Close(), "a second Close is a no-op")
		})
	}
}

func TestKVIndexerReleasesCloseOnReturn(t *testing.T) {
	testCases := []struct {
		name string
		call func(idxer *indexer.KVIndexer)
	}{
		{"IndexBlock", func(idxer *indexer.KVIndexer) { _ = idxer.IndexBlock(&tmtypes.Block{}, nil) }},
		{"LastIndexedBlock", func(idxer *indexer.KVIndexer) { _, _ = idxer.LastIndexedBlock() }},
		{"FirstIndexedBlock", func(idxer *indexer.KVIndexer) { _, _ = idxer.FirstIndexedBlock() }},
		{"GetByTxHash", func(idxer *indexer.KVIndexer) { _, _ = idxer.GetByTxHash(common.Hash{}) }},
		{"GetByBlockAndIndex", func(idxer *indexer.KVIndexer) { _, _ = idxer.GetByBlockAndIndex(1, 0) }},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			idxer := indexer.NewKVIndexer(dbm.NewMemDB(), tmlog.NewNopLogger(), client.Context{})
			tc.call(idxer)

			closeDone := make(chan error, 1)
			go func() { closeDone <- idxer.Close() }()
			require.Eventually(t, func() bool { return len(closeDone) > 0 }, 5*time.Second, 10*time.Millisecond,
				"Close is blocked by a call that already returned")
			require.NoError(t, <-closeDone)
		})
	}
}

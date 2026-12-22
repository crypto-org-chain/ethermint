package cache

import (
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	lru "github.com/hashicorp/golang-lru/v2"
)

type senderEntry struct {
	signer ethtypes.Signer
	addr   common.Address
}

// SenderCache is a process-wide cache mapping an Ethereum tx to its
// recovered sender address.
type SenderCache struct {
	lru    *lru.Cache[common.Hash, senderEntry]
	hits   atomic.Uint64
	misses atomic.Uint64
}

func NewSenderCache(mempoolMaxTxs int) *SenderCache {
	if mempoolMaxTxs <= 0 {
		return &SenderCache{}
	}
	l, _ := lru.New[common.Hash, senderEntry](mempoolMaxTxs)
	return &SenderCache{lru: l}
}

// Get hits only when the entry was recovered with an equal signer, so a signer
// that rejects the tx type or chain ID never reuses another signer's result.
func (c *SenderCache) Get(tx *ethtypes.Transaction, signer ethtypes.Signer) (common.Address, bool) {
	if c == nil || c.lru == nil {
		return common.Address{}, false
	}
	entry, ok := c.lru.Get(tx.Hash())
	if !ok || !entry.signer.Equal(signer) {
		c.misses.Add(1)
		return common.Address{}, false
	}
	c.hits.Add(1)
	return entry.addr, true
}

func (c *SenderCache) Set(tx *ethtypes.Transaction, signer ethtypes.Signer, addr common.Address) {
	if c == nil || c.lru == nil {
		return
	}
	c.lru.Add(tx.Hash(), senderEntry{signer: signer, addr: addr})
}

func (c *SenderCache) Stats() (hits, misses uint64) {
	if c == nil {
		return 0, 0
	}
	return c.hits.Load(), c.misses.Load()
}

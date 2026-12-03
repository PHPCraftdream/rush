package batchexec

import (
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
)

// OutputCache keeps existing executor and control callers source-compatible.
// Physically moved from agent.batchOutputCache (internal/agent/
// batch_delivery.go) in the 2026-12-01 W152 slice; the root name is an
// alias and the constructor/helper wrappers keep the historical signatures.
type OutputCache struct {
	storage *batchmeta.OutputCache
	// Retain, when set before use, replaces the default storage sink.
	Retain func(id, root jobbatch.ID, chunk jobbatch.OutputChunk, contract batchmeta.OutputCursorContract)
}

// NewOutputCache builds one output cache (moved agent.newBatchOutputCache).
func NewOutputCache() *OutputCache {
	return &OutputCache{storage: batchmeta.NewOutputCache()}
}

// Leaf returns the underlying storage (moved agent.batchOutputCache.leaf;
// nil-receiver safe: a nil cache has no storage).
func (c *OutputCache) Leaf() *batchmeta.OutputCache {
	if c == nil {
		return nil
	}
	return c.storage
}

// PutFor stores one chunk under the clamp contract (moved
// agent.batchOutputCache.putFor).
func (c *OutputCache) PutFor(id, root jobbatch.ID, chunk jobbatch.OutputChunk) {
	c.PutForContract(id, root, chunk, batchmeta.OutputCursorClamp)
}

// putForContract is the internal sink; Retain, when set, replaces the
// default storage sink (body moved verbatim from
// agent.batchOutputCache.putForContract).
func (c *OutputCache) putForContract(id, root jobbatch.ID, chunk jobbatch.OutputChunk, contract batchmeta.OutputCursorContract) {
	if storage := c.Leaf(); storage != nil {
		if c.Retain != nil {
			c.Retain(id, root, chunk, contract)
			return
		}
		storage.PutForContract(id, root, chunk, contract)
	}
}

// PutForContract is the exported sink implementing the OutputStore port
// (was the host adapter in agent/batch_delivery.go).
func (c *OutputCache) PutForContract(id, root jobbatch.ID, chunk jobbatch.OutputChunk, contract batchmeta.OutputCursorContract) {
	c.putForContract(id, root, chunk, contract)
}

// ReadWithMetadata reads one cursor page with retention metadata (moved
// agent.batchOutputCache.readWithMetadata).
func (c *OutputCache) ReadWithMetadata(id jobbatch.ID, cursor uint64) (jobbatch.OutputChunk, uint64, int, bool, bool) {
	return c.Leaf().ReadWithMetadata(id, cursor)
}

// Capture captures one reader's output under the requested cursor contract
// (body moved verbatim from agent.batchOutputCapture, batch_delivery.go).
func (c *OutputCache) Capture(id, root jobbatch.ID, reader jobbatch.OutputReader, contract batchmeta.OutputCursorContract) error {
	if c.Leaf() == nil {
		return nil
	}
	return batchmeta.CaptureOutput(c.putForContract, id, root, reader, contract)
}

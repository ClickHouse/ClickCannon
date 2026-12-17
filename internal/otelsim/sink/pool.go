package sink

import (
	"context"

	"clickcannon/internal/block"
)

// Pool is the fixed set of blocks of one table. A generator thread takes a
// block, fills it and queues it; the consumer returns it when its rows are on
// their way. When every block is in use the generator waits, which is what
// keeps it from outrunning the consumer.
type Pool struct {
	free chan block.SharedColumns
}

// NewPool makes a pool of size blocks.
func NewPool(size int, create func() block.SharedColumns) *Pool {
	p := &Pool{free: make(chan block.SharedColumns, size)}
	for i := 0; i < size; i++ {
		p.free <- create()
	}
	return p
}

// Acquire implements block.Pool. It waits for a free block.
func (p *Pool) Acquire() block.SharedColumns { return <-p.free }

// AcquireContext waits for a free block, or for ctx to end.
func (p *Pool) AcquireContext(ctx context.Context) (block.SharedColumns, error) {
	select {
	case b := <-p.free:
		return b, nil
	default:
	}
	select {
	case b := <-p.free:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Release implements block.Pool.
func (p *Pool) Release(b block.SharedColumns) { p.free <- b }

// Stats implements block.Pool: the number of free blocks and the pool's size.
func (p *Pool) Stats() (int, int) { return len(p.free), cap(p.free) }

// TotalRetired implements block.Pool. Blocks are never retired: their size is
// bounded by the rows a block holds.
func (p *Pool) TotalRetired() int64 { return 0 }

// Pools reports the combined state of several pools, for ClickCannon's own
// metrics, which expect one.
type Pools []*Pool

// Stats implements block.Pool.
func (ps Pools) Stats() (free, size int) {
	for _, p := range ps {
		f, s := p.Stats()
		free, size = free+f, size+s
	}
	return free, size
}

// TotalRetired implements block.Pool.
func (ps Pools) TotalRetired() int64 { return 0 }

// Acquire implements block.Pool. A combined pool only reports; blocks are
// taken from the pool of their table.
func (ps Pools) Acquire() block.SharedColumns {
	panic("sink: a block must be acquired from its table's pool")
}

// Release implements block.Pool; see Acquire.
func (ps Pools) Release(block.SharedColumns) {
	panic("sink: a block must be released to its table's pool")
}

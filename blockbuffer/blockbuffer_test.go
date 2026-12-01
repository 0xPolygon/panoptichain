package blockbuffer

import (
	"math/big"
	"testing"
)

type testBlock uint64

func (b testBlock) Number() *big.Int { return new(big.Int).SetUint64(uint64(b)) }

// Putting a block the buffer already holds replaces it without a second heap
// entry: a duplicate would later be popped for a block already evicted, and the
// heap would outgrow the map.
func TestPutBlock_ReplaceKeepsOneHeapEntry(t *testing.T) {
	b := NewBlockBuffer(4)
	for i := uint64(1); i <= 200; i++ {
		b.PutBlock(testBlock(i))
		b.PutBlock(testBlock(i))
	}

	if len(b.blocks) != 4 || len(b.numbers) != 4 {
		t.Fatalf("map holds %d blocks and heap %d numbers, want 4 and 4", len(b.blocks), len(b.numbers))
	}
	for i := uint64(197); i <= 200; i++ {
		if _, err := b.GetBlock(i); err != nil {
			t.Fatalf("newest block %d evicted: %v", i, err)
		}
	}
}

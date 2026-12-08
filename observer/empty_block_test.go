package observer

import (
	"context"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/0xPolygon/panoptichain/config"
	"github.com/0xPolygon/panoptichain/network"
	"github.com/0xPolygon/panoptichain/util"
)

func newEmptyBlockObserver(t *testing.T) *EmptyBlockObserver {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(dir+"/config.yml", []byte("namespace: test_empty_block\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := config.Init(); err != nil {
		t.Fatalf("config.Init: %v", err)
	}

	o := new(EmptyBlockObserver)
	o.Register(NewEventBus())
	return o
}

// emptyCount notifies o of block on n as provider and returns that provider's
// empty-block count. Each case uses its own provider label, so counts do not
// leak between cases sharing the registered counter.
func emptyCount(t *testing.T, o *EmptyBlockObserver, n network.Network, provider string, block *types.Block) float64 {
	t.Helper()
	o.Notify(context.Background(), NewMessage(n, provider, block))
	return counterValue(t, o.counter, n.GetName(), provider)
}

func syntheticBlock(gasUsed uint64, txs ...*types.Transaction) *types.Block {
	header := &types.Header{
		Number:     big.NewInt(1),
		Difficulty: big.NewInt(0),
		GasUsed:    gasUsed,
	}
	return types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: txs})
}

// Polygon mainnet block 98655536: its only transaction is a state-sync system
// transaction (type 0x7f, zero gas), so it used no gas. It went uncounted
// because it had a transaction.
func TestEmptyBlockObserver_SystemTransactionOnlyBlock(t *testing.T) {
	// Read before newEmptyBlockObserver changes into a temp directory.
	raw, err := os.ReadFile("testdata/polygon_mainnet_98655536.json")
	if err != nil {
		t.Fatal(err)
	}
	o := newEmptyBlockObserver(t)
	// Decoded the way the RPC provider's backfill decodes it.
	block, err := util.DecodeBlock(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("DecodeBlock: %v", err)
	}
	if block.NumberU64() != 98655536 || len(block.Transactions()) != 1 || block.GasUsed() != 0 {
		t.Fatalf("fixture is block %d with %d txs and %d gas, want 98655536 with 1 tx and 0 gas",
			block.NumberU64(), len(block.Transactions()), block.GasUsed())
	}

	if got := emptyCount(t, o, &network.PolygonMainnet, "system-tx-only", block); got != 1 {
		t.Fatalf("empty_block = %v, want 1", got)
	}
}

func TestEmptyBlockObserver_ZeroTransactions(t *testing.T) {
	o := newEmptyBlockObserver(t)

	if got := emptyCount(t, o, &network.Ethereum, "zero-txs", syntheticBlock(0)); got != 1 {
		t.Fatalf("empty_block = %v, want 1", got)
	}
}

func TestEmptyBlockObserver_GasUsedIsNotEmpty(t *testing.T) {
	o := newEmptyBlockObserver(t)

	tx := types.NewTx(&types.LegacyTx{Gas: 21000, GasPrice: big.NewInt(1)})
	if got := emptyCount(t, o, &network.PolygonMainnet, "with-gas", syntheticBlock(21000, tx)); got != 0 {
		t.Fatalf("empty_block = %v, want 0 for a block that used gas", got)
	}
}

// The signer is only logged; a block whose signer cannot be recovered (here a
// synthetic header with no seal) is still counted.
func TestEmptyBlockObserver_CountsWhenSignerUnrecoverable(t *testing.T) {
	o := newEmptyBlockObserver(t)

	if got := emptyCount(t, o, &network.PolygonAmoy, "no-seal", syntheticBlock(0)); got != 1 {
		t.Fatalf("empty_block = %v, want 1", got)
	}
}

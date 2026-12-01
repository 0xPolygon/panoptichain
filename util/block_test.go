package util

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// blockJSON builds an eth_getBlockByNumber(full) result with one signed legacy
// transaction, optionally relabelled with txType.
func blockJSON(t *testing.T, txType string) json.RawMessage {
	t.Helper()

	key, _ := crypto.GenerateKey()
	to := common.HexToAddress("0x1")
	tx, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: 1, To: &to, Gas: 21000, GasPrice: big.NewInt(1)}), types.HomesteadSigner{}, key)
	if err != nil {
		t.Fatal(err)
	}

	head, _ := json.Marshal(&types.Header{Number: big.NewInt(7), Difficulty: big.NewInt(0), UncleHash: types.EmptyUncleHash})
	var block map[string]any
	_ = json.Unmarshal(head, &block)

	txBody, _ := tx.MarshalJSON()
	var txMap map[string]any
	_ = json.Unmarshal(txBody, &txMap)
	if txType != "" {
		txMap["type"] = txType
	}
	block["transactions"] = []any{txMap}
	block["uncles"] = []any{}

	raw, _ := json.Marshal(block)
	return raw
}

func TestDecodeBlock_SupportedTypes(t *testing.T) {
	block, err := DecodeBlock(context.Background(), blockJSON(t, ""), nil)
	if err != nil {
		t.Fatalf("DecodeBlock: %v", err)
	}
	if block.NumberU64() != 7 || len(block.Transactions()) != 1 {
		t.Fatalf("got block %d with %d txs, want 7 with 1", block.NumberU64(), len(block.Transactions()))
	}
}

// A transaction type geth does not know (Polygon's state-sync type, say) must
// still decode, as a legacy transaction.
func TestDecodeBlock_UnsupportedTypeFallsBack(t *testing.T) {
	block, err := DecodeBlock(context.Background(), blockJSON(t, "0x7f"), nil)
	if err != nil {
		t.Fatalf("DecodeBlock: %v", err)
	}
	if len(block.Transactions()) != 1 {
		t.Fatalf("got %d txs, want 1", len(block.Transactions()))
	}
}

func TestDecodeBlock_NullIsNotFound(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage("null")} {
		if _, err := DecodeBlock(context.Background(), raw, nil); !errors.Is(err, ethereum.NotFound) {
			t.Fatalf("DecodeBlock(%q) error = %v, want ethereum.NotFound", raw, err)
		}
	}
}

// ethclient's consistency check: a header that commits to transactions with an
// empty list is a node that did not send them, not an empty block.
func TestDecodeBlock_HeaderTransactionsMismatch(t *testing.T) {
	head, _ := json.Marshal(&types.Header{Number: big.NewInt(7), Difficulty: big.NewInt(0), TxHash: common.HexToHash("0x01"), UncleHash: types.EmptyUncleHash})
	var block map[string]any
	_ = json.Unmarshal(head, &block)
	block["transactions"] = []any{}
	block["uncles"] = []any{}
	raw, _ := json.Marshal(block)

	if _, err := DecodeBlock(context.Background(), raw, nil); err == nil {
		t.Fatal("decoded a block whose header commits to transactions it did not include")
	}
}

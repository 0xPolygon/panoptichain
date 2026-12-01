package util

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/0xPolygon/panoptichain/log"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

type rpcTransaction struct {
	tx *types.Transaction
	txExtraInfo
}

func (tx *rpcTransaction) UnmarshalJSON(msg []byte) error {
	if err := json.Unmarshal(msg, &tx.tx); err != nil {
		return err
	}
	return json.Unmarshal(msg, &tx.txExtraInfo)
}

type txExtraInfo struct {
	BlockNumber *string         `json:"blockNumber,omitempty"`
	BlockHash   *common.Hash    `json:"blockHash,omitempty"`
	From        *common.Address `json:"from,omitempty"`
}

type rpcBlock struct {
	Hash         common.Hash         `json:"hash"`
	Transactions []rpcTransaction    `json:"transactions"`
	UncleHashes  []common.Hash       `json:"uncles"`
	Withdrawals  []*types.Withdrawal `json:"withdrawals,omitempty"`
}

// BlockByNumber gets the block given a block number.
func BlockByNumber(ctx context.Context, n *big.Int, c *ethclient.Client) (*types.Block, error) {
	var raw json.RawMessage
	err := c.Client().CallContext(ctx, &raw, "eth_getBlockByNumber", hexutil.EncodeBig(n), true)
	if err != nil {
		return nil, err
	}

	return DecodeBlock(ctx, raw, c)
}

// BlockByHash gets the block given a block hash.
func BlockByHash(ctx context.Context, hash common.Hash, c *ethclient.Client) (*types.Block, error) {
	var raw json.RawMessage
	err := c.Client().CallContext(ctx, &raw, "eth_getBlockByHash", hash, true)
	if err != nil {
		return nil, err
	}

	return DecodeBlock(ctx, raw, c)
}

// DecodeBlock decodes a full eth_getBlockByNumber/ByHash result. A null result
// (a block the node does not have) is ethereum.NotFound, as with ethclient.
//
// It marshals a block given the json.RawMessage. This is lifted from
// https://github.com/ethereum/go-ethereum/blob/master/ethclient/ethclient.go
// with the change that unsupported transactions are treated as legacy
// transactions. This allows observation of chains that use transaction types
// that are not supported by Geth.
func DecodeBlock(ctx context.Context, raw json.RawMessage, c *ethclient.Client) (*types.Block, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ethereum.NotFound
	}

	var head *types.Header
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, err
	}

	// Fast path: one decode of the body. This is the backfill's hot path, and
	// the rewrite below parses and re-marshals the whole block again.
	var block rpcBlock
	err := json.Unmarshal(raw, &block)
	if err == nil {
		return assembleBlock(ctx, head, &block, c)
	}
	if !errors.Is(err, types.ErrTxTypeNotSupported) {
		return nil, err
	}

	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}

	transactions, ok := body["transactions"].([]any)
	if !ok {
		return nil, errors.New("transactions type assertion failed")
	}

	for _, tx := range transactions {
		tx, ok := tx.(map[string]any)
		if !ok {
			continue
		}

		hex, ok := tx["type"].(string)
		if !ok {
			continue
		}

		decimal, err := hexutil.DecodeUint64(hex)
		if err != nil {
			log.Warn().Err(err).Send()
		}

		// Remove the transaction type field which would allow the transaction to be
		// treated as legacy.
		if decimal > 4 {
			delete(tx, "type")
		}
	}

	bytes, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	block = rpcBlock{}
	if err := json.Unmarshal(bytes, &block); err != nil {
		return nil, err
	}

	return assembleBlock(ctx, head, &block, c)
}

// assembleBlock builds the block from its decoded header and body, fetching any
// uncles.
//
// The consistency checks are ethclient's: a lagging or pruned node can return a
// header whose transactions or uncles it does not send. Unlike ethclient, the
// server-supplied sender is not cached on each transaction, so types.Sender
// recovers it (about 50us each).
func assembleBlock(ctx context.Context, head *types.Header, block *rpcBlock, c *ethclient.Client) (*types.Block, error) {
	if head.UncleHash == types.EmptyUncleHash && len(block.UncleHashes) > 0 {
		return nil, errors.New("server returned non-empty uncle list but block header indicates no uncles")
	}
	if head.UncleHash != types.EmptyUncleHash && len(block.UncleHashes) == 0 {
		return nil, errors.New("server returned empty uncle list but block header indicates uncles")
	}
	if head.TxHash == types.EmptyTxsHash && len(block.Transactions) > 0 {
		return nil, errors.New("server returned non-empty transaction list but block header indicates no transactions")
	}
	if head.TxHash != types.EmptyTxsHash && len(block.Transactions) == 0 {
		return nil, errors.New("server returned empty transaction list but block header indicates transactions")
	}

	var uncles []*types.Header
	if len(block.UncleHashes) > 0 {
		uncles = make([]*types.Header, len(block.UncleHashes))
		reqs := make([]rpc.BatchElem, len(block.UncleHashes))

		for i := range reqs {
			reqs[i] = rpc.BatchElem{
				Method: "eth_getUncleByBlockHashAndIndex",
				Args:   []any{block.Hash, hexutil.EncodeUint64(uint64(i))},
				Result: &uncles[i],
			}
		}

		if err := c.Client().BatchCallContext(ctx, reqs); err != nil {
			return nil, err
		}

		for i := range reqs {
			if reqs[i].Error != nil {
				return nil, reqs[i].Error
			}
			if uncles[i] == nil {
				return nil, fmt.Errorf("got null header for uncle %d of block %x", i, block.Hash[:])
			}
		}
	}

	txs := make([]*types.Transaction, len(block.Transactions))
	for i, tx := range block.Transactions {
		txs[i] = tx.tx
	}

	return types.NewBlockWithHeader(head).WithBody(
		types.Body{
			Transactions: txs,
			Uncles:       uncles,
			Withdrawals:  block.Withdrawals,
		},
	), nil
}

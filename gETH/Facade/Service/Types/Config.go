package Types

import (
	"math/big"
	"time"

	"gossipnode/config"
)

// Withdrawal represents EIP-4895 withdrawal
type Withdrawal struct {
	Index          uint64 `json:"index"`
	ValidatorIndex uint64 `json:"validatorindex"`
	Address        []byte `json:"address"`
	Amount         uint64 `json:"amount"`
}

type Block struct {
	Header          *BlockHeader  `json:"header"`
	Transactions    []*Tx         `json:"transactions"`
	Ommers          [][]byte      `json:"ommers"`
	WithdrawalsRoot []byte        `json:"withdrawalsroot"`
	Withdrawals     []*Withdrawal `json:"withdrawals"`
	BlobGasUsed     []byte        `json:"blobgasused"`
	ExcessBlobGas   []byte        `json:"excessblobgas"`
	// L1 commit data — populated when the block range containing this block
	// has been committed to L1 via the ZKRollup contract.
	L1TxHash      string `json:"l1TxHash"`
	L1BlockNumber uint64 `json:"l1BlockNumber"`
}

// BlockHashEntry is one block's height and hash (jmdt_getBlockHashes). Hash
// is the same bytes as BlockHeader.Hash for that block.
type BlockHashEntry struct {
	Number uint64
	Hash   []byte
}

// DIDRecord is the account a DID names (jmdt_getDID). DID is the value the
// node stored, which can differ in case from the DID asked for. Address is
// EIP-55 checksummed. Created and Updated are UTC, zero when not stored.
type DIDRecord struct {
	DID         string
	Address     string
	AccountType string
	Created     time.Time
	Updated     time.Time
	// Deactivated is true when the issuer's DID registry reports the DID
	// revoked (rpc.did_registries).
	Deactivated bool
}

type BlockHeader struct {
	ParentHash          []byte `json:"parenthash"`
	StateRoot           []byte `json:"stateroot"`
	ReceiptsRoot        []byte `json:"receiptsroot"`
	TxnsRoot            []byte `json:"txnsroot"` // transactions trie root — required by alloy/viem/web3 block deserialization
	LogsBloom           []byte `json:"logsbloom"`
	Miner               []byte `json:"miner"`
	Number              uint64 `json:"number"`
	GasLimit            uint64 `json:"gaslimit"`
	GasUsed             uint64 `json:"gasused"`
	Timestamp           uint64 `json:"timestamp"`
	MixHashOrPrevRandao []byte `json:"mixhashorprevrandao"` // nil
	BaseFee             []byte `json:"basefee"`
	BlobGasUsedField    uint64 `json:"blobgasusedfield"`   // nil
	ExcessBlobGasField  uint64 `json:"excessblobgasfield"` // nil
	ExtraData           []byte `json:"extradata"`
	Hash                []byte `json:"hash"`
}

type Tx struct {
	Hash                 []byte             `json:"hash"`
	From                 []byte             `json:"from"`
	To                   []byte             `json:"to"`
	Input                []byte             `json:"input"`
	Nonce                uint64             `json:"nonce"`
	Value                []byte             `json:"value"`
	Gas                  uint64             `json:"gas"`
	GasPrice             []byte             `json:"gasprice"`
	Type                 uint32             `json:"type"`
	R                    []byte             `json:"r"`
	S                    []byte             `json:"s"`
	V                    uint32             `json:"v"`
	AccessList           *config.AccessList `json:"accesslist"`
	MaxFeePerGas         []byte             `json:"maxfeepergas"`
	MaxPriorityFeePerGas []byte             `json:"maxpriorityfeepergas"`
	MaxFeePerBlobGas     []byte             `json:"maxfeeperblobgas"`
	BlobVersionedHashes  [][]byte           `json:"blobversionedhashes"`
	ChainID              []byte             `json:"chainId"`
	BlockNumber          *uint64            `json:"blocknumber,omitempty"`
	BlockHash            []byte             `json:"blockhash,omitempty"`
	TransactionIndex     *uint64            `json:"transactionindex,omitempty"`
}

// Log represents an Ethereum log with complete fields
type Log struct {
	Address     []byte   `json:"address"`
	Topics      [][]byte `json:"topics"`
	Data        []byte   `json:"data"`
	BlockNumber uint64   `json:"blocknumber"`
	BlockHash   []byte   `json:"blockhash"`
	TxIndex     uint64   `json:"txindex"`
	TxHash      []byte   `json:"txhash"`
	LogIndex    uint64   `json:"logindex"`
	Removed     bool     `json:"removed"`
}

type CallMsg struct {
	From, To             string
	Data                 []byte
	Value                *big.Int
	Gas, GasPrice        *big.Int
	MaxFeePerGas         *big.Int
	MaxPriorityFeePerGas *big.Int
}

type FilterQuery struct {
	FromBlock, ToBlock *big.Int
	Addresses          []string
	Topics             [][]string
}

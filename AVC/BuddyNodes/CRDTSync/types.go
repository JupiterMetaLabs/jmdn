package CRDTSync

import (
	"encoding/json"
	"time"

	crdt "github.com/JupiterMetaLabs/avc/crdt"
)

// Message represents a message sent over PubSub for CRDT synchronization
type Message struct {
	Type      string                     `json:"type"` // "operation", "sync", or "sync_request"
	NodeID    string                     `json:"node_id"`
	Key       string                     `json:"key"`
	Operation *Operation                 `json:"operation,omitempty"`
	SyncData  map[string]json.RawMessage `json:"sync_data,omitempty"`
	Timestamp time.Time                  `json:"timestamp"`
	// Summary is the sender's view of the target block's counted votes
	// (consensus.crdt_sync_early_exit). Optional: older nodes neither send
	// nor read it, and a member without one never matches, so its peers'
	// windows run to the cap as before.
	Summary *VoteSummary `json:"summary,omitempty"`
}

// VoteSummary identifies a committee member's counted vote set for one block:
// the number of counted voters, the number of authorized voters, and a hash
// over the sorted "peer:vote" lines of the counted set.
type VoteSummary struct {
	Height    uint64 `json:"height"`
	BlockHash string `json:"block_hash"`
	Votes     int    `json:"votes"`
	Expected  int    `json:"expected"`
	Hash      string `json:"hash"`
}

// Operation represents a CRDT operation
type Operation struct {
	Kind    string           `json:"kind"` // "add", "remove", "increment"
	Element string           `json:"element,omitempty"`
	Value   uint64           `json:"value,omitempty"`
	TS      crdt.VectorClock `json:"timestamp"`
}

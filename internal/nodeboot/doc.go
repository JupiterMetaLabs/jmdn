// Package nodeboot holds the start-up wiring main.go calls once at boot:
// consensus flag and header-binding settings, the transaction-status
// resolver, replication-slot and node-status checks, the vote-CRDT compaction
// hook, the seednode reputation and block-head pushers, and the catch-up
// progress check. Each entry point is called from one place in main.go.
package nodeboot

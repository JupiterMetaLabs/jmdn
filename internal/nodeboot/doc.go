// Package nodeboot holds the start-up wiring main.go calls once at boot:
// consensus flag and header-binding settings, the transaction-status
// resolver, replication-slot and node-status checks, the vote-CRDT compaction
// hook, the seednode reputation and block-head pushers, and the catch-up
// progress check. main.go calls each entry point once at boot, except
// CatchUpAdvanced, which both reconcile loops call.
package nodeboot

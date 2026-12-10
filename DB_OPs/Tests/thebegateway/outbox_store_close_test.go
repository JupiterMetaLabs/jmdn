package thebegateway_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gossipnode/DB_OPs/thebegateway"
)

// #316 follow-up: the outbox store can be closed at shutdown. Close
// checkpoints the WAL into the database file, a second Close is safe, and an
// entry enqueued before the close is still there after reopening.
func TestOutboxStore_CloseCheckpointsAndKeepsEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.db")
	store, err := thebegateway.NewOutboxStore(path)
	if err != nil {
		t.Fatalf("NewOutboxStore: %v", err)
	}
	ctx := context.Background()
	if err := store.Enqueue(ctx, thebegateway.OutboxEntry{
		Namespace:   thebegateway.NamespaceBlock,
		Method:      "WriteBlock",
		Payload:     []byte(`{"block_number":1}`),
		NextRetryAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	closer, ok := store.(io.Closer)
	if !ok {
		t.Fatal("the SQLite outbox store must implement io.Closer")
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// The WAL was checkpointed: no unmerged write-ahead log is left behind.
	if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() > 0 {
		t.Fatalf("WAL not checkpointed: %s is %d bytes", path+"-wal", fi.Size())
	}

	reopened, err := thebegateway.NewOutboxStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.(io.Closer).Close()
	entries, err := reopened.Next(ctx, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(entries) != 1 || entries[0].Namespace != thebegateway.NamespaceBlock {
		t.Fatalf("after reopen got %d entries (%v), want the 1 enqueued before Close", len(entries), entries)
	}
}

// Review PP-350eb7: shutdown checkpoints the outbox instead of closing it, so a
// gateway write that fails after ThebeDB's close can still be enqueued. After
// Checkpoint the WAL is merged and the store keeps working.
func TestOutboxStore_CheckpointKeepsStoreOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.db")
	store, err := thebegateway.NewOutboxStore(path)
	if err != nil {
		t.Fatalf("NewOutboxStore: %v", err)
	}
	defer store.(io.Closer).Close()
	ctx := context.Background()
	entry := thebegateway.OutboxEntry{
		Namespace:   thebegateway.NamespaceBlock,
		Method:      "WriteBlock",
		Payload:     []byte(`{"block_number":1}`),
		NextRetryAt: time.Now().Add(-time.Second),
	}
	if err := store.Enqueue(ctx, entry); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	cp, ok := store.(interface {
		Checkpoint(context.Context) error
	})
	if !ok {
		t.Fatal("the SQLite outbox store must provide Checkpoint")
	}
	if err := cp.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() > 0 {
		t.Fatalf("WAL not truncated by Checkpoint: %d bytes", fi.Size())
	}

	// A write that fails after ThebeDB's close is still enqueued.
	if err := store.Enqueue(ctx, entry); err != nil {
		t.Fatalf("Enqueue after Checkpoint: %v (the store must stay open)", err)
	}
	entries, err := store.Next(ctx, 10)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2 (before and after Checkpoint)", len(entries))
	}
}

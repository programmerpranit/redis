package storage

import (
	"fmt"
	"testing"
	"time"
)

// newTestStore opens a store in a fresh temp directory. The WAL path is fixed
// to "wal.log" in the working directory, so the test changes into the temp
// directory too.
func newTestStore(t *testing.T, dir string) *LSMStore {
	t.Helper()
	store, err := NewLSMStore(DefaultMemTableSize, dir)
	if err != nil {
		t.Fatalf("NewLSMStore: %v", err)
	}
	t.Cleanup(func() { closeStore(store) })
	return store
}

func closeStore(store *LSMStore) {
	store.Close()
	store.WAL.Close()
}

// flush moves the current memtable into a new SSTable and waits for it, so a
// test controls exactly which layer each write ends up in.
func flush(t *testing.T, store *LSMStore) {
	t.Helper()
	store.mu.Lock()
	store.memTable.MakeImmutable()
	store.immutableMemTable = store.memTable
	store.memTable = NewMemTable(store.memtableSize)
	store.mu.Unlock()

	store.flushImmutableMemTable()
	waitIdle(t, store)
}

// waitIdle waits until no flush or compaction is running.
func waitIdle(t *testing.T, store *LSMStore) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		store.mu.RLock()
		busy := store.compacting ||
			(store.immutableMemTable != nil && store.immutableMemTable.IsImmutable())
		store.mu.RUnlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("store still flushing or compacting after 5s")
}

func set(t *testing.T, store *LSMStore, key, value string) {
	t.Helper()
	if err := store.Set(key, []byte(value)); err != nil {
		t.Fatalf("Set(%q): %v", key, err)
	}
}

func del(t *testing.T, store *LSMStore, key string) {
	t.Helper()
	if err := store.Delete(key); err != nil {
		t.Fatalf("Delete(%q): %v", key, err)
	}
}

func assertMissing(t *testing.T, store *LSMStore, key string) {
	t.Helper()
	if value, found := store.Get(key); found {
		t.Fatalf("Get(%q) = %q, want not found (key was deleted)", key, value)
	}
}

func assertValue(t *testing.T, store *LSMStore, key, want string) {
	t.Helper()
	value, found := store.Get(key)
	if !found {
		t.Fatalf("Get(%q) not found, want %q", key, want)
	}
	if string(value) != want {
		t.Fatalf("Get(%q) = %q, want %q", key, value, want)
	}
}

// A tombstone in the memtable must hide the value already flushed to disk.
func TestDeleteInMemTableHidesFlushedValue(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newTestStore(t, "data")

	set(t, store, "a", "old")
	flush(t, store)
	del(t, store, "a")

	assertMissing(t, store, "a")
}

// A tombstone in the immutable memtable (mid-flush) must hide older SSTables.
func TestDeleteInImmutableMemTableHidesFlushedValue(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newTestStore(t, "data")

	set(t, store, "a", "old")
	flush(t, store)
	del(t, store, "a")

	// Rotate without flushing, as if the flush is still running.
	store.mu.Lock()
	store.memTable.MakeImmutable()
	store.immutableMemTable = store.memTable
	store.memTable = NewMemTable(store.memtableSize)
	store.mu.Unlock()

	assertMissing(t, store, "a")
}

// A tombstone in a newer SSTable must hide the value in an older SSTable.
func TestDeleteStaysDeletedAfterFlush(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newTestStore(t, "data")

	set(t, store, "a", "old")
	set(t, store, "b", "kept")
	flush(t, store)
	del(t, store, "a")
	flush(t, store)

	assertMissing(t, store, "a")
	assertValue(t, store, "b", "kept")
}

func TestDeleteStaysDeletedAfterCompaction(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newTestStore(t, "data")

	set(t, store, "a", "old")
	set(t, store, "b", "kept")
	flush(t, store)
	del(t, store, "a")
	flush(t, store)

	if err := store.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if n := len(store.sstables); n != 1 {
		t.Fatalf("after compaction: %d SSTables, want 1", n)
	}
	if store.sstables[0].ContainsKey("a") {
		t.Fatal("compacted SSTable still holds an entry for the deleted key")
	}
	assertMissing(t, store, "a")
	assertValue(t, store, "b", "kept")
}

// The tombstone must survive merging with the next table, so it still hides
// the value in an even older one. Before the fix it was dropped as soon as it
// met one older value, and the oldest value came back.
func TestCompactionKeepsTombstoneAcrossManyTables(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newTestStore(t, "data")

	set(t, store, "a", "v1")
	flush(t, store)
	set(t, store, "a", "v2")
	flush(t, store)
	del(t, store, "a")
	flush(t, store)

	set(t, store, "c", "v1")
	flush(t, store)
	del(t, store, "c")
	flush(t, store) // fifth table: also triggers automatic compaction
	set(t, store, "c", "v3")
	flush(t, store)

	if err := store.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	waitIdle(t, store)

	assertMissing(t, store, "a")
	assertValue(t, store, "c", "v3")
}

// Many keys across tables, so compaction has to merge them in key order.
// The SSTable index is a map, so before the fix the "sorted" merge read keys
// in random order and could keep an older value over a newer one.
func TestCompactionWithManyKeys(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newTestStore(t, "data")

	const n = 200
	for i := 0; i < n; i++ {
		set(t, store, fmt.Sprintf("key-%03d", i), "old")
	}
	flush(t, store)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("key-%03d", i)
		switch i % 3 {
		case 0:
			del(t, store, key)
		case 1:
			set(t, store, key, "new")
		}
	}
	flush(t, store)

	if err := store.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	for i := 0; i < n; i++ {
		key := fmt.Sprintf("key-%03d", i)
		switch i % 3 {
		case 0:
			assertMissing(t, store, key)
		case 1:
			assertValue(t, store, key, "new")
		default:
			assertValue(t, store, key, "old")
		}
	}
}

// After a restart the SSTables are loaded from disk. They must be checked
// newest first, as before the restart, or the old value is found before the
// newer tombstone.
func TestDeleteStaysDeletedAfterRestart(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := NewLSMStore(DefaultMemTableSize, "data")
	if err != nil {
		t.Fatalf("NewLSMStore: %v", err)
	}

	set(t, store, "a", "old")
	set(t, store, "b", "v1")
	flush(t, store)
	del(t, store, "a")
	set(t, store, "b", "v2")
	flush(t, store)
	closeStore(store)

	reopened := newTestStore(t, "data")
	assertMissing(t, reopened, "a")
	assertValue(t, reopened, "b", "v2")
}

// A flush started by a normal Set used to deadlock: it called maybeCompact
// while still holding the store's write lock, and maybeCompact takes the read
// lock. Every later Get, Set and Delete then hung.
func TestStoreKeepsWorkingAfterAutomaticFlush(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := NewLSMStore(64, "data")
	if err != nil {
		t.Fatalf("NewLSMStore: %v", err)
	}
	t.Cleanup(func() { closeStore(store) })

	set(t, store, "a", "a value long enough to fill the small memtable")
	waitIdle(t, store)

	type result struct {
		err   error
		found bool
	}
	done := make(chan result, 1)
	go func() {
		err := store.Delete("a")
		_, found := store.Get("a")
		done <- result{err, found}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("Delete: %v", r.err)
		}
		if r.found {
			t.Fatal("Get found the key after Delete")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("store hung after its first automatic flush")
	}
}

package storage

import (
	"fmt"
	"sort"
)

// MergeTwoSSTables merges two SSTable files into a new one. sst1 must be the
// newer table: when both hold a key, sst1's entry wins. Tombstones are kept,
// because older tables not part of this merge may still hold the key.
// Returns: path to new SSTable, error
func MergeTwoSSTables(sst1, sst2 *SSTable, outputPath string) (string, error) {

	// Read entries from both SSTables
	entries1 := getAllEntriesFromSSTable(sst1)
	entries2 := getAllEntriesFromSSTable(sst2)

	// Merge the two sorted lists
	mergedEntries := mergeSortedEntries(entries1, entries2)

	// Write merged entries to new SSTable
	err := CreateSSTable(outputPath, mergedEntries)
	if err != nil {
		return "", err
	}

	return outputPath, nil
}

// getAllEntriesFromSSTable returns all of a table's entries, tombstones
// included, sorted by key. The index is a map, so it must be sorted here:
// the merge below only works on sorted input.
func getAllEntriesFromSSTable(sst *SSTable) []*Entry {
	entries := make([]*Entry, 0, len(sst.index))

	for key, offset := range sst.index {
		entry, err := ReadEntryAtOffset(sst.file, offset)
		if err != nil {
			continue // skip this entry
		}

		// Sanity check
		if entry.Key != key {
			continue
		}

		entries = append(entries, entry)
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Key < entries[j].Key
	})

	return entries
}

// mergeSortedEntries merges two key-sorted lists. newer must come from newer
// tables than older: when both hold a key, the newer entry wins, even when it
// is a tombstone. Tombstones are kept so they go on hiding the key in any
// older table merged in later.
func mergeSortedEntries(newer, older []*Entry) []*Entry {
	mergedEntries := make([]*Entry, 0, len(newer)+len(older))
	i, j := 0, 0
	for i < len(newer) && j < len(older) {
		if newer[i].Key < older[j].Key {
			mergedEntries = append(mergedEntries, newer[i])
			i++
		} else if newer[i].Key > older[j].Key {
			mergedEntries = append(mergedEntries, older[j])
			j++
		} else {
			mergedEntries = append(mergedEntries, newer[i])
			i++
			j++
		}
	}

	mergedEntries = append(mergedEntries, newer[i:]...)
	mergedEntries = append(mergedEntries, older[j:]...)

	return mergedEntries
}

// dropTombstones removes deleted entries. Only safe once every table that
// could hold an older value for those keys has been merged in.
func dropTombstones(entries []*Entry) []*Entry {
	live := entries[:0]
	for _, entry := range entries {
		if !entry.Deleted {
			live = append(live, entry)
		}
	}
	return live
}

// CompactSSTables merges all of the store's SSTables into one. sstables must
// be ordered newest first and must be every table the store has, so no older
// data exists outside them; that is what makes it safe to drop tombstones
// from the result.
func CompactSSTables(sstables []*SSTable, outputPath string) (string, error) {
	if len(sstables) == 0 {
		return "", fmt.Errorf("no sstables to compact")
	}

	if len(sstables) == 1 {
		// Only one SSTable, nothing to compact
		return sstables[0].FilePath(), nil
	}

	// Collect all entries from all SSTables
	allEntries := make([][]*Entry, len(sstables))
	for i, sst := range sstables {
		allEntries[i] = getAllEntriesFromSSTable(sst)
	}

	// Merge from newest to oldest, keeping tombstones until the end so a
	// delete still hides values in every older table.
	merged := allEntries[0]
	for i := 1; i < len(allEntries); i++ {
		merged = mergeSortedEntries(merged, allEntries[i])
	}

	// Every table is merged now, so deleted keys have nothing left to hide.
	merged = dropTombstones(merged)

	// Write to new SSTable
	err := CreateSSTable(outputPath, merged)
	if err != nil {
		return "", err
	}

	return outputPath, nil
}

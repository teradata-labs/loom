// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

func TestDiskOverflowManager_StoreAndRetrieve(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 10 * 1024 * 1024, // 10MB
		TTLSeconds:  3600,
	})
	require.NoError(t, err)

	data := []byte("test data for disk overflow")
	ref := &loomv1.DataReference{
		Id:          "test1",
		Checksum:    "abc123",
		ContentType: "text/plain",
		Compressed:  false,
	}

	// Store
	err = manager.Store("test1", data, ref)
	require.NoError(t, err)

	// Verify file exists
	filePath := filepath.Join(tmpDir, "test1.dat")
	_, err = os.Stat(filePath)
	require.NoError(t, err)

	// Retrieve
	retrieved, err := manager.Retrieve("test1")
	require.NoError(t, err)
	assert.Equal(t, data, retrieved)

	// Stats
	stats := manager.Stats()
	assert.Equal(t, 1, stats.ItemCount)
	assert.Equal(t, int64(len(data)), stats.CurrentSize)
}

func TestDiskOverflowManager_Delete(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 10 * 1024 * 1024,
		TTLSeconds:  3600,
	})
	require.NoError(t, err)

	data := []byte("test data")
	ref := &loomv1.DataReference{
		Id:       "test1",
		Checksum: "abc123",
	}

	// Store
	err = manager.Store("test1", data, ref)
	require.NoError(t, err)

	// Delete
	err = manager.Delete("test1")
	require.NoError(t, err)

	// Verify file removed
	filePath := filepath.Join(tmpDir, "test1.dat")
	_, err = os.Stat(filePath)
	assert.True(t, os.IsNotExist(err))

	// Verify metadata removed
	_, err = manager.Retrieve("test1")
	assert.Error(t, err)

	// Stats
	stats := manager.Stats()
	assert.Equal(t, 0, stats.ItemCount)
	assert.Equal(t, int64(0), stats.CurrentSize)
}

func TestDiskOverflowManager_DiskFull(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 1000, // Very small
		TTLSeconds:  3600,
	})
	require.NoError(t, err)

	// Fill up disk
	data1 := bytes.Repeat([]byte("a"), 500)
	ref1 := &loomv1.DataReference{Id: "test1", Checksum: "abc"}
	err = manager.Store("test1", data1, ref1)
	require.NoError(t, err)

	data2 := bytes.Repeat([]byte("b"), 500)
	ref2 := &loomv1.DataReference{Id: "test2", Checksum: "def"}
	err = manager.Store("test2", data2, ref2)
	require.NoError(t, err)

	// This should fail - disk full
	data3 := bytes.Repeat([]byte("c"), 500)
	ref3 := &loomv1.DataReference{Id: "test3", Checksum: "ghi"}
	err = manager.Store("test3", data3, ref3)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "disk cache full")
}

func TestDiskOverflowManager_TTLCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 10 * 1024 * 1024,
		TTLSeconds:  1, // 1 second for testing
	})
	require.NoError(t, err)

	data := []byte("test data")
	ref := &loomv1.DataReference{
		Id:       "test1",
		Checksum: "abc123",
	}

	// Store
	err = manager.Store("test1", data, ref)
	require.NoError(t, err)

	// Wait for TTL to expire
	time.Sleep(2 * time.Second)

	// Trigger cleanup manually
	manager.mu.Lock()
	manager.cleanupExpired()
	manager.mu.Unlock()

	// Verify cleaned up
	_, err = manager.Retrieve("test1")
	assert.Error(t, err)

	stats := manager.Stats()
	assert.Equal(t, 0, stats.ItemCount)
}

func TestDiskOverflowManager_Promote(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 10 * 1024 * 1024,
		TTLSeconds:  3600,
	})
	require.NoError(t, err)

	data := []byte("promote test")
	ref := &loomv1.DataReference{
		Id:       "test1",
		Checksum: "abc123",
	}

	// Store
	err = manager.Store("test1", data, ref)
	require.NoError(t, err)

	// Promote (retrieve and delete)
	promoted, err := manager.Promote("test1")
	require.NoError(t, err)
	assert.Equal(t, data, promoted)

	// Verify deleted from disk
	_, err = manager.Retrieve("test1")
	assert.Error(t, err)

	stats := manager.Stats()
	assert.Equal(t, 0, stats.ItemCount)
}

func TestDiskOverflowManager_MultipleItems(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 10 * 1024 * 1024,
		TTLSeconds:  3600,
	})
	require.NoError(t, err)

	// Store multiple items
	numItems := 10
	for i := 0; i < numItems; i++ {
		data := []byte(string(rune('a' + i)))
		ref := &loomv1.DataReference{
			Id:       string(rune('a' + i)),
			Checksum: "checksum",
		}
		err = manager.Store(string(rune('a'+i)), data, ref)
		require.NoError(t, err)
	}

	stats := manager.Stats()
	assert.Equal(t, numItems, stats.ItemCount)

	// Retrieve all
	for i := 0; i < numItems; i++ {
		id := string(rune('a' + i))
		retrieved, err := manager.Retrieve(id)
		require.NoError(t, err)
		assert.Equal(t, []byte(id), retrieved)
	}

	// Delete all
	for i := 0; i < numItems; i++ {
		err = manager.Delete(string(rune('a' + i)))
		require.NoError(t, err)
	}

	stats = manager.Stats()
	assert.Equal(t, 0, stats.ItemCount)
}

func TestDiskOverflowManager_LargeData(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 50 * 1024 * 1024, // 50MB
		TTLSeconds:  3600,
	})
	require.NoError(t, err)

	// Store 10MB of data
	data := bytes.Repeat([]byte("large data"), 1024*1024) // ~10MB
	ref := &loomv1.DataReference{
		Id:       "large",
		Checksum: "checksum",
	}

	err = manager.Store("large", data, ref)
	require.NoError(t, err)

	// Retrieve and verify
	retrieved, err := manager.Retrieve("large")
	require.NoError(t, err)
	assert.Equal(t, len(data), len(retrieved))
	assert.Equal(t, data, retrieved)

	stats := manager.Stats()
	assert.Greater(t, stats.CurrentSize, int64(1024*1024))
}

func TestDiskOverflowManager_AccessTimeUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{
		CachePath:   tmpDir,
		MaxDiskSize: 10 * 1024 * 1024,
		TTLSeconds:  2, // 2 seconds
	})
	require.NoError(t, err)

	data := []byte("access time test")
	ref := &loomv1.DataReference{
		Id:       "test1",
		Checksum: "abc123",
	}

	// Store
	err = manager.Store("test1", data, ref)
	require.NoError(t, err)

	// Wait 1 second
	time.Sleep(1 * time.Second)

	// Access to update access time
	_, err = manager.Retrieve("test1")
	require.NoError(t, err)

	// Wait another 1.5 seconds (total 2.5 from store, but only 1.5 from last access)
	time.Sleep(1500 * time.Millisecond)

	// Trigger cleanup - should NOT remove because access time was updated
	manager.mu.Lock()
	manager.cleanupExpired()
	manager.mu.Unlock()

	// Verify still exists
	_, err = manager.Retrieve("test1")
	assert.NoError(t, err)
}

// TestDiskOverflowManager_CreatesDirOnFirstStore checks that opening the
// manager does not touch the disk. Every agent opens the global store, so a
// directory made at open time meant every test binary that built an agent
// created $LOOM_DATA_DIR/tool_results, the developer's real data dir included.
func TestDiskOverflowManager_CreatesDirOnFirstStore(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "data", "tool_results")
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{CachePath: cacheDir, TTLSeconds: 3600})
	require.NoError(t, err)

	_, err = os.Stat(cacheDir)
	assert.True(t, os.IsNotExist(err), "opening the manager should not create %s", cacheDir)

	require.NoError(t, manager.Store("first", []byte("spilled"), &loomv1.DataReference{Id: "first"}))
	info, err := os.Stat(cacheDir)
	require.NoError(t, err, "the first Store should create the directory")
	assert.True(t, info.IsDir())

	got, err := manager.Retrieve("first")
	require.NoError(t, err)
	assert.Equal(t, []byte("spilled"), got)
}

// TestDiskOverflowManager_StoreReportsUncreatableDir checks that a cache path
// that cannot be created fails the Store with a clear error, now that the
// directory is no longer made (and checked) when the manager opens.
func TestDiskOverflowManager_StoreReportsUncreatableDir(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{CachePath: filepath.Join(blocker, "tool_results")})
	require.NoError(t, err)

	err = manager.Store("id", []byte("data"), &loomv1.DataReference{Id: "id"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create cache directory")
}

// Files spilled by an earlier process are unreachable (the index is in
// memory) and used to stay on disk forever. The cleanup pass now removes
// unindexed <id>.dat files idle past the TTL, and keeps recent ones (a live
// process sharing the directory), indexed ones, and anything not named .dat.
func TestDiskOverflowManager_SweepsOrphansPastTTL(t *testing.T) {
	cacheDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{CachePath: cacheDir, TTLSeconds: 3600})
	require.NoError(t, err)

	old := time.Now().Add(-2 * time.Hour)
	write := func(name string, mtime time.Time) string {
		p := filepath.Join(cacheDir, name)
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
		require.NoError(t, os.Chtimes(p, mtime, mtime))
		return p
	}
	orphan := write("from-last-run.dat", old)
	recent := write("other-process.dat", time.Now())
	notOurs := write("notes.txt", old)

	require.NoError(t, manager.Store("live", []byte("data"), &loomv1.DataReference{Id: "live"}))
	live := filepath.Join(cacheDir, "live.dat")
	// Indexed and still within the TTL by access time, though its file is old.
	require.NoError(t, os.Chtimes(live, old, old))

	manager.mu.Lock()
	manager.cleanupExpired()
	manager.mu.Unlock()

	assert.NoFileExists(t, orphan, "unindexed file idle past the TTL is removed")
	assert.FileExists(t, recent, "recently written file may belong to a live process")
	assert.FileExists(t, notOurs, "only .dat files are touched")
	assert.FileExists(t, live, "indexed file is kept")
	got, err := manager.Retrieve("live")
	require.NoError(t, err)
	assert.Equal(t, []byte("data"), got)
}

// Retrieve refreshes the file's mtime, so another process's orphan sweep sees
// a file this process still reads as live.
func TestDiskOverflowManager_RetrieveTouchesFile(t *testing.T) {
	cacheDir := t.TempDir()
	manager, err := NewDiskOverflowManager(&DiskOverflowConfig{CachePath: cacheDir, TTLSeconds: 3600})
	require.NoError(t, err)
	require.NoError(t, manager.Store("id", []byte("data"), &loomv1.DataReference{Id: "id"}))
	p := filepath.Join(cacheDir, "id.dat")
	old := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(p, old, old))

	_, err = manager.Retrieve("id")
	require.NoError(t, err)
	info, err := os.Stat(p)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), info.ModTime(), time.Minute)

	// A second manager on the same directory (another process) keeps it.
	other, err := NewDiskOverflowManager(&DiskOverflowConfig{CachePath: cacheDir, TTLSeconds: 3600})
	require.NoError(t, err)
	other.mu.Lock()
	other.cleanupExpired()
	other.mu.Unlock()
	assert.FileExists(t, p)
}

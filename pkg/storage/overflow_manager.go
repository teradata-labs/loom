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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

const (
	// DefaultMaxDiskBytes is 10GB
	DefaultMaxDiskBytes = 10 * 1024 * 1024 * 1024
)

// getDefaultDiskCachePath returns the OS-appropriate default disk cache path.
func getDefaultDiskCachePath() string {
	return filepath.Join(os.TempDir(), "loom", "cache")
}

// DiskOverflowManager manages overflow data on disk.
type DiskOverflowManager struct {
	mu          sync.RWMutex
	cachePath   string
	dirReady    bool // cachePath exists; set by the first Store (guarded by mu)
	maxDiskSize int64
	currentSize int64
	metadata    map[string]*DiskMetadata
	ttl         time.Duration
}

// DiskMetadata tracks metadata for disk-stored data.
type DiskMetadata struct {
	ID          string
	FilePath    string
	Size        int64
	StoredAt    time.Time
	AccessedAt  time.Time
	Checksum    string
	ContentType string
	Compressed  bool
}

// DiskOverflowConfig configures the disk overflow manager.
type DiskOverflowConfig struct {
	CachePath   string
	MaxDiskSize int64
	TTLSeconds  int64
}

// NewDiskOverflowManager creates a new disk overflow manager.
func NewDiskOverflowManager(config *DiskOverflowConfig) (*DiskOverflowManager, error) {
	if config == nil {
		config = &DiskOverflowConfig{}
	}

	cachePath := config.CachePath
	if cachePath == "" {
		cachePath = getDefaultDiskCachePath()
	}

	maxDiskSize := config.MaxDiskSize
	if maxDiskSize <= 0 {
		maxDiskSize = DefaultMaxDiskBytes
	}

	ttl := time.Duration(config.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = DefaultTTLSeconds * time.Second
	}

	// The cache directory is created by the first Store, not here. Every
	// agent opens the global store, and most never spill to disk; creating
	// the directory up front made every process that built an agent, test
	// binaries included, create $LOOM_DATA_DIR/tool_results.

	manager := &DiskOverflowManager{
		cachePath:   cachePath,
		maxDiskSize: maxDiskSize,
		metadata:    make(map[string]*DiskMetadata),
		ttl:         ttl,
	}

	// Start cleanup goroutine
	go manager.cleanupLoop()

	return manager, nil
}

// Store stores data to disk.
func (d *DiskOverflowManager) Store(id string, data []byte, ref *loomv1.DataReference) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	// Check if we have space
	dataSize := int64(len(data))
	if d.currentSize+dataSize > d.maxDiskSize {
		// Try cleanup first
		d.cleanupExpired()
		if d.currentSize+dataSize > d.maxDiskSize {
			return fmt.Errorf("disk cache full: current=%d, need=%d, max=%d",
				d.currentSize, dataSize, d.maxDiskSize)
		}
	}

	if !d.dirReady {
		if err := os.MkdirAll(d.cachePath, 0750); err != nil {
			return fmt.Errorf("failed to create cache directory: %w", err)
		}
		d.dirReady = true
	}

	// Generate file path
	filePath := filepath.Join(d.cachePath, id+overflowFileSuffix)

	// Write to disk
	if err := os.WriteFile(filePath, data, 0600); err != nil {
		return fmt.Errorf("failed to write to disk: %w", err)
	}

	// Update metadata
	now := time.Now()
	d.metadata[id] = &DiskMetadata{
		ID:          id,
		FilePath:    filePath,
		Size:        dataSize,
		StoredAt:    now,
		AccessedAt:  now,
		Checksum:    ref.Checksum,
		ContentType: ref.ContentType,
		Compressed:  ref.Compressed,
	}
	d.currentSize += dataSize

	return nil
}

// Retrieve retrieves data from disk.
func (d *DiskOverflowManager) Retrieve(id string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	meta, exists := d.metadata[id]
	if !exists {
		return nil, fmt.Errorf("data not found on disk: %s", id)
	}

	// Read from disk
	data, err := os.ReadFile(meta.FilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read from disk: %w", err)
	}

	// Update access time. The file's mtime follows it, so another process
	// sharing the directory sees the file as live when it sweeps orphans.
	now := time.Now()
	meta.AccessedAt = now
	// #nosec G104 -- best effort: a stale mtime only makes an orphan sweep
	// elsewhere treat the file as idle since its last write
	_ = os.Chtimes(meta.FilePath, now, now)

	return data, nil
}

// Delete removes data from disk.
func (d *DiskOverflowManager) Delete(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	meta, exists := d.metadata[id]
	if !exists {
		return fmt.Errorf("data not found on disk: %s", id)
	}

	// Remove file
	if err := os.Remove(meta.FilePath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove file: %w", err)
	}

	// Update metadata
	delete(d.metadata, id)
	d.currentSize -= meta.Size

	return nil
}

// cleanupExpired removes expired data, and orphaned files idle past the TTL.
// Must be called with lock held.
func (d *DiskOverflowManager) cleanupExpired() {
	now := time.Now()
	defer d.sweepOrphans(now)
	toDelete := []string{}

	for id, meta := range d.metadata {
		if now.Sub(meta.AccessedAt) > d.ttl {
			toDelete = append(toDelete, id)
		}
	}

	for _, id := range toDelete {
		meta := d.metadata[id]
		// #nosec G104 -- best-effort cleanup of expired temp files
		_ = os.Remove(meta.FilePath)
		delete(d.metadata, id)
		d.currentSize -= meta.Size
	}
}

// overflowFileSuffix names the files Store writes: <id>.dat.
const overflowFileSuffix = ".dat"

// sweepOrphans removes <id>.dat files in the cache directory that this
// manager has no index entry for and that nobody has written or read for
// longer than the TTL. The index lives in memory, so every file spilled
// before a restart is unreachable afterwards; without the sweep those files
// stayed on disk forever, uncounted by the size cap. The TTL bound leaves
// alone files a live process sharing the directory still uses (Store writes
// and Retrieve touches their mtime). Only names ending in .dat are touched.
// Must be called with lock held.
func (d *DiskOverflowManager) sweepOrphans(now time.Time) {
	entries, err := os.ReadDir(d.cachePath)
	if err != nil {
		return // not created yet (no spill so far), or unreadable
	}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, overflowFileSuffix) {
			continue
		}
		if _, indexed := d.metadata[strings.TrimSuffix(name, overflowFileSuffix)]; indexed {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) <= d.ttl {
			continue
		}
		// #nosec G104 -- best-effort cleanup of unreachable overflow files
		_ = os.Remove(filepath.Join(d.cachePath, name))
	}
}

// cleanupLoop periodically removes expired data.
func (d *DiskOverflowManager) cleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		d.mu.Lock()
		d.cleanupExpired()
		d.mu.Unlock()
	}
}

// Stats returns statistics about the disk overflow manager.
func (d *DiskOverflowManager) Stats() DiskStats {
	d.mu.RLock()
	defer d.mu.RUnlock()

	return DiskStats{
		CurrentSize: d.currentSize,
		MaxSize:     d.maxDiskSize,
		ItemCount:   len(d.metadata),
	}
}

// DiskStats holds statistics about the disk overflow manager.
type DiskStats struct {
	CurrentSize int64
	MaxSize     int64
	ItemCount   int
}

// Promote retrieves data from disk and removes it (for promoting back to memory).
func (d *DiskOverflowManager) Promote(id string) ([]byte, error) {
	data, err := d.Retrieve(id)
	if err != nil {
		return nil, err
	}

	// Delete from disk after successful retrieval
	if err := d.Delete(id); err != nil {
		// Log but don't fail - we have the data
		return data, nil
	}

	return data, nil
}

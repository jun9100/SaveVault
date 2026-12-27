// SPDX-FileCopyrightText: Copyright 2026 Eden Emulator Project
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Objects younger than this are never collected, because a client may have uploaded a blob and
// not yet committed the snapshot that references it.
const garbageGracePeriod = time.Hour

func itoa(value int) string {
	return strconv.Itoa(value)
}

// prunableLocked lists the snapshots in a scope that the retention policy allows removing.
// The caller must hold s.mu.
func (s *server) prunableLocked(stored scope, now time.Time) []string {
	policy := s.settings.Retention
	if !policy.enabled() {
		return nil
	}
	var cutoff time.Time
	if policy.KeepDays > 0 {
		cutoff = now.AddDate(0, 0, -policy.KeepDays)
	}
	var removable []string
	for index, item := range stored.sortedSnapshots() {
		if item.ID == stored.Head || item.Pinned || item.Conflict {
			continue
		}
		withinCount := policy.KeepSnapshots > 0 && index < policy.KeepSnapshots
		withinAge := policy.KeepDays > 0 && item.CreatedAt.After(cutoff)
		if !withinCount && !withinAge {
			removable = append(removable, item.ID)
		}
	}
	return removable
}

// pruneScopeLocked applies the retention policy to one scope. Objects are left for the garbage
// collector. The caller must hold s.mu.
func (s *server) pruneScopeLocked(scopeID string, now time.Time) (int, error) {
	stored, ok := s.state.Scopes[scopeID]
	if !ok {
		return 0, nil
	}
	removable := s.prunableLocked(stored, now)
	if len(removable) == 0 {
		return 0, nil
	}
	nextScope := stored.clone()
	for _, id := range removable {
		delete(nextScope.Snapshots, id)
	}
	nextState := s.state.clone()
	nextState.Scopes[scopeID] = nextScope
	if err := s.persistState(nextState); err != nil {
		return 0, err
	}
	s.state = nextState
	return len(removable), nil
}

type pruneReport struct {
	DryRun           bool     `json:"dry_run"`
	Snapshots        int      `json:"snapshots"`
	Scopes           []string `json:"scopes"`
	Objects          int      `json:"objects"`
	Covers           int      `json:"covers,omitempty"`
	ReclaimedBytes   int64    `json:"reclaimed_bytes"`
	TemporaryRemoved int      `json:"temporary_removed"`

	SaveVaultVersions       int   `json:"savevault_versions,omitempty"`
	SaveVaultArchives       int   `json:"savevault_archives,omitempty"`
	SaveVaultFailed         int   `json:"savevault_failed,omitempty"`
	SaveVaultFreedBytes     int64 `json:"savevault_freed_bytes,omitempty"`
	SaveVaultOrphanArchives int   `json:"savevault_orphan_archives,omitempty"`
	SaveVaultOrphanBytes    int64 `json:"savevault_orphan_bytes,omitempty"`
	SaveVaultOrphansRemoved int   `json:"savevault_orphans_removed,omitempty"`
	SaveVaultHeadsRepaired  int   `json:"savevault_heads_repaired,omitempty"`
	TombstonesPurged       int   `json:"tombstones_purged,omitempty"`
}

// runMaintenance applies the retention policy and, for a real run, queues
// upstream cover fetches after all maintenance locks have been released.
func (s *server) runMaintenance(dryRun bool) (pruneReport, error) {
	report, err := s.runMaintenanceLocked(dryRun)
	if err == nil && !dryRun {
		s.queueMaintenanceCoverFetches()
	}
	return report, err
}

// runMaintenanceLocked applies the retention policy to every scope and then
// removes unreferenced objects. With dryRun set it only reports what would be
// removed.
func (s *server) runMaintenanceLocked(dryRun bool) (pruneReport, error) {
	s.maintaining.Lock()
	defer s.maintaining.Unlock()

	report := pruneReport{DryRun: dryRun, Scopes: []string{}}
	now := time.Now().UTC()

	// C6 SaveVault maintenance uses saveVaultMu/manageMu and records its own
	// event, so it runs before the Eden state lock below.
	saveVaultReport, err := s.runSaveVaultMaintenance(dryRun, now)
	if err != nil {
		return report, err
	}
	report.SaveVaultVersions = saveVaultReport.Versions
	report.SaveVaultArchives = saveVaultReport.Archives
	report.SaveVaultFailed = saveVaultReport.Failed
	report.SaveVaultFreedBytes = saveVaultReport.FreedBytes
	report.SaveVaultOrphanArchives = saveVaultReport.OrphanArchives
	report.SaveVaultOrphanBytes = saveVaultReport.OrphanBytes
	report.SaveVaultOrphansRemoved = saveVaultReport.OrphanRemoved
	report.TombstonesPurged = saveVaultReport.TombstonesPurged

	// A head whose archive vanished must never stay advertised: clients answer
	// 404 on download and cannot replace it without deleting the scope.
	if !dryRun {
		if repaired, err := s.repairSaveVaultHeads(); err != nil {
			slog.Warn("repair SaveVault heads", "error", err)
		} else {
			report.SaveVaultHeadsRepaired = repaired
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	referenced := make(map[string]struct{})
	nextState := s.state.clone()
	changed := false
	for scopeID, stored := range s.state.Scopes {
		removable := s.prunableLocked(stored, now)
		removed := make(map[string]struct{}, len(removable))
		for _, id := range removable {
			removed[id] = struct{}{}
		}
		for id, item := range stored.Snapshots {
			if _, gone := removed[id]; !gone {
				referenced[item.Blob] = struct{}{}
			}
		}
		if len(removable) == 0 {
			continue
		}
		report.Snapshots += len(removable)
		report.Scopes = append(report.Scopes, scopeID)
		if !dryRun {
			nextScope := stored.clone()
			for _, id := range removable {
				delete(nextScope.Snapshots, id)
			}
			nextState.Scopes[scopeID] = nextScope
			changed = true
		}
	}
	if changed {
		if err := s.persistState(nextState); err != nil {
			return report, err
		}
		s.state = nextState
	}

	objectsDir := filepath.Join(s.dataDir, "objects")
	err = filepath.WalkDir(objectsDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".upload-") {
			if now.Sub(info.ModTime()) > 24*time.Hour {
				report.TemporaryRemoved++
				if !dryRun {
					_ = os.Remove(path)
				}
			}
			return nil
		}
		if !validObjectID(name) {
			return nil
		}
		if _, ok := referenced[name]; ok || now.Sub(info.ModTime()) < garbageGracePeriod {
			return nil
		}
		report.Objects++
		report.ReclaimedBytes += info.Size()
		if !dryRun {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	tempDirs := []string{
		s.saveVaultNativeDirectory(),
		s.saveVaultDirectory(),
		s.chunksRoot(),
		filepath.Join(s.dataDir, saveVaultMetaDirectoryName, "covers"),
	}
	for _, tempDir := range tempDirs {
		_ = filepath.WalkDir(tempDir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return nil
			}
			if !isStagingTempFile(entry.Name()) {
				return nil
			}
			info, err := entry.Info()
			if err != nil || now.Sub(info.ModTime()) <= 24*time.Hour {
				return nil
			}
			report.TemporaryRemoved++
			if !dryRun {
				_ = os.Remove(path)
			}
			return nil
		})
	}
	covers, err := s.removeUnreferencedSaveVaultCovers(now, dryRun)
	if err != nil {
		return report, err
	}
	report.Covers = covers
	if !dryRun && (report.Snapshots > 0 || report.Objects > 0 || report.Covers > 0 || report.TemporaryRemoved > 0) {
		s.reconcileUsedBytes()
		s.recordEventLocked(event{Kind: eventPrune, Detail: "removed " + itoa(report.Snapshots) +
			" snapshots, " + itoa(report.Objects) + " objects, " + itoa(report.Covers) +
			" covers, " + formatBytes(report.ReclaimedBytes)})
	}
	return report, nil
}

func isStagingTempFile(name string) bool {
	return strings.HasPrefix(name, ".upload-") ||
		strings.HasPrefix(name, ".assemble-") ||
		strings.HasPrefix(name, ".chunk-") ||
		strings.HasPrefix(name, ".cover-")
}

// maintenanceLoop periodically applies retention and collects garbage until ctx is cancelled.
func (s *server) maintenanceLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			report, err := s.runMaintenance(false)
			if err != nil {
				slog.Warn("scheduled maintenance", "error", err)
				continue
			}
			if report.Snapshots > 0 || report.Objects > 0 || report.Covers > 0 ||
				report.SaveVaultVersions > 0 || report.SaveVaultArchives > 0 || report.SaveVaultOrphansRemoved > 0 {
				slog.Info("scheduled maintenance", "snapshots", report.Snapshots,
					"objects", report.Objects, "covers", report.Covers, "reclaimed_bytes", report.ReclaimedBytes,
					"savevault_versions", report.SaveVaultVersions, "savevault_archives", report.SaveVaultArchives,
					"savevault_orphans", report.SaveVaultOrphansRemoved)
			}
		}
	}
}

type verifyProblem struct {
	Blob      string   `json:"blob,omitempty"`
	Problem   string   `json:"problem"`
	Scopes    []string `json:"scopes"`
	Snapshots []string `json:"snapshots"`
	// SaveVault (SaveVault) archives are named rather than content-addressed:
	// Type is the native namespace and Archive the file name.
	Type    string `json:"type,omitempty"`
	Archive string `json:"archive,omitempty"`
}

type verifyReport struct {
	Objects  int             `json:"objects"`
	Bytes    int64           `json:"bytes"`
	Duration float64         `json:"duration_seconds"`
	Problems []verifyProblem `json:"problems"`
}

var errVerifyRunning = errors.New("verification already running")

// verifyObjects rehashes every referenced object. Hashing happens without holding s.mu so sync
// traffic is not blocked.
func (s *server) verifyObjects(ctx context.Context) (verifyReport, error) {
	if !s.verifying.TryLock() {
		return verifyReport{}, errVerifyRunning
	}
	defer s.verifying.Unlock()

	started := time.Now()
	type reference struct{ scopes, snapshots []string }
	references := make(map[string]*reference)
	s.mu.Lock()
	for scopeID, stored := range s.state.Scopes {
		for _, item := range stored.Snapshots {
			entry := references[item.Blob]
			if entry == nil {
				entry = &reference{}
				references[item.Blob] = entry
			}
			entry.scopes = appendUnique(entry.scopes, scopeID)
			entry.snapshots = append(entry.snapshots, item.ID)
		}
	}
	s.mu.Unlock()

	report := verifyReport{Problems: []verifyProblem{}}
	buffer := make([]byte, 1024*1024)
	for blob, entry := range references {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		problem := ""
		file, err := os.Open(s.objectPath(blob))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			problem = "missing"
		case err != nil:
			problem = "unreadable"
		default:
			hash := sha256.New()
			written, copyErr := io.CopyBuffer(hash, file, buffer)
			_ = file.Close()
			report.Objects++
			report.Bytes += written
			if copyErr != nil {
				problem = "unreadable"
			} else if hex.EncodeToString(hash.Sum(nil)) != blob {
				problem = "corrupt"
			}
		}
		if problem != "" {
			report.Problems = append(report.Problems, verifyProblem{
				Blob: blob, Problem: problem, Scopes: entry.scopes, Snapshots: entry.snapshots,
			})
		}
	}
	if err := s.verifySaveVaultArchives(ctx, &report, buffer); err != nil {
		return report, err
	}
	report.Duration = time.Since(started).Seconds()

	s.mu.Lock()
	detail := "checked " + itoa(report.Objects) + " objects, " + itoa(len(report.Problems)) + " problems"
	s.recordEventLocked(event{Kind: eventVerify, Detail: detail})
	s.mu.Unlock()
	return report, nil
}

// verifySaveVaultArchives re-hashes every SaveVault archive referenced by a
// native scope snapshot or retained conflict and compares it with the content
// digest the server accepted it under.
func (s *server) verifySaveVaultArchives(ctx context.Context, report *verifyReport, buffer []byte) error {
	type reference struct {
		kind, archive, digest string
		scopes, snapshots     []string
	}
	references := make(map[string]*reference)
	s.saveVaultMu.Lock()
	for key, stored := range s.saveVaultState.Scopes {
		kind, gameID, _ := strings.Cut(key, "\x00")
		for _, item := range stored.Snapshots {
			id := kind + "/" + item.Archive
			entry := references[id]
			if entry == nil {
				entry = &reference{kind: kind, archive: item.Archive, digest: item.ContentDigest}
				references[id] = entry
			}
			entry.scopes = appendUnique(entry.scopes, kind+"/"+gameID)
			entry.snapshots = append(entry.snapshots, item.ID)
		}
	}
	s.saveVaultMu.Unlock()

	for _, entry := range references {
		if err := ctx.Err(); err != nil {
			return err
		}
		problem := ""
		path, ok := s.saveVaultPath(entry.kind, entry.archive)
		var file *os.File
		var err error
		if ok {
			file, err = os.Open(path)
		}
		switch {
		case !ok:
			problem = "unreadable"
		case errors.Is(err, fs.ErrNotExist):
			problem = "missing"
		case err != nil:
			problem = "unreadable"
		default:
			hash := sha256.New()
			written, copyErr := io.CopyBuffer(hash, file, buffer)
			_ = file.Close()
			report.Objects++
			report.Bytes += written
			if copyErr != nil {
				problem = "unreadable"
			} else if hex.EncodeToString(hash.Sum(nil)) != entry.digest {
				problem = "corrupt"
			}
		}
		if problem != "" {
			report.Problems = append(report.Problems, verifyProblem{
				Problem: problem, Scopes: entry.scopes, Snapshots: entry.snapshots, Type: entry.kind, Archive: entry.archive,
			})
		}
	}
	return nil
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

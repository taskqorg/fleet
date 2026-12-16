package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

const fleetPackPrefix = "fleet/prod/"

type fleetPackInventoryEntry struct {
	Key    string `json:"key"`
	Bytes  int64  `json:"bytes"`
	Reason string `json:"reason"`
}

type fleetPackInventory struct {
	StoreID           string                    `json:"storeId"`
	ObservedAt        time.Time                 `json:"observedAt"`
	BackupEvidence    string                    `json:"backupEvidence"`
	BackupTrees       []string                  `json:"backupTrees"`
	ListedCount       int64                     `json:"listedCount"`
	ListedBytes       int64                     `json:"listedBytes"`
	CandidateCount    int64                     `json:"candidateCount"`
	CandidateBytes    int64                     `json:"candidateBytes"`
	UnidentifiedCount int64                     `json:"unidentifiedCount"`
	UnidentifiedBytes int64                     `json:"unidentifiedBytes"`
	Packs             []fleetPackInventoryEntry `json:"packs"`
}

type fleetPackBackups struct {
	root    *os.Root
	trees   []string
	oldest  time.Time
	unknown string
}

func readFleetPackBackups(root *os.Root) fleetPackBackups {
	result := fleetPackBackups{root: root}
	days, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		result.unknown = "dated Garage backups unreadable"
		return result
	}
	for _, entry := range days {
		day, err := time.Parse(time.DateOnly, entry.Name())
		if err != nil {
			continue
		}
		tree := filepath.Join(entry.Name(), "garage", "fleet")
		stat, err := root.Lstat(tree)
		garage, dirErr := root.Lstat(filepath.Join(entry.Name(), "garage"))
		if !entry.IsDir() || err != nil || dirErr != nil || !stat.IsDir() || !garage.IsDir() {
			result.unknown = "dated Garage backup missing or unreadable"
			continue
		}
		result.trees = append(result.trees, tree)
		if result.oldest.IsZero() || day.Before(result.oldest) {
			result.oldest = day
		}
	}
	if len(result.trees) == 0 {
		result.unknown = "no readable dated Garage backup"
	}
	nightly, err := fs.ReadDir(root.FS(), "daily")
	dumps := 0
	for _, entry := range nightly {
		day, err := time.Parse("fleet-20060102.dump", entry.Name())
		if err != nil {
			continue
		}
		if !entry.Type().IsRegular() {
			result.unknown = "nightly PostgreSQL backup unreadable"
			continue
		}
		dumps++
		if result.oldest.IsZero() || day.Before(result.oldest) {
			result.oldest = day
		}
	}
	if err != nil || dumps == 0 {
		result.unknown = "nightly PostgreSQL backup evidence unavailable"
	}
	predeploy, err := fs.ReadDir(root.FS(), "pre-deploy")
	if err != nil {
		result.unknown = "pre-deploy PostgreSQL backup evidence unavailable"
	}
	for _, entry := range predeploy {
		if strings.HasSuffix(entry.Name(), ".dump") {
			result.unknown = "pre-deploy PostgreSQL backup references unverified"
			break
		}
	}
	return result
}

func (b *fleetPackBackups) confirmGarageRestores(records [][]byte) {
	proved := map[string]bool{}
	for _, raw := range records {
		var receipt struct {
			Detail string `json:"detail"`
		}
		if json.Unmarshal(raw, &receipt) == nil {
			if first, _, ok := strings.Cut(receipt.Detail, " "); ok {
				tree, ok := strings.CutPrefix(first, "tree=")
				proved[tree] = ok
			}
		}
	}
	for _, tree := range b.trees {
		if !proved[tree] {
			b.unknown = "dated Garage backup restore proof unavailable"
			return
		}
	}
}

func (b fleetPackBackups) disposition(key string, row db.FleetPackRetentionRootsRow) string {
	if row.Retained {
		return "keep: retained artifact, task, execution or recovery reference"
	}
	if b.unknown != "" || b.root == nil || !row.DeletedAt.Valid {
		return "keep: backup or reference evidence unknown"
	}
	if !row.DeletedAt.Time.Before(b.oldest) {
		return "keep: D6 restore point predates retirement"
	}
	for _, tree := range b.trees {
		dated, err := b.root.OpenRoot(tree)
		if err != nil {
			return "keep: backup tree unavailable"
		}
		_, err = dated.Lstat(key)
		dated.Close()
		if !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return "keep: backup lookup failed"
			}
			return "keep: present in dated Garage backup"
		}
	}
	return "candidate: no retained references or D6 dependency observed"
}

func (v *fleetPackInventory) observe(object s3InventoryObject, roots map[string]db.FleetPackRetentionRootsRow, backups fleetPackBackups) {
	v.ListedCount++
	v.ListedBytes += object.Size
	hash := strings.TrimPrefix(object.Key, fleetPackPrefix)
	root, known := roots[hash]
	if !known {
		v.UnidentifiedCount++
		v.UnidentifiedBytes += object.Size
		return
	}
	reason := backups.disposition(object.Key, root)
	if strings.HasPrefix(reason, "candidate:") {
		v.CandidateCount++
		v.CandidateBytes += object.Size
	}
	v.Packs = append(v.Packs, fleetPackInventoryEntry{Key: object.Key, Bytes: object.Size, Reason: reason})
}

func init() { op("fleet_pack_retention_preview", fleetPackRetentionPreview) }

func fleetPackRetentionPreview(q *Request, req *contract.FleetPackRetentionPreviewRequest) (contract.FleetPackRetentionPreviewReply, error) {
	var out contract.FleetPackRetentionPreviewReply
	if err := operatorOnly(q); err != nil {
		return out, err
	}
	if req.ExecutionId == "" || (q.agent != "" && q.agent != "execution:"+req.ExecutionId) {
		return out, fail(403, "Preview must be retained by its owning execution")
	}
	backups := fleetPackBackups{unknown: "PDS18 backup root unavailable"}
	if root, err := os.OpenRoot("/backup/fleet"); err == nil {
		defer root.Close()
		backups = readFleetPackBackups(root)
	}
	var execution agentExecution
	var garage *StoreRow
	var roots map[string]db.FleetPackRetentionRootsRow
	err := q.app.store.Read(q.ctx(), q, func(read *Request) error {
		var err error
		execution, err = getExecution(read, req.ExecutionId)
		if err != nil {
			return err
		}
		if execution.ProjectID != "fleet" {
			return fail(403, "Preview requires a Fleet project execution")
		}
		stores, err := storeList(read.ctx(), read.app)
		if err != nil {
			return err
		}
		for i := range stores {
			s := &stores[i]
			if s.HostID == projectpublisher.Executor && s.Bucket == "fleet" {
				if garage != nil || s.State == "unreachable" {
					return fail(503, "PDS18 Garage store unavailable or ambiguous")
				}
				garage = s
			}
		}
		if garage == nil {
			return fail(503, "PDS18 Garage store unavailable")
		}
		if len(backups.trees) != 0 {
			proofs, err := read.db().FleetGarageRestoreProofs(read.ctx(), backups.oldest)
			if err != nil {
				return err
			}
			backups.confirmGarageRestores(proofs)
		}
		// A missing row cannot prove an object is disposable. Include tombstoned owners in the joined snapshot.
		if err := showDeleted(read); err != nil {
			return err
		}
		rows, err := unscoped(read, func() ([]db.FleetPackRetentionRootsRow, error) {
			return read.db().FleetPackRetentionRoots(read.ctx(), projectpublisher.PackMediaType)
		})
		roots = make(map[string]db.FleetPackRetentionRootsRow, len(rows))
		for _, row := range rows {
			roots[row.ContentHash] = row
		}
		return err
	})
	if err != nil {
		return out, err
	}
	s3, err := s3For(garage, true)
	if err != nil {
		return out, fail(503, "PDS18 Garage inventory unavailable")
	}
	report := fleetPackInventory{
		StoreID: garage.ID, ObservedAt: time.Now().UTC(), BackupEvidence: firstString(backups.unknown, "dated backup trees read"),
		BackupTrees: nonNilStrs(backups.trees), Packs: []fleetPackInventoryEntry{},
	}
	if err := s3.listInventory(q.ctx(), garage.Bucket, fleetPackPrefix, func(object s3InventoryObject) {
		report.observe(object, roots, backups)
	}); err != nil {
		return out, fail(503, "PDS18 Garage inventory incomplete")
	}
	slices.SortFunc(report.Packs, func(a, b fleetPackInventoryEntry) int { return cmp.Compare(a.Key, b.Key) })
	id, hash, err := saveTaskObject(q.ctx(), q.app, ptr("fleet"), optStr(execution.TaskID), "prod", execution.ID,
		"fleet-pack-retention-preview.json", jsonBytes(report), "application/json")
	return contract.FleetPackRetentionPreviewReply{
		ArtifactId: id, Sha256: hash, CandidateCount: report.CandidateCount, CandidateBytes: report.CandidateBytes,
		BackupEvidence: report.BackupEvidence,
	}, err
}

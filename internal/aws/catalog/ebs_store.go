package catalog

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Amazon EBS volumes, snapshots and their blocks. This file is their only
// writer, with ebs_protection.go for what protects a snapshot. The EC2 Query API
// (internal/aws/ec2_volumes.go and ebs_ec2.go), the EBS direct APIs
// (ebs_direct.go), Amazon Data Lifecycle Manager and the source servers of
// AWS Elastic Disaster Recovery and AWS Transform MGN (source_servers.go) call
// it inside their own transaction, so a snapshot is the same resource whichever
// API made it.
//
// A block's content is stored once, under its SHA-256 checksum, and volumes
// and snapshots map block indexes to it. A volume made from a snapshot, a
// snapshot of that volume and a copy therefore hold the same bytes without
// copying them, and content that nothing maps any more is deleted.

// Simulator limits of one team. None of them is an AWS quota.
const (
	EBSVolumeLimit   = 100
	EBSSnapshotLimit = 500
	ebsMappedBlocks  = 128 // written blocks of one snapshot or volume
	ebsStoredBlocks  = 64  // different block contents, 32 MiB
	EBSTagLimit      = 50
)

const (
	EBSBlockBytes   = 512 << 10
	ebsBlocksPerGiB = 1 << 30 / EBSBlockBytes
	ebsTokenHeld    = time.Hour
	ebsAccount      = "000000000000"
	// ebsArbitraryVolume is the documented kind of volume ID that a snapshot
	// reports when no volume of this Region is its source.
	ebsArbitraryVolume = "vol-ffffffff"
)

// States of a snapshot. A volume is always available: nothing can attach it.
const (
	EBSPending   = "pending"
	EBSCompleted = "completed"
	EBSError     = "error"
)

const ebsSchema = `
CREATE TABLE IF NOT EXISTS aws_ebs_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, kind TEXT NOT NULL CHECK(kind IN ('volume','snapshot')),
 region TEXT NOT NULL, token TEXT, request TEXT NOT NULL, document TEXT NOT NULL, UNIQUE(kind, region, token));
CREATE TABLE IF NOT EXISTS aws_ebs_blocks(
 checksum BLOB PRIMARY KEY CHECK(length(checksum)=32), data BLOB NOT NULL CHECK(length(data)=524288));
CREATE TABLE IF NOT EXISTS aws_ebs_block_map(
 owner TEXT NOT NULL REFERENCES aws_ebs_resources(id) ON DELETE CASCADE, block INTEGER NOT NULL CHECK(block>=0),
 checksum BLOB NOT NULL REFERENCES aws_ebs_blocks(checksum) ON DELETE RESTRICT, changed INTEGER NOT NULL,
 PRIMARY KEY(owner, block)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_ebs_block_map_checksum ON aws_ebs_block_map(checksum);
CREATE TABLE IF NOT EXISTS aws_ebs_public_access(region TEXT PRIMARY KEY, state TEXT NOT NULL);`

// InitEBSStorage creates the tables on open, also in an existing database.
func InitEBSStorage(db *sql.DB) error { _, err := db.Exec(ebsSchema); return err }

// EBSFailure is a refusal with the error code the Amazon EC2 API documents.
type EBSFailure struct{ Code, Message string }

func (f *EBSFailure) Error() string { return f.Code + ": " + f.Message }

func ebsRefuse(code, format string, args ...any) error {
	return &EBSFailure{code, fmt.Sprintf(format, args...)}
}

// EBSVolume is the stored document of a volume. Lineage names the volume or
// snapshot its blocks descend from: two snapshots are comparable only when
// they share it.
type EBSVolume struct {
	Seq        int64  `json:"-"`
	ID         string `json:"-"`
	Region     string `json:"-"`
	Zone       string
	Type       string
	SizeGiB    int64
	IOPS       int64  `json:",omitempty"`
	Throughput int64  `json:",omitempty"`
	SnapshotID string `json:",omitempty"`
	// SourceVolumeID is the volume that CopyVolumes copied.
	SourceVolumeID string `json:",omitempty"`
	Lineage        string
	Created        time.Time
	Tags           map[string]string
	AutoEnableIO   bool             `json:",omitempty"`
	Modified       *EBSModification `json:",omitempty"`
	Bin            *EBSBin          `json:",omitempty"`
}

// EBSModification is the last ModifyVolume of a volume: when it was, and the
// settings before it. The volume itself has the target settings.
type EBSModification struct {
	At                        time.Time
	Type                      string
	SizeGiB, IOPS, Throughput int64
}

// EBSSnapshot is the stored document of a snapshot.
type EBSSnapshot struct {
	Seq         int64  `json:"-"` // creation order
	ID          string `json:"-"`
	Region      string `json:"-"`
	VolumeID    string
	ParentID    string `json:",omitempty"`
	Description string `json:",omitempty"`
	SizeGiB     int64
	State       string
	Copied      bool `json:",omitempty"`
	Lineage     string
	Started     time.Time
	Completed   time.Time
	// Deadline ends a pending snapshot that receives no further block.
	Deadline time.Time
	Timeout  time.Duration `json:",omitempty"`
	Tags     map[string]string
	// Shared holds the accounts that may create volumes, and "all".
	Shared  []string    `json:",omitempty"`
	Lock    *EBSLock    `json:",omitempty"`
	Tiering *EBSTiering `json:",omitempty"`
	Bin     *EBSBin     `json:",omitempty"`
	// Released marks a snapshot that its lifecycle policy no longer manages.
	Released bool `json:",omitempty"`
	// Blocks counts the written blocks, also those of a parent.
	Blocks int64 `json:"-"`
	// The clock decides these: the lock state or "", the tier, and the end of a
	// temporary restore.
	LockState     string    `json:"-"`
	StorageTier   string    `json:"-"`
	RestoreExpiry time.Time `json:"-"`
}

type ebsDocument interface{ EBSVolume | EBSSnapshot }

// ebsRecord is one stored row of either kind.
type ebsRecord struct {
	seq                  int64
	id, region, document string
}

func (r ebsRecord) volume() (v EBSVolume, err error) {
	err = json.Unmarshal([]byte(r.document), &v)
	v.Seq, v.ID, v.Region = r.seq, r.id, r.region
	return v, err
}

func (r ebsRecord) snapshot(now time.Time) (s EBSSnapshot, err error) {
	err = json.Unmarshal([]byte(r.document), &s)
	s.Seq, s.ID, s.Region = r.seq, r.id, r.region
	// The documented Timeout: no process has to wait for it.
	if s.State == EBSPending && !now.Before(s.Deadline) {
		s.State = EBSError
	}
	s.LockState = s.lockState(now)
	s.StorageTier, s.RestoreExpiry = s.Tiering.at(now)
	return s, err
}

// NewEBSID returns a fresh identifier with the prefix vol- or snap-.
func NewEBSID(kind string) string {
	raw := make([]byte, 9)
	rand.Read(raw) // crypto/rand.Read always fills the buffer and never fails.
	return map[string]string{"volume": "vol-", "snapshot": "snap-"}[kind] + hex.EncodeToString(raw)[:17]
}

// EBSARN is the IAM resource of a volume or snapshot. A snapshot ARN has no
// account, as the service authorization reference defines it.
func EBSARN(kind, region, id string) string {
	account := ebsAccount
	if kind == "snapshot" {
		account = ""
	}
	return "arn:aws:ec2:" + region + ":" + account + ":" + kind + "/" + id
}

func ebsMissing(kind, id string) error {
	if kind == "volume" {
		return ebsRefuse("InvalidVolume.NotFound", "The volume '%s' does not exist.", id)
	}
	return ebsRefuse("InvalidSnapshot.NotFound", "The snapshot '%s' does not exist.", id)
}

// ebsPlace tells whether a reader looks for resources in use or in the Recycle
// Bin. Every reader names one, so what is in the bin cannot be used.
type ebsPlace struct {
	where string
	args  []any
}

var ebsInUse = ebsPlace{where: " AND json_extract(document,'$.Bin') IS NULL"}

// ebsInBin holds what Recycle Bin retains: after the exit time it is gone.
func ebsInBin(now time.Time) ebsPlace {
	return ebsPlace{" AND json_extract(document,'$.Bin.Exit')>?", []any{now.UnixMilli()}}
}

func ebsFind(db querier, place ebsPlace, kind, region, id string) (ebsRecord, error) {
	r := ebsRecord{id: id, region: region}
	err := db.QueryRow("SELECT seq, document FROM aws_ebs_resources WHERE id=? AND kind=? AND region=?"+place.where, append([]any{id, kind, region}, place.args...)...).Scan(&r.seq, &r.document)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ebsMissing(kind, id)
	}
	return r, err
}

func ebsList(db querier, place ebsPlace, kind, region string, each func(ebsRecord) error) error {
	rows, err := db.Query("SELECT seq, id, document FROM aws_ebs_resources WHERE kind=? AND region=?"+place.where+" ORDER BY seq", append([]any{kind, region}, place.args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		r := ebsRecord{region: region}
		if err := rows.Scan(&r.seq, &r.id, &r.document); err != nil {
			return err
		}
		if err := each(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// EBSVolumes returns the volumes of a Region in creation order.
func EBSVolumes(db querier, region string) ([]EBSVolume, error) {
	return ebsVolumes(db, ebsInUse, region)
}

func ebsVolumes(db querier, place ebsPlace, region string) (out []EBSVolume, err error) {
	err = ebsList(db, place, "volume", region, func(r ebsRecord) error {
		v, err := r.volume()
		out = append(out, v)
		return err
	})
	return out, err
}

// EBSSnapshots returns the snapshots of a Region in creation order.
func EBSSnapshots(db querier, region string, now time.Time) ([]EBSSnapshot, error) {
	return ebsSnapshots(db, ebsInUse, region, now)
}

func ebsSnapshots(db querier, place ebsPlace, region string, now time.Time) (out []EBSSnapshot, err error) {
	written := map[string]int64{}
	rows, err := db.Query("SELECT owner, count(*) FROM aws_ebs_block_map GROUP BY owner")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var owner string
		var blocks int64
		if err := rows.Scan(&owner, &blocks); err != nil {
			rows.Close()
			return nil, err
		}
		written[owner] = blocks
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	err = ebsList(db, place, "snapshot", region, func(r ebsRecord) error {
		s, err := r.snapshot(now)
		s.Blocks = written[s.ID]
		out = append(out, s)
		return err
	})
	return out, err
}

func ebsSnapshot(db querier, region, id string, now time.Time) (EBSSnapshot, error) {
	r, err := ebsFind(db, ebsInUse, "snapshot", region, id)
	if err != nil {
		return EBSSnapshot{}, err
	}
	return r.snapshot(now)
}

// ebsUsable returns a snapshot whose blocks can be read: a completed one that
// is not in the archive tier.
func ebsUsable(db querier, region, id string, now time.Time) (EBSSnapshot, error) {
	s, err := ebsSnapshot(db, region, id, now)
	if err == nil && s.State != EBSCompleted {
		err = ebsRefuse("IncorrectState", "The snapshot '%s' is %s, not completed.", id, s.State)
	} else if err == nil && s.StorageTier == ebsArchive {
		err = ebsRefuse("IncorrectState", "The snapshot '%s' is archived; restore it with RestoreSnapshotTier first.", id)
	}
	return s, err
}

func ebsVolume(db querier, region, id string) (EBSVolume, error) {
	r, err := ebsFind(db, ebsInUse, "volume", region, id)
	if err != nil {
		return EBSVolume{}, err
	}
	return r.volume()
}

// ebsReplay answers an idempotent retry: the resource an earlier request with
// this client token created, or an error when that request differed. request
// describes everything the caller asked for.
func ebsReplay(tx *sql.Tx, kind, region, token string, request []byte) (string, error) {
	var id, before string
	err := tx.QueryRow("SELECT id, request FROM aws_ebs_resources WHERE kind=? AND region=? AND token=?", kind, region, token).Scan(&id, &before)
	if errors.Is(err, sql.ErrNoRows) || token == "" {
		return "", nil
	}
	if err == nil && before != ebsDigest(request) {
		return "", ebsRefuse("IdempotentParameterMismatch", "The client token was used by an earlier request with other parameters.")
	}
	return id, err
}

func ebsDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ebsInsert stores a new resource and maps the blocks of from to it. What is in
// the Recycle Bin counts towards the limits, as AWS documents for volumes.
func ebsInsert[T ebsDocument](tx *sql.Tx, now time.Time, kind, region, id, token string, request []byte, document T, from string) error {
	if err := ebsSweep(tx, now); err != nil {
		return err
	}
	limit, code := EBSVolumeLimit, "VolumeLimitExceeded"
	if kind == "snapshot" {
		limit, code = EBSSnapshotLimit, "SnapshotLimitExceeded"
	}
	var held int
	if err := tx.QueryRow("SELECT count(*) FROM aws_ebs_resources WHERE kind=?", kind).Scan(&held); err != nil {
		return err
	}
	if held >= limit {
		return ebsRefuse(code, "The simulator holds at most %d EBS %ss per team, with those in the Recycle Bin.", limit, kind)
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO aws_ebs_resources(id,kind,region,token,request,document) VALUES(?,?,?,?,?,?)",
		id, kind, region, sql.NullString{String: token, Valid: token != ""}, ebsDigest(request), string(raw)); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO aws_ebs_block_map(owner,block,checksum,changed) SELECT ?,block,checksum,0 FROM aws_ebs_block_map WHERE owner=?", id, from)
	return err
}

func ebsUpdate[T ebsDocument](tx *sql.Tx, id string, document T) error {
	raw, err := json.Marshal(document)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_ebs_resources SET document=? WHERE id=?", string(raw), id))
}

// ebsSweep deletes what has left the Recycle Bin, and then the block content
// that no volume or snapshot maps. Every change that adds or removes something
// runs it, so no background work is needed.
func ebsSweep(tx *sql.Tx, now time.Time) error {
	if _, err := tx.Exec("DELETE FROM aws_ebs_resources WHERE json_extract(document,'$.Bin.Exit')<=?", now.UnixMilli()); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM aws_ebs_blocks WHERE NOT EXISTS(SELECT 1 FROM aws_ebs_block_map m WHERE m.checksum=aws_ebs_blocks.checksum)")
	return err
}

// ebsVolumeRules are the documented sizes in GiB and provisioned IOPS and
// throughput of each volume type. A zero range means that the setting does
// not exist for the type.
var ebsVolumeRules = map[string]struct {
	size, iops, throughput [2]int64
	defaultIOPS, perGiB    int64
}{
	"standard": {size: [2]int64{1, 1024}},
	"gp2":      {size: [2]int64{1, 16384}},
	"gp3":      {size: [2]int64{1, 65536}, iops: [2]int64{3000, 80000}, throughput: [2]int64{125, 2000}, defaultIOPS: 3000, perGiB: 500},
	"io1":      {size: [2]int64{4, 16384}, iops: [2]int64{100, 64000}, perGiB: 50},
	"io2":      {size: [2]int64{4, 65536}, iops: [2]int64{100, 256000}, perGiB: 1000},
	"st1":      {size: [2]int64{125, 16384}},
	"sc1":      {size: [2]int64{125, 16384}},
}

// settle checks the performance settings and fills the documented defaults.
func (v *EBSVolume) settle() error {
	rule, known := ebsVolumeRules[v.Type]
	if !known {
		return ebsRefuse("UnknownVolumeType", "The volume type must be one of gp2, gp3, io1, io2, sc1, st1 and standard.")
	}
	if v.SizeGiB < rule.size[0] || v.SizeGiB > rule.size[1] {
		return ebsRefuse("InvalidParameterValue", "A %s volume has a size of %d to %d GiB.", v.Type, rule.size[0], rule.size[1])
	}
	if rule.iops[1] == 0 && v.IOPS != 0 {
		return ebsRefuse("InvalidParameterCombination", "Iops is not supported for %s volumes.", v.Type)
	}
	if rule.throughput[1] == 0 && v.Throughput != 0 {
		return ebsRefuse("InvalidParameterCombination", "Throughput is not supported for %s volumes.", v.Type)
	}
	if v.IOPS == 0 {
		v.IOPS = rule.defaultIOPS
	}
	if v.Throughput == 0 {
		v.Throughput = rule.throughput[0]
	}
	if rule.iops[1] == 0 {
		return nil
	}
	if v.IOPS == 0 {
		return ebsRefuse("MissingParameter", "Iops is required for %s volumes.", v.Type)
	}
	// The baseline of gp3 is available at every size.
	if v.IOPS < rule.iops[0] || v.IOPS > rule.iops[1] || v.IOPS > rule.defaultIOPS && v.IOPS > rule.perGiB*v.SizeGiB {
		return ebsRefuse("InvalidParameterValue", "A %s volume of %d GiB provisions %d to %d IOPS.", v.Type, v.SizeGiB, rule.iops[0], max(rule.defaultIOPS, min(rule.iops[1], rule.perGiB*v.SizeGiB)))
	}
	if v.Throughput < rule.throughput[0] || v.Throughput > rule.throughput[1] || v.Throughput*4 > v.IOPS {
		return ebsRefuse("InvalidParameterValue", "Throughput is %d to %d MiB/s and at most 0.25 MiB/s per provisioned IOPS.", rule.throughput[0], rule.throughput[1])
	}
	return nil
}

// PerformanceIOPS is the rate a description reports: provisioned IOPS, or the
// documented baseline of a gp2 volume.
func (v EBSVolume) PerformanceIOPS() int64 {
	if v.Type == "gp2" {
		return min(max(3*v.SizeGiB, 100), 16000)
	}
	return v.IOPS
}

// CreateEBSVolume stores v, whose ID the caller chose and authorized. With a
// SnapshotID the volume holds the blocks of that snapshot, and with a
// SourceVolumeID those of that volume, in the same zone. No document says that
// the snapshots of a volume and of its copy can be compared, so a copy starts
// its own lineage.
func CreateEBSVolume(tx *sql.Tx, now time.Time, v EBSVolume, token string) (EBSVolume, error) {
	request, err := json.Marshal(v)
	if err != nil {
		return v, err
	}
	if id, err := ebsReplay(tx, "volume", v.Region, token, request); err != nil || id != "" {
		if err != nil {
			return v, err
		}
		return ebsVolume(tx, v.Region, id)
	}
	v.Lineage, v.Created = v.ID, now
	from, least := v.SnapshotID, int64(0)
	switch {
	case v.SourceVolumeID != "":
		source, err := ebsVolume(tx, v.Region, v.SourceVolumeID)
		if err != nil {
			return v, err
		}
		from, least, v.Zone = source.ID, source.SizeGiB, source.Zone
	case v.SnapshotID != "":
		source, err := ebsUsable(tx, v.Region, v.SnapshotID, now)
		if err != nil {
			return v, err
		}
		least, v.Lineage = source.SizeGiB, source.Lineage
	case v.SizeGiB == 0:
		return v, ebsRefuse("MissingParameter", "The request must contain the parameter size or snapshotId.")
	}
	if v.SizeGiB == 0 {
		v.SizeGiB = least
	}
	if v.SizeGiB < least {
		return v, ebsRefuse("InvalidParameterValue", "The size must be at least that of the source, %d GiB.", least)
	}
	if v.Type == "" {
		v.Type = "gp2"
	}
	if err := v.settle(); err != nil {
		return v, err
	}
	return v, ebsInsert(tx, now, "volume", v.Region, v.ID, token, request, v, from)
}

// EBSVolumeChange holds the settings ModifyVolume received; zero is absent.
type EBSVolumeChange struct {
	SizeGiB, IOPS, Throughput int64
	Type                      string
}

// ModifyEBSVolume returns the volume before and after the change, which takes
// effect at once.
func ModifyEBSVolume(tx *sql.Tx, now time.Time, region, id string, change EBSVolumeChange) (before, after EBSVolume, err error) {
	if before, err = ebsVolume(tx, region, id); err != nil {
		return before, after, err
	}
	after = before
	after.Modified = &EBSModification{now, before.Type, before.SizeGiB, before.PerformanceIOPS(), before.Throughput}
	if change.SizeGiB != 0 {
		after.SizeGiB = change.SizeGiB
	}
	if after.SizeGiB < before.SizeGiB {
		return before, after, ebsRefuse("InvalidParameterValue", "The target size must be at least the current size, %d GiB.", before.SizeGiB)
	}
	if change.Type != "" && change.Type != before.Type {
		// Another type starts from the documented default of 3,000 IOPS.
		after.Type, after.IOPS, after.Throughput = change.Type, 0, 0
		if ebsVolumeRules[change.Type].iops[1] != 0 {
			after.IOPS = 3000
		}
	}
	if change.IOPS != 0 {
		after.IOPS = change.IOPS
	}
	if change.Throughput != 0 {
		after.Throughput = change.Throughput
	}
	if err = after.settle(); err != nil {
		return before, after, err
	}
	return before, after, ebsUpdate(tx, id, after)
}

// SnapshotEBSVolume stores s as a completed snapshot of s.VolumeID: its blocks
// are mapped in this transaction, so it is never seen half done.
func SnapshotEBSVolume(tx *sql.Tx, now time.Time, s EBSSnapshot) (EBSSnapshot, error) {
	volume, err := ebsVolume(tx, s.Region, s.VolumeID)
	if err != nil {
		return s, err
	}
	s.SizeGiB, s.Lineage = volume.SizeGiB, volume.Lineage
	return ebsComplete(tx, now, s, volume.ID)
}

// CopyEBSSnapshot stores s as a copy of a completed snapshot. A copy in the
// same Region is documented as incremental and stays comparable with its
// source; one in another Region starts its own lineage.
func CopyEBSSnapshot(tx *sql.Tx, now time.Time, s EBSSnapshot, sourceRegion, sourceID string) (EBSSnapshot, error) {
	source, err := ebsUsable(tx, sourceRegion, sourceID, now)
	if err != nil {
		return s, err
	}
	s.VolumeID, s.Copied, s.SizeGiB, s.Lineage = ebsArbitraryVolume, true, source.SizeGiB, s.ID
	if sourceRegion == s.Region {
		s.Lineage = source.Lineage
	}
	return ebsComplete(tx, now, s, source.ID)
}

func ebsComplete(tx *sql.Tx, now time.Time, s EBSSnapshot, from string) (EBSSnapshot, error) {
	s.State, s.Started, s.Completed, s.StorageTier = EBSCompleted, now, now, ebsStandard
	if err := ebsInsert(tx, now, "snapshot", s.Region, s.ID, "", nil, s, from); err != nil {
		return s, err
	}
	return s, tx.QueryRow("SELECT count(*) FROM aws_ebs_block_map WHERE owner=?", s.ID).Scan(&s.Blocks)
}

// startEBSSnapshot stores s as a pending snapshot for StartSnapshot.
func startEBSSnapshot(tx *sql.Tx, now time.Time, s EBSSnapshot, token string) (EBSSnapshot, error) {
	request, err := json.Marshal(s)
	if err != nil {
		return s, err
	}
	if id, err := ebsReplay(tx, "snapshot", s.Region, token, request); err != nil {
		return s, err
	} else if id != "" {
		return ebsSnapshot(tx, s.Region, id, now)
	}
	s.State, s.Lineage, s.Started, s.Deadline = EBSPending, s.ID, now, now.Add(s.Timeout)
	if s.ParentID != "" {
		parent, err := ebsUsable(tx, s.Region, s.ParentID, now)
		if err != nil {
			return s, err
		}
		if s.SizeGiB < parent.SizeGiB {
			return s, ebsRefuse("InvalidParameterValue", "VolumeSize must be at least that of the parent snapshot, %d GiB.", parent.SizeGiB)
		}
		s.Lineage = parent.Lineage
	}
	return s, ebsInsert(tx, now, "snapshot", s.Region, s.ID, token, request, s, s.ParentID)
}

// putEBSBlock writes one block of a pending snapshot. The caller verified that
// sum is the checksum of data.
func putEBSBlock(tx *sql.Tx, now time.Time, s EBSSnapshot, block int64, sum [sha256.Size]byte, data []byte) error {
	if _, err := tx.Exec("INSERT INTO aws_ebs_blocks(checksum,data) VALUES(?,?) ON CONFLICT DO NOTHING", sum[:], data); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO aws_ebs_block_map(owner,block,checksum,changed) VALUES(?,?,?,1)
ON CONFLICT(owner,block) DO UPDATE SET checksum=excluded.checksum, changed=1`, s.ID, block, sum[:]); err != nil {
		return err
	}
	if err := ebsSweep(tx, now); err != nil {
		return err
	}
	var mapped, stored int
	if err := tx.QueryRow("SELECT (SELECT count(*) FROM aws_ebs_block_map WHERE owner=?), (SELECT count(*) FROM aws_ebs_blocks)", s.ID).Scan(&mapped, &stored); err != nil {
		return err
	}
	if mapped > ebsMappedBlocks || stored > ebsStoredBlocks {
		return ebsRefuse("SnapshotLimitExceeded", "The simulator holds at most %d written blocks per snapshot and %d different blocks of 512 KiB per team.", ebsMappedBlocks, ebsStoredBlocks)
	}
	s.Deadline = now.Add(s.Timeout)
	return ebsUpdate(tx, s.ID, s)
}

func ebsFinish(tx *sql.Tx, now time.Time, s EBSSnapshot) error {
	s.State, s.Completed = EBSCompleted, now
	return ebsUpdate(tx, s.ID, s)
}

// ebsContent is one block that came from outside the store.
type ebsContent struct {
	index int64
	sum   [sha256.Size]byte
	data  []byte
}

// importEBSSnapshot stores s as a completed snapshot of a disk outside Amazon
// EBS. With a ParentID, blocks are the changes to that snapshot.
func importEBSSnapshot(tx *sql.Tx, now time.Time, s EBSSnapshot, blocks []ebsContent) error {
	s.VolumeID = ebsArbitraryVolume
	s, err := startEBSSnapshot(tx, now, s, "")
	if err != nil {
		return err
	}
	for _, block := range blocks {
		if err := putEBSBlock(tx, now, s, block.index, block.sum, block.data); err != nil {
			return err
		}
	}
	return ebsFinish(tx, now, s)
}

// ebsBlock is one entry of the block map of a volume or snapshot.
type ebsBlock struct {
	index    int64
	checksum []byte
	changed  bool
}

func ebsBlocks(db querier, owner string) ([]ebsBlock, error) {
	rows, err := db.Query("SELECT block, checksum, changed FROM aws_ebs_block_map WHERE owner=? ORDER BY block", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ebsBlock{}
	for rows.Next() {
		var b ebsBlock
		if err := rows.Scan(&b.index, &b.checksum, &b.changed); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// CheckEBSTags applies the documented rules to the tags a caller chose. Keys
// that AWS services set start with aws: and are not counted.
func CheckEBSTags(tags map[string]string) error { return checkEBSTags(tags, EBSTagLimit) }

func checkEBSTags(tags map[string]string, limit int) error {
	for key, value := range tags {
		if key == "" || len(key) > 128 || len(value) > 256 {
			return ebsRefuse("InvalidParameterValue", "Tag keys have 1 to 128 and tag values up to 256 bytes.")
		}
	}
	if ebsOwnTags(tags) > limit {
		return ebsRefuse("TagLimitExceeded", "A resource has at most %d tags.", EBSTagLimit)
	}
	return nil
}

func ebsOwnTags(tags map[string]string) (n int) {
	for key := range tags {
		if !strings.HasPrefix(strings.ToLower(key), "aws:") {
			n++
		}
	}
	return n
}

// ChangeEBSTags lets change edit the tags of a volume or snapshot. A lifecycle
// policy can give a snapshot more tags than a caller may: a change that adds
// none is allowed there too. Tags can also change in the Recycle Bin.
func ChangeEBSTags(tx *sql.Tx, kind, region, id string, now time.Time, change func(map[string]string)) error {
	stored, err := ebsFind(tx, ebsInUse, kind, region, id)
	if missing := (*EBSFailure)(nil); errors.As(err, &missing) {
		stored, err = ebsFind(tx, ebsInBin(now), kind, region, id)
	}
	if err != nil {
		return err
	}
	edit := func(tags *map[string]string) error {
		if *tags == nil {
			*tags = map[string]string{}
		}
		limit := max(EBSTagLimit, ebsOwnTags(*tags))
		change(*tags)
		return checkEBSTags(*tags, limit)
	}
	if kind == "volume" {
		v, err := stored.volume()
		if err = errors.Join(err, edit(&v.Tags)); err != nil {
			return err
		}
		return ebsUpdate(tx, id, v)
	}
	s, err := stored.snapshot(now)
	if err = errors.Join(err, edit(&s.Tags)); err != nil {
		return err
	}
	return ebsUpdate(tx, id, s)
}

// EBSToken names a position in a list or a block until it expires. scope binds
// it to one request. The digest finds mistakes and is no signature: a token
// grants nothing, because every request is authorized on its own.
func EBSToken(scope []string, position int64, expires time.Time) string {
	raw := make([]byte, 16, 16+sha256.Size)
	binary.BigEndian.PutUint64(raw, uint64(expires.Unix()))
	binary.BigEndian.PutUint64(raw[8:], uint64(position))
	encoded, _ := json.Marshal(scope)
	sum := sha256.Sum256(slices.Concat(raw, encoded))
	return base64.StdEncoding.EncodeToString(append(raw, sum[:]...))
}

// EBSTokenPosition returns the position of an unexpired token of this scope.
func EBSTokenPosition(scope []string, token string, now time.Time) (int64, bool) {
	raw, err := base64.StdEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 16+sha256.Size {
		return 0, false
	}
	expires, position := time.Unix(int64(binary.BigEndian.Uint64(raw)), 0), int64(binary.BigEndian.Uint64(raw[8:]))
	return position, now.Before(expires) && token == EBSToken(scope, position, expires)
}

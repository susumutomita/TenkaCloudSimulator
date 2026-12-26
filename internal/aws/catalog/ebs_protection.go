package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"time"
)

// What keeps an EBS snapshot or volume from being deleted or used: snapshot
// locks, the archive tier, sharing settings and the Recycle Bin. Each is a part
// of the stored document, and its state follows from the clock when the document
// is read, so nothing has to run when a period ends.

const (
	ebsStandard = "standard"
	ebsArchive  = "archive"

	ebsGovernance = "governance"
	ebsCompliance = "compliance"
	ebsCoolOff    = "compliance-cooloff"
	ebsExpired    = "expired"

	ebsArchival  = "archival"
	ebsTemporary = "temporary-restore"
	ebsPermanent = "permanent-restore"

	// ebsEveryone is the group that makes a snapshot public.
	ebsEveryone    = "all"
	ebsUnblocked   = "unblocked"
	ebsSharedLimit = 100 // accounts of one snapshot, a simulator limit
)

// EBSBin says when a resource entered the Recycle Bin and when it leaves it for
// good, in Unix milliseconds, which SQL can compare.
type EBSBin struct{ Entered, Exit int64 }

// DeleteEBS deletes a volume or a snapshot in any state, and the block content
// only it held.
func DeleteEBS(tx *sql.Tx, now time.Time, kind, region, id string) error {
	rules, err := rbinRulesOf(tx, region)
	if err != nil {
		return err
	}
	return rules.delete(tx, now, kind, region, id)
}

// delete is the only way to delete a volume or a snapshot, so no service can
// delete a locked snapshot, and Recycle Bin retains what any of them deletes.
func (rules rbinRules) delete(tx *sql.Tx, now time.Time, kind, region, id string) error {
	stored, err := ebsFind(tx, ebsInUse, kind, region, id)
	if err != nil {
		return err
	}
	if kind == "snapshot" {
		s, err := stored.snapshot(now)
		if err != nil {
			return err
		}
		if s.locked() {
			return ebsRefuse("IncorrectState", "The snapshot '%s' is locked (%s) and cannot be deleted.", id, s.LockState)
		}
	}
	var held struct{ Tags map[string]string }
	if err := json.Unmarshal([]byte(stored.document), &held); err != nil {
		return err
	}
	days := rules.days(kind, held.Tags)
	if days == 0 {
		err = exactlyOne(tx.Exec("DELETE FROM aws_ebs_resources WHERE id=?", id))
	} else {
		// A deleted resource no longer answers for the client token that made it.
		err = exactlyOne(tx.Exec("UPDATE aws_ebs_resources SET token=NULL, document=json_set(document,'$.Bin',json_object('Entered',?,'Exit',?)) WHERE id=?",
			now.UnixMilli(), now.AddDate(0, 0, days).UnixMilli(), id))
	}
	if err != nil {
		return err
	}
	return ebsSweep(tx, now)
}

// restoreEBS takes a resource out of the Recycle Bin as it was. Its sharing
// settings were part of it all the time, so they apply again.
func restoreEBS(tx *sql.Tx, now time.Time, kind, region, id string) error {
	if _, err := ebsFind(tx, ebsInBin(now), kind, region, id); err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_ebs_resources SET document=json_remove(document,'$.Bin') WHERE id=?", id))
}

// expire deletes a snapshot whose retention in a lifecycle policy has
// ended. As documented, the policy does not manage it any more afterwards: not
// when it was locked and stays, and not when it comes back from the Recycle Bin.
func (rules rbinRules) expire(tx *sql.Tx, now time.Time, region, id string) (deleted bool, err error) {
	s, err := ebsSnapshot(tx, region, id, now)
	if err != nil {
		return false, err
	}
	s.Released = true
	if err := ebsUpdate(tx, id, s); err != nil || s.locked() {
		return false, err
	}
	return true, rules.delete(tx, now, "snapshot", region, id)
}

// EBSLock is the lock of a snapshot. Days count from Created, or from the
// completion of the snapshot when that is later; Expires is a chosen date.
type EBSLock struct {
	Mode       string
	Created    time.Time
	CoolOff    int64 `json:",omitempty"` // hours
	CoolOffEnd time.Time
	Days       int64 `json:",omitempty"`
	Expires    time.Time
}

func (s EBSSnapshot) lockPeriod() (start, end time.Time) {
	start, end = s.Lock.Created, s.Lock.Expires
	if s.Completed.After(start) {
		start = s.Completed
	}
	if s.Lock.Days > 0 {
		end = start.AddDate(0, 0, int(s.Lock.Days))
	}
	return start, end
}

// lockState is the documented state of the lock, or "" without one. The lock of
// a snapshot that failed is canceled, and a pending one has no end yet.
func (s EBSSnapshot) lockState(now time.Time) string {
	if s.Lock == nil || s.State == EBSError {
		return ""
	}
	if _, end := s.lockPeriod(); s.State == EBSCompleted && !now.Before(end) {
		return ebsExpired
	}
	if now.Before(s.Lock.CoolOffEnd) {
		return ebsCoolOff
	}
	return s.Lock.Mode
}

func (s EBSSnapshot) locked() bool { return s.LockState != "" && s.LockState != ebsExpired }

// lockEBSSnapshot locks a snapshot or changes its lock. A lock in compliance
// mode after the cooling-off period can only be extended.
func lockEBSSnapshot(tx *sql.Tx, now time.Time, region, id string, lock EBSLock) (EBSSnapshot, error) {
	before, err := ebsSnapshot(tx, region, id, now)
	if err != nil {
		return before, err
	}
	if before.State == EBSError {
		return before, ebsRefuse("IncorrectState", "The snapshot '%s' is in the error state and cannot be locked.", id)
	}
	lock.Created = now
	if before.locked() {
		lock.Created = before.Lock.Created
	}
	if lock.CoolOff > 0 {
		lock.CoolOffEnd = now.Add(time.Duration(lock.CoolOff) * time.Hour)
	}
	after := before
	after.Lock = &lock
	_, end := after.lockPeriod()
	if !end.After(now) {
		return before, ebsRefuse("InvalidParameterValue", "The lock would end at %s, which is not in the future.", end.Format(time.RFC3339))
	}
	if before.LockState == ebsCompliance {
		if _, old := before.lockPeriod(); lock.Mode != ebsCompliance || lock.CoolOff != 0 || !end.After(old) {
			return before, ebsRefuse("IncorrectState", "The snapshot '%s' is locked in compliance mode: the lock can only be extended, without a cooling-off period.", id)
		}
	}
	after.LockState = after.lockState(now)
	return after, ebsUpdate(tx, id, after)
}

func unlockEBSSnapshot(tx *sql.Tx, now time.Time, region, id string) error {
	s, err := ebsSnapshot(tx, region, id, now)
	if err != nil {
		return err
	}
	if s.LockState != ebsGovernance && s.LockState != ebsCoolOff {
		return ebsRefuse("IncorrectState", "The snapshot '%s' has no lock that can be removed (state '%s').", id, s.LockState)
	}
	s.Lock = nil
	return ebsUpdate(tx, id, s)
}

// EBSTiering is the last move of a snapshot between the storage tiers. Every
// move is complete at once.
type EBSTiering struct {
	Operation         string
	Started, Archived time.Time
	Until             time.Time // end of a temporary restore
}

// at returns the tier of the snapshot and the end of its temporary restore.
func (t *EBSTiering) at(now time.Time) (tier string, restored time.Time) {
	switch {
	case t == nil || t.Operation == ebsPermanent:
		return ebsStandard, restored
	case t.Operation == ebsTemporary && now.Before(t.Until):
		return ebsStandard, t.Until
	}
	return ebsArchive, restored
}

// archiveEBSSnapshot moves a completed snapshot to the archive tier, which ends
// its sharing. During a temporary restore a copy is in the archive already.
func archiveEBSSnapshot(tx *sql.Tx, now time.Time, region, id string) error {
	s, err := ebsUsable(tx, region, id, now)
	if err != nil {
		return err
	}
	if !s.RestoreExpiry.IsZero() {
		return ebsRefuse("IncorrectState", "The snapshot '%s' is in the archive tier and restored temporarily.", id)
	}
	s.Tiering, s.Shared = &EBSTiering{Operation: ebsArchival, Started: now, Archived: now}, nil
	return ebsUpdate(tx, id, s)
}

// unarchiveEBSSnapshot restores an archived snapshot for days, or for good when
// days is 0. It also changes the period of a temporary restore, from now on.
func unarchiveEBSSnapshot(tx *sql.Tx, now time.Time, region, id string, days int64) error {
	s, err := ebsSnapshot(tx, region, id, now)
	if err != nil {
		return err
	}
	if s.StorageTier != ebsArchive && s.RestoreExpiry.IsZero() {
		return ebsRefuse("IncorrectState", "The snapshot '%s' is not archived.", id)
	}
	s.Tiering.Operation, s.Tiering.Started, s.Tiering.Until = ebsPermanent, now, time.Time{}
	if days > 0 {
		s.Tiering.Operation, s.Tiering.Until = ebsTemporary, now.AddDate(0, 0, int(days))
	}
	return ebsUpdate(tx, id, s)
}

var ebsAccountID = regexp.MustCompile(`^[0-9]{12}$`)

// ebsShareable checks the names of groups or of accounts in a request. A stored
// name is one or the other by its form.
func ebsShareable(groups bool, names ...string) error {
	for _, name := range names {
		if groups != (name == ebsEveryone) || !groups && !ebsAccountID.MatchString(name) {
			return ebsRefuse("InvalidUserID.Malformed", "An account ID has 12 digits, and the only group is all.")
		}
	}
	return nil
}

// shareEBSSnapshot adds and removes accounts, or everyone, that may create
// volumes from a snapshot.
func shareEBSSnapshot(tx *sql.Tx, now time.Time, region, id string, add, remove []string) error {
	s, err := ebsSnapshot(tx, region, id, now)
	if err != nil {
		return err
	}
	if len(add) > 0 && s.StorageTier == ebsArchive {
		return ebsRefuse("IncorrectState", "The snapshot '%s' is archived and cannot be shared.", id)
	}
	if slices.Contains(add, ebsEveryone) {
		blocked, err := ebsPublicAccess(tx, region)
		if err != nil {
			return err
		}
		if blocked != ebsUnblocked {
			return ebsRefuse("OperationNotPermitted", "Block public access for snapshots is on in this Region (%s).", blocked)
		}
	}
	s.Shared = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(slices.Concat(s.Shared, add)))), func(account string) bool { return slices.Contains(remove, account) })
	if len(s.Shared) > ebsSharedLimit {
		return ebsRefuse("ResourceLimitExceeded", "The simulator shares a snapshot with at most %d accounts.", ebsSharedLimit)
	}
	return ebsUpdate(tx, id, s)
}

// ebsPublicAccess is the state of block public access for snapshots in a Region.
func ebsPublicAccess(db querier, region string) (state string, err error) {
	err = db.QueryRow("SELECT state FROM aws_ebs_public_access WHERE region=?", region).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return ebsUnblocked, nil
	}
	return state, err
}

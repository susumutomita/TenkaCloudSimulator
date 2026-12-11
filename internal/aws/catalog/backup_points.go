package catalog

import (
	"database/sql"
	"time"
)

// Recovery points and the vault reads that count them. Retention is
// evaluated against the engine clock on every read: a recovery point whose
// DeleteAt has passed is not reported, and the next Backup write removes it.

// bkPointView renders a stored recovery point at now.
func (q *request) bkPointView(r row, now time.Time) (map[string]any, error) {
	created, err := bkPointCreated(r.Document)
	if err != nil {
		return nil, err
	}
	lifecycle := bkLifecycleOf(r.Document)
	cold, del := bkCalculated(lifecycle, created)
	view := map[string]any{"RecoveryPointArn": r.ARN, "BackupVaultName": r.Parent, "BackupVaultArn": q.bkVaultARN(r.Parent), "VaultType": "BACKUP_VAULT",
		"Status": "AVAILABLE", "StorageClass": "WARM", "IsEncrypted": false, "IsParent": false}
	for _, key := range []string{"ResourceArn", "ResourceType", "ResourceName", "IamRoleArn", "CreationDate", "InitiationDate", "CompletionDate", "BackupSizeInBytes", "LastRestoreTime"} {
		if v, ok := r.Document[key]; ok {
			view[key] = v
		}
	}
	if lifecycle != nil {
		view["Lifecycle"] = lifecycle
	}
	calculated := map[string]any{}
	if cold != nil {
		calculated["MoveToColdStorageAt"] = *cold
		if !now.Before(*cold) {
			view["StorageClass"] = "COLD"
		}
	}
	if del != nil {
		calculated["DeleteAt"] = *del
	}
	if len(calculated) > 0 {
		view["CalculatedLifecycle"] = calculated
	}
	return view, nil
}

// bkPointTarget validates the vault name and recovery point ARN of a
// recovery point operation and authorizes the recovery point.
func (q *request) bkPointTarget() (string, string, error) {
	vault, _ := q.input["BackupVaultName"].(string)
	arn, err := q.bkPointARN()
	if err != nil {
		return "", "", err
	}
	if err := q.authorize(arn); err != nil {
		return "", "", err
	}
	return vault, arn, nil
}

// bkVaultPoint reads a retained recovery point that belongs to the vault.
func (q *request) bkVaultPoint(db querier, vault, arn string) (row, error) {
	if _, err := q.bkVault(db, vault); err != nil {
		return row{}, err
	}
	r, err := q.bkLivePoint(db, arn)
	if err != nil {
		return row{}, err
	}
	if r.Parent != vault {
		return row{}, bkNotFound("Recovery point %s is not in backup vault %s.", arn, vault)
	}
	return r, nil
}

func (q *request) describeRecoveryPoint() (map[string]any, error) {
	vault, arn, err := q.bkPointTarget()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkRead(func(tx *sql.Tx) error {
		r, err := q.bkVaultPoint(tx, vault, arn)
		if err != nil {
			return err
		}
		out, err = q.bkPointView(r, q.now())
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) getRecoveryPointRestoreMetadata() (map[string]any, error) {
	vault, arn, err := q.bkPointTarget()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkRead(func(tx *sql.Tx) error {
		r, err := q.bkVaultPoint(tx, vault, arn)
		if err != nil {
			return err
		}
		out = map[string]any{"BackupVaultArn": q.bkVaultARN(vault), "RecoveryPointArn": arn, "ResourceType": bkTimestreamType, "RestoreMetadata": q.bkRestoreValues(r)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) deleteRecoveryPoint() (map[string]any, error) {
	vault, arn, err := q.bkPointTarget()
	if err != nil {
		return nil, err
	}
	err = q.bkCommit(func(tx *sql.Tx) error {
		r, err := q.bkVaultPoint(tx, vault, arn)
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) updateRecoveryPointLifecycle() (map[string]any, error) {
	lifecycle, err := bkLifecycle(q.input["Lifecycle"])
	if err != nil {
		return nil, err
	}
	vault, arn, err := q.bkPointTarget()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkCommit(func(tx *sql.Tx) error {
		r, err := q.bkVaultPoint(tx, vault, arn)
		if err != nil {
			return err
		}
		if lifecycle != nil {
			created, err := bkPointCreated(r.Document)
			if err != nil {
				return err
			}
			before := bkLifecycleOf(r.Document)
			cold, _ := bkCalculated(before, created)
			if cold != nil && !q.now().Before(*cold) && !bkSameDays(before["MoveToColdStorageAfterDays"], lifecycle["MoveToColdStorageAfterDays"]) {
				return bkInvalidRequest("MoveToColdStorageAfterDays cannot change after the recovery point moved to cold storage.")
			}
			r.Document["Lifecycle"] = lifecycle
			if err := updateRow(tx, r); err != nil {
				return err
			}
			r.Generation++
		}
		view, err := q.bkPointView(r, q.now())
		if err != nil {
			return err
		}
		out = map[string]any{"BackupVaultArn": view["BackupVaultArn"], "RecoveryPointArn": arn, "Lifecycle": view["Lifecycle"], "CalculatedLifecycle": view["CalculatedLifecycle"]}
		live, err := bkLive(r.Document, q.now())
		if err != nil || live {
			return err
		}
		// A lifecycle whose retention already ended deletes the recovery point now.
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func bkSameDays(a, b any) bool {
	x, okA := bkInt(a)
	y, okB := bkInt(b)
	return okA == okB && x == y
}

func (q *request) listRecoveryPointsByBackupVault() (map[string]any, error) {
	vault, _ := q.input["BackupVaultName"].(string)
	if err := q.authorize(q.bkVaultARN(vault)); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := q.bkRead(func(tx *sql.Tx) error {
		if _, err := q.bkVault(tx, vault); err != nil {
			return err
		}
		points, err := q.bkLivePoints(tx, vault)
		if err != nil {
			return err
		}
		items := []bkItem{}
		now := q.now()
		for _, r := range points {
			view, err := q.bkPointView(r, now)
			if err != nil {
				return err
			}
			if !q.bkPointFilter(view) {
				continue
			}
			items = append(items, bkItem{r.Seq, view})
		}
		return q.bkPage(items, "RecoveryPoints", out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) bkPointFilter(view map[string]any) bool {
	if _, ok := q.input["ByBackupPlanId"]; ok {
		return false // Only on-demand backups exist: no recovery point was created by a plan.
	}
	if _, ok := q.input["ByParentRecoveryPointArn"]; ok {
		return false // No recovery point has a parent.
	}
	for member, field := range map[string]string{"ByResourceArn": "ResourceArn", "ByResourceType": "ResourceType"} {
		if want, ok := q.input[member]; ok && view[field] != want {
			return false
		}
	}
	created, _ := bkStoredTime(view["CreationDate"])
	if at, ok := q.input["ByCreatedBefore"].(time.Time); ok && !created.Before(at) {
		return false
	}
	if at, ok := q.input["ByCreatedAfter"].(time.Time); ok && !created.After(at) {
		return false
	}
	return true
}

func (q *request) listRecoveryPointsByResource() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	resource, _ := q.input["ResourceArn"].(string)
	out := map[string]any{}
	err := q.bkRead(func(tx *sql.Tx) error {
		points, err := q.bkLivePoints(tx, "")
		if err != nil {
			return err
		}
		items := []bkItem{}
		now := q.now()
		for _, r := range points {
			if r.Document["ResourceArn"] != resource {
				continue
			}
			view, err := q.bkPointView(r, now)
			if err != nil {
				return err
			}
			view["BackupSizeBytes"] = view["BackupSizeInBytes"]
			items = append(items, bkItem{r.Seq, view})
		}
		return q.bkPage(items, "RecoveryPoints", out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) bkVaultView(db querier, r row) (map[string]any, error) {
	view := map[string]any{}
	for k, v := range r.Document {
		view[k] = v
	}
	points, err := q.bkLivePoints(db, r.Name)
	if err != nil {
		return nil, err
	}
	view["NumberOfRecoveryPoints"] = len(points)
	return view, nil
}

func (q *request) describeBackupVault() (map[string]any, error) {
	name, _ := q.input["BackupVaultName"].(string)
	if err := q.authorize(q.bkVaultARN(name)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.bkRead(func(tx *sql.Tx) error {
		r, err := q.bkVault(tx, name)
		if err != nil {
			return err
		}
		out, err = q.bkVaultView(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) listBackupVaults() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := q.bkRead(func(tx *sql.Tx) error {
		vaults, err := list(tx, "backup", q.region, "backupVault", "")
		if err != nil {
			return err
		}
		items := []bkItem{}
		for _, r := range vaults {
			if shared, _ := q.input["ByShared"].(bool); shared {
				continue // No vault is shared with the simulator account.
			}
			if want, ok := q.input["ByVaultType"]; ok && r.Document["VaultType"] != want {
				continue
			}
			view, err := q.bkVaultView(tx, r)
			if err != nil {
				return err
			}
			items = append(items, bkItem{r.Seq, view})
		}
		return q.bkPage(items, "BackupVaultList", out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) deleteBackupVault() (map[string]any, error) {
	name, _ := q.input["BackupVaultName"].(string)
	if err := q.authorize(q.bkVaultARN(name)); err != nil {
		return nil, err
	}
	err := q.bkCommit(func(tx *sql.Tx) error {
		r, err := q.bkVault(tx, name)
		if err != nil {
			return err
		}
		points, err := q.bkLivePoints(tx, r.Name)
		if err != nil {
			return err
		}
		if len(points) > 0 {
			return bkInvalidRequest("Backup vault %s cannot be deleted because it contains %d recovery points.", name, len(points))
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

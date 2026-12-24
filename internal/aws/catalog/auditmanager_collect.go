package catalog

import (
	"database/sql"
	"slices"
	"strings"
	"time"
)

// amCollectionSchema holds how far the CloudTrail event history of a Region
// has been searched for evidence. An evidence row with an event is collected
// evidence: its value is that event's record. A row without one is manual.
const amCollectionSchema = `
CREATE TABLE IF NOT EXISTS aws_auditmanager_collection(region TEXT PRIMARY KEY, seq INTEGER NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS aws_auditmanager_evidence_event ON aws_auditmanager_evidence(folder, event);`

// initAuditManager creates the evidence store. Evidence that an earlier
// version stored has no event, and collection starts with the next event.
func (e *Engine) initAuditManager() error {
	db := e.store.db
	if _, err := db.Exec(amSchema); err != nil {
		return err
	}
	var present int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('aws_auditmanager_evidence') WHERE name='event'").Scan(&present); err != nil {
		return err
	}
	if present == 0 {
		if _, err := db.Exec("ALTER TABLE aws_auditmanager_evidence ADD COLUMN event TEXT"); err != nil {
			return err
		}
	}
	if _, err := db.Exec(amCollectionSchema); err != nil {
		return err
	}
	if !e.cloudTrailEvents {
		return nil
	}
	for _, region := range e.cfg.Regions {
		if _, err := db.Exec(`INSERT INTO aws_auditmanager_collection(region, seq)
			SELECT ?, COALESCE(max(seq),0) FROM aws_cloudtrail_events WHERE region=? ON CONFLICT DO NOTHING`, region, region); err != nil {
			return err
		}
	}
	return nil
}

// amTarget is a control of an assessment that evidence is filed under.
type amTarget struct{ assessment, set, control, name string }

// amCollect stores the events recorded since the last collection as evidence
// of the controls that map them. It runs before every Audit Manager operation,
// so an event always meets the controls, assessments and scopes it was
// recorded under, and every read shows what AWS collects continually. It
// belongs to no request: it only files what the event history already holds.
// Read-only events are no evidence, as AWS documents, and need no write here.
func (q *request) amCollect() error {
	if !q.e.cloudTrailEvents {
		return nil
	}
	return q.commit(func(tx *sql.Tx) error {
		type recorded struct {
			seq, second  int64
			size         int
			source, name string
		}
		rows, err := tx.QueryContext(q.ctx, `SELECT t.seq, t.event_s, length(CAST(t.record AS BLOB)), t.source, t.name
			FROM aws_auditmanager_collection c JOIN aws_cloudtrail_events t ON t.region=c.region AND t.seq>c.seq
			WHERE c.region=? AND t.read_only='false' AND t.synthetic=0 ORDER BY t.seq`, q.region)
		if err != nil {
			return err
		}
		defer rows.Close()
		var events []recorded
		for rows.Next() {
			var event recorded
			if err := rows.Scan(&event.seq, &event.second, &event.size, &event.source, &event.name); err != nil {
				return err
			}
			events = append(events, event)
		}
		if err := rows.Err(); err != nil || len(events) == 0 {
			return err
		}
		targets, err := q.amTargets(tx)
		if err != nil {
			return err
		}
		if len(targets) > 0 {
			used, err := q.amStoredBytes(tx, true)
			if err != nil {
				return err
			}
			for _, event := range events {
				for _, target := range targets[q.e.amKeyword(event.source, event.name)] {
					if used+event.size > amEvidenceBytes {
						continue
					}
					used += event.size
					folder, err := q.amFolder(tx, target, time.Unix(event.second, 0).UTC(), "")
					if err != nil {
						return err
					}
					id, err := newID("uuid", "")
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_auditmanager_evidence(id, folder, time_ms, kind, value, selected, event)
						SELECT ?, ?, event_s*1000, 'text', record, 0, event_id FROM aws_cloudtrail_events WHERE seq=?
						ON CONFLICT(folder, event) DO NOTHING`, id, folder, event.seq); err != nil {
						return err
					}
				}
			}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_auditmanager_collection SET seq=? WHERE region=?", events[len(events)-1].seq, q.region))
	})
}

// amTargets lists, by mapping keyword, the controls that collect CloudTrail
// events: those of active assessments with the simulated account in scope.
func (q *request) amTargets(tx *sql.Tx) (map[string][]amTarget, error) {
	controls, err := list(tx, amModel, q.region, "control", "")
	if err != nil {
		return nil, err
	}
	keywords := map[string]map[string]bool{}
	for _, control := range controls {
		keywords[control.ID] = map[string]bool{}
		for _, item := range amList(control.Document["controlMappingSources"]) {
			if source := amMap(item); source["sourceType"] == "AWS_Cloudtrail" {
				keywords[control.ID][amText(amMap(source["sourceKeyword"])["keywordValue"])] = true
			}
		}
	}
	assessments, err := list(tx, amModel, q.region, "assessment", "")
	if err != nil {
		return nil, err
	}
	targets := map[string][]amTarget{}
	for _, r := range assessments {
		inScope := func(account any) bool { return amMap(account)["id"] == q.e.cfg.Account }
		if r.Document["status"] != "ACTIVE" || !slices.ContainsFunc(amList(amMap(r.Document["scope"])["awsAccounts"]), inScope) {
			continue
		}
		for _, item := range amList(amMap(r.Document["framework"])["controlSets"]) {
			set := amMap(item)
			for _, entry := range amList(set["controls"]) {
				control := amMap(entry)
				for keyword := range keywords[amText(control["id"])] {
					targets[keyword] = append(targets[keyword], amTarget{r.ARN, amText(set["id"]), amText(control["id"]), amText(control["name"])})
				}
			}
		}
	}
	return targets, nil
}

// amKeyword is the keyword that maps an event, in the documented form
// serviceprefix_ActionName. The prefix is the one of the service authorization
// reference, which can differ from the event source.
func (e *Engine) amKeyword(source, name string) string {
	prefix := strings.TrimSuffix(source, ".amazonaws.com")
	for _, b := range e.bindings {
		if b.model.Metadata.EndpointPrefix == prefix && b.ops[name] != nil {
			return b.spec.IAMPrefix + "_" + name
		}
	}
	return prefix + "_" + name
}

// amFolder returns the evidence folder of a control for one UTC day and
// creates it with the first evidence. Audit Manager itself has no author name.
func (q *request) amFolder(tx *sql.Tx, t amTarget, at time.Time, author string) (string, error) {
	id, err := newID("uuid", "")
	if err != nil {
		return "", err
	}
	day := at.Format("2006-01-02")
	if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_auditmanager_folders(id, assessment, control_set, control, control_name, day, created_ms, author)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(assessment, control_set, control, day) DO NOTHING`, id, t.assessment, t.set, t.control, t.name, day, at.UnixMilli(), author); err != nil {
		return "", err
	}
	err = tx.QueryRowContext(q.ctx, "SELECT id FROM aws_auditmanager_folders WHERE assessment=? AND control_set=? AND control=? AND day=?", t.assessment, t.set, t.control, day).Scan(&id)
	return id, err
}

// amStoredBytes is the size of the team's collected or manual evidence.
func (q *request) amStoredBytes(tx *sql.Tx, collected bool) (int, error) {
	var used int
	err := tx.QueryRowContext(q.ctx, "SELECT COALESCE(sum(length(CAST(value AS BLOB))),0) FROM aws_auditmanager_evidence WHERE (event IS NOT NULL)=?", collected).Scan(&used)
	return used, err
}

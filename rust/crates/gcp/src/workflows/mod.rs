//! Transactional storage for validated Workflows definitions. The caller owns
//! source validation, mask merging, canonical Go map encoding, operation records
//! and commit. Roll back the whole transaction on any error.
use rusqlite::{Transaction, params};
use tenka_sim_rules::gcp::workflows::{self as rules, Refusal};

#[derive(Debug)]
pub(crate) enum Error {
    Sql(rusqlite::Error),
    Refused(Refusal),
    Missing,
}

impl From<rusqlite::Error> for Error {
    fn from(value: rusqlite::Error) -> Self {
        Self::Sql(value)
    }
}

type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, Default, PartialEq, Eq)]
pub(crate) struct Definition {
    pub id: String,
    pub description: String,
    pub labels: String,
    pub log_level: String,
    pub history_level: String,
    pub created: String,
    pub updated: String,
    pub seq: i64,
    pub revision_id: String,
    pub source: String,
    pub environment: String,
    pub revision_created: String,
}

pub(crate) enum View<'a> {
    Current,
    Workflow(&'a str),
    Revisions(&'a str),
    Revision(&'a str, &'a str),
}

pub(crate) struct Store<'a> {
    pub tx: &'a Transaction<'a>,
    pub project: &'a str,
    pub location: &'a str,
}

impl Store<'_> {
    // Historical revisions expose today's description and labels, but the
    // source, environment and creation stamp of the selected revision.
    pub fn read(&self, view: View<'_>) -> Result<Vec<Definition>> {
        let (id, revision, current) = match view {
            View::Current => (None, None, true),
            View::Workflow(id) => (Some(id), None, true),
            View::Revisions(id) => (Some(id), None, false),
            View::Revision(id, revision) => (Some(id), Some(revision), false),
        };
        let mut query = self.tx.prepare(
            "SELECT w.id,w.description,w.labels,w.log_level,w.history_level,w.created,w.updated,
                    r.seq,r.id,r.source,r.environment,r.created
             FROM gcp_workflows w JOIN gcp_workflows_revisions r
               ON r.project=w.project AND r.location=w.location AND r.workflow=w.id
             WHERE w.project=?1 AND w.location=?2 AND (?3 IS NULL OR w.id=?3)
               AND (?4 IS NULL OR r.id=?4) AND (NOT ?5 OR r.seq=w.revision)
             ORDER BY w.id,r.seq DESC",
        )?;
        let args = params![self.project, self.location, id, revision, current];
        let rows = query.query_map(args, |r| {
            Ok(Definition {
                id: r.get(0)?,
                description: r.get(1)?,
                labels: r.get(2)?,
                log_level: r.get(3)?,
                history_level: r.get(4)?,
                created: r.get(5)?,
                updated: r.get(6)?,
                seq: r.get(7)?,
                revision_id: r.get(8)?,
                source: r.get(9)?,
                environment: r.get(10)?,
                revision_created: r.get(11)?,
            })
        })?;
        let found = rows.collect::<rusqlite::Result<Vec<_>>>()?;
        if id.is_some() && found.is_empty() {
            return Err(Error::Missing);
        }
        Ok(found)
    }

    pub fn create(&self, w: &Definition, stamp: &str, revision: &str) -> Result<()> {
        let (count, exists) = self.tx.query_row(
            "SELECT COUNT(*),TOTAL(location=? AND id=?)>0 FROM gcp_workflows WHERE project=?",
            [self.location, &w.id, self.project],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        rules::create(count, exists).map_err(Error::Refused)?;
        self.tx.execute(
            "INSERT INTO gcp_workflows(project,location,id,description,labels,log_level,
             history_level,revision,created,updated) VALUES(?1,?2,?3,?4,?5,?6,?7,0,?8,?8)",
            params![
                self.project,
                self.location,
                w.id,
                w.description,
                w.labels,
                w.log_level,
                w.history_level,
                stamp,
            ],
        )?;
        self.revise(w, stamp, revision)
    }

    // Supply the next host-generated revision ID lazily. Metadata-only
    // changes retain the current revision and consume no randomness.
    pub fn replace(
        &self,
        w: &Definition,
        stamp: &str,
        next: impl FnOnce(&str) -> Result<String>,
    ) -> Result<()> {
        let old = self
            .read(View::Workflow(&w.id))?
            .pop()
            .ok_or(Error::Missing)?;
        let changed = self.tx.execute(
            "UPDATE gcp_workflows SET description=?,labels=?,log_level=?,history_level=?,updated=?
             WHERE project=? AND location=? AND id=?",
            params![
                w.description,
                w.labels,
                w.log_level,
                w.history_level,
                stamp,
                self.project,
                self.location,
                w.id,
            ],
        )?;
        if changed != 1 {
            return Err(Error::Missing);
        }
        if rules::needs_revision((&old.source, &old.environment), (&w.source, &w.environment)) {
            self.revise(w, stamp, &next(&old.revision_id)?)?;
        }
        Ok(())
    }

    fn revise(&self, w: &Definition, stamp: &str, revision: &str) -> Result<()> {
        self.tx.execute(
            "INSERT INTO gcp_workflows_revisions(project,location,workflow,id,source,environment,created)
             VALUES(?,?,?,?,?,?,?)",
            params![
                self.project,
                self.location,
                w.id,
                revision,
                w.source,
                w.environment,
                stamp,
            ],
        )?;
        self.tx.execute(
            "UPDATE gcp_workflows SET revision=last_insert_rowid()
             WHERE project=? AND location=? AND id=?",
            [self.project, self.location, &w.id],
        )?;
        // Count and byte cutoffs include pinned rows. Never evict a current
        // revision or a revision still referenced by unfinished work.
        const SPARE: &str = " AND seq NOT IN (SELECT revision FROM gcp_workflows WHERE project=?1)
            AND seq NOT IN (SELECT revision FROM gcp_workflows_executions WHERE project=?1 AND ended='')";
        let by_count =
            "DELETE FROM gcp_workflows_revisions WHERE project=?1 AND location=?2 AND workflow=?3
            AND seq<=(SELECT seq FROM gcp_workflows_revisions WHERE project=?1 AND location=?2
            AND workflow=?3 ORDER BY seq DESC LIMIT 1 OFFSET ?4)";
        self.tx.execute(
            &format!("{by_count}{SPARE}"),
            params![self.project, self.location, w.id, rules::MAX_REVISIONS],
        )?;
        let by_bytes = "DELETE FROM gcp_workflows_revisions WHERE seq IN (
            SELECT seq FROM (SELECT seq,SUM(octet_length(source)+octet_length(environment))
            OVER (ORDER BY seq DESC) AS total FROM gcp_workflows_revisions WHERE project=?1)
            WHERE total>?2)";
        self.tx.execute(
            &format!("{by_bytes}{SPARE}"),
            params![self.project, rules::MAX_BYTES],
        )?;
        let bytes = self.tx.query_row(
            "SELECT COALESCE(SUM(octet_length(source)+octet_length(environment)),0)
             FROM gcp_workflows_revisions WHERE project=?",
            [self.project],
            |r| r.get(0),
        )?;
        rules::retained(bytes).map_err(Error::Refused)
    }

    // Caller must coordinate any outstanding work before invoking deletion.
    pub fn delete(&self, id: &str) -> Result<()> {
        if self.tx.execute(
            "DELETE FROM gcp_workflows WHERE project=? AND location=? AND id=?",
            [self.project, self.location, id],
        )? != 1
        {
            return Err(Error::Missing);
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn definition_history() -> Result<()> {
        let mut db = rusqlite::Connection::open_in_memory()?;
        db.pragma_update(None, "foreign_keys", true)?;
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
        let tx = db.transaction()?;
        let store = Store {
            tx: &tx,
            project: "test",
            location: "local",
        };
        let mut w = Definition {
            id: "one".into(),
            labels: r#"{"stage":"a"}"#.into(),
            source: r#"[{"r":{"return":1}}]"#.into(),
            environment: "null".into(),
            ..Definition::default()
        };
        store.create(&w, "t1", "000001-aaa")?;
        assert!(matches!(
            store.create(&w, "t1", "000001-bbb"),
            Err(Error::Refused(Refusal::AlreadyExists))
        ));
        w.description = "current".into();
        w.labels = "null".into();
        store.replace(&w, "t2", |_| unreachable!())?;
        w.environment = r#"{"COLOR":"blue"}"#.into();
        store.replace(&w, "t3", |id| {
            assert_eq!(id, "000001-aaa");
            Ok("000002-aaa".into())
        })?;
        let history = store.read(View::Revisions("one"))?;
        assert_eq!(history.len(), 2);
        assert_eq!(store.read(View::Current)?, history[..1]);
        let old = store.read(View::Revision("one", "000001-aaa"))?;
        assert_eq!(old, history[1..]);
        assert_eq!(old[0].environment, "null");
        assert_eq!(old[0].revision_created, "t1");
        assert_eq!(old[0].description, "current");
        assert_eq!(old[0].labels, "null");
        for i in 3..=22 {
            w.source = format!(r#"[{{"r":{{"return":{i}}}}}]"#);
            store.replace(&w, "t4", |_| Ok(format!("{i:06}-aaa")))?;
        }
        assert_eq!(store.read(View::Revisions("one"))?.len(), 20);
        assert!(matches!(
            store.read(View::Revision("one", "000002-aaa")),
            Err(Error::Missing)
        ));
        store.delete("one")?;
        assert!(store.read(View::Current)?.is_empty());
        assert!(matches!(store.delete("one"), Err(Error::Missing)));
        let count: i64 = tx.query_row("SELECT count(*) FROM gcp_workflows_revisions", [], |r| {
            r.get(0)
        })?;
        assert_eq!(count, 0);
        Ok(())
    }
}

//! Operations history is trimmed inside the transaction that adds a row.
use rusqlite::{Transaction, params};

/// Only host-selected tables and completion predicates may enter the SQL.
#[derive(Clone, Copy)]
pub enum History {
    AppEngine,
    Batch,
    Bigtable,
    CloudSql,
    EarthEngine,
    PrivateCa,
    CloudFunctions,
    Eventarc,
    Workflows,
}

impl History {
    /// The middle of the name of the table, gcp_{service}_operations.
    pub fn service(self) -> &'static str {
        match self {
            Self::AppEngine => "appengine",
            Self::Batch => "batch",
            Self::Bigtable => "bigtable",
            Self::CloudSql => "sql",
            Self::EarthEngine => "earthengine",
            Self::PrivateCa => "ca",
            Self::CloudFunctions => "cloudfunctions",
            Self::Eventarc => "eventarc",
            Self::Workflows => "workflows",
        }
    }
    pub fn newest(self, tx: &Transaction<'_>, project: &str, keep: u32) -> rusqlite::Result<()> {
        let service = self.service();
        let done = match self {
            Self::Batch | Self::CloudSql => "ended<>''",
            _ => "1",
        };
        tx.execute(&format!("DELETE FROM gcp_{service}_operations WHERE project=?1 AND ({done}) AND seq<=
            (SELECT seq FROM gcp_{service}_operations WHERE project=?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2)"),
            params![project,keep])?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn preserve_other_projects_pending_work_and_rollback() -> rusqlite::Result<()> {
        let mut db = rusqlite::Connection::open_in_memory()?;
        db.execute_batch("CREATE TABLE gcp_batch_operations(seq INTEGER PRIMARY KEY,project TEXT,ended TEXT);
        INSERT INTO gcp_batch_operations(project,ended) VALUES ('a','x'),('b',''),('b','x'),('b','x'),('b','x'),('b','x');")?;
        let tx = db.transaction()?;
        History::Batch.newest(&tx, "b", 2)?;
        let kept:String=tx.query_row("SELECT group_concat(project||seq,' ') FROM (SELECT * FROM gcp_batch_operations ORDER BY seq)",[],|r|r.get(0))?;
        assert_eq!(kept, "a1 b2 b5 b6");
        tx.rollback()?;
        assert_eq!(
            db.query_row("SELECT count(*) FROM gcp_batch_operations", [], |r| r
                .get::<_, i64>(0))?,
            6
        );
        Ok(())
    }
}

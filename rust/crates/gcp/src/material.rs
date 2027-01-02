//! Version rows use the foreign keys in generated/schema/default.sql.
//! Callers must authorize in this same transaction before accessing material.
use rusqlite::{Connection, Result, Transaction, params};

#[derive(Clone, Copy)]
pub enum Table {
    Kms,
    Secret,
    Parameter,
    Authority,
}

impl Table {
    fn name(self) -> &'static str {
        match self {
            Self::Kms => "gcp_kms_material",
            Self::Secret => "gcp_secret_values",
            Self::Parameter => "gcp_parameter_values",
            Self::Authority => "gcp_ca_keys",
        }
    }
}

pub struct Material<'a>(&'a Transaction<'a>);

impl Material<'_> {
    pub fn transaction(&self) -> &Transaction<'_> {
        self.0
    }

    pub fn put(&self, table: Table, version: i64, data: &[u8]) -> Result<()> {
        self.0.execute(
            &format!("INSERT INTO {}(version,data) VALUES(?,?)", table.name()),
            params![version, data],
        )?;
        Ok(())
    }

    pub fn get(&self, table: Table, version: i64) -> Result<Vec<u8>> {
        self.0.query_row(
            &format!("SELECT data FROM {} WHERE version=?", table.name()),
            [version],
            |r| r.get(0),
        )
    }

    pub fn erase(&self, table: Table, version: i64) -> Result<()> {
        self.0.execute(
            &format!("DELETE FROM {} WHERE version=?", table.name()),
            [version],
        )?;
        Ok(())
    }
}

// Restore the previous connection setting after commit or rollback, including
// unwinding. If restoration fails the connection keeps secure deletion enabled.
struct Restore<'a>(&'a mut Connection, i64);
impl Drop for Restore<'_> {
    fn drop(&mut self) {
        let _ = self.0.pragma_update(None, "secure_delete", self.1);
    }
}

pub fn transact<T, E: From<rusqlite::Error>>(
    db: &mut Connection,
    work: impl FnOnce(Material<'_>) -> Result<T, E>,
) -> Result<T, E> {
    let previous = db.pragma_query_value(None, "secure_delete", |row| row.get(0))?;
    db.pragma_update(None, "secure_delete", true)?;
    let restore = Restore(db, previous);
    let tx = restore.0.transaction()?;
    let value = work(Material(&tx))?;
    tx.commit()?;
    Ok(value)
}

/// Runs work in a transaction that the caller has begun, such as the one of the
/// start, and leaves no removed material in the file either.
pub fn within<T, E: From<rusqlite::Error>>(
    tx: &Transaction<'_>,
    work: impl FnOnce(Material<'_>) -> Result<T, E>,
) -> Result<T, E> {
    let previous: i64 = tx.pragma_query_value(None, "secure_delete", |row| row.get(0))?;
    tx.pragma_update(None, "secure_delete", true)?;
    let value = work(Material(tx));
    tx.pragma_update(None, "secure_delete", previous)?;
    value
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn immutable_version_cascade_and_rollback() -> Result<()> {
        let mut db = Connection::open_in_memory()?;
        db.execute_batch(
            "PRAGMA foreign_keys=ON; PRAGMA secure_delete=OFF;
            CREATE TABLE gcp_secret_versions(seq INTEGER PRIMARY KEY);
            INSERT INTO gcp_secret_versions VALUES(1);",
        )?;
        let schema = include_str!("../../../generated/schema/default.sql");
        db.execute_batch(
            schema
                .lines()
                .find(|line| line.starts_with("CREATE TABLE gcp_secret_values("))
                .unwrap(),
        )?;
        transact(&mut db, |m| -> Result<()> {
            assert_eq!(
                m.transaction()
                    .pragma_query_value(None, "secure_delete", |r| r.get::<_, i64>(0))?,
                1
            );
            m.put(Table::Secret, 1, b"")?;
            assert!(m.put(Table::Secret, 1, b"replacement").is_err());
            assert!(m.put(Table::Secret, 2, b"orphan").is_err());
            Ok(())
        })?;
        let refused = transact(&mut db, |m| -> Result<()> {
            m.erase(Table::Secret, 1)?;
            Err(rusqlite::Error::InvalidQuery)
        });
        assert!(refused.is_err());
        assert_eq!(
            db.pragma_query_value(None, "secure_delete", |r| r.get::<_, i64>(0))?,
            0
        );
        transact(&mut db, |m| -> Result<()> {
            assert!(m.get(Table::Secret, 1)?.is_empty());
            m.transaction()
                .execute("DELETE FROM gcp_secret_versions WHERE seq=1", [])?;
            assert!(matches!(
                m.get(Table::Secret, 1),
                Err(rusqlite::Error::QueryReturnedNoRows)
            ));
            Ok(())
        })
    }
}

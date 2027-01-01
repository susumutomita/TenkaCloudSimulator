//! Read the metadata owned by the disk store. Labels and attachments
//! belong to the separate HTTP view, not to ListFromCount.
pub mod list;

use rusqlite::Transaction;
use tenka_sim_core::schema::Result;
use tenka_sim_rules::scope::sakura_disk::{self, StoredDisk};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Debug, PartialEq, Eq)]
pub struct Disk {
    pub id: i64,
    pub name: String,
    pub description: String,
    pub size_mb: i64,
    pub plan_id: i64,
    pub connection: String,
    pub created: String,
    pub modified: String,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Page {
    pub from: i64,
    pub total: i64,
    pub disks: Vec<Disk>,
}

/// Supply the configured environment, project, zone and owner plus the
/// authenticated exercise identity. Never infer either from row contents.
pub fn list_from_count(
    tx: &Transaction<'_>,
    configured: [&str; 4],
    exercise_identity: &str,
    from: i64,
    count: i64,
) -> Result<Page> {
    sakura_disk::page(configured[3], exercise_identity, from, count)?;
    if crate::schema::check(tx, configured)? != [false, false] {
        return Err("unbound disk store".into());
    }
    let next: i64 = tx.query_row(
        "SELECT next_id FROM sakura_disk_scope WHERE singleton=1",
        [],
        |r| r.get(0),
    )?;
    let total: i64 = tx.query_row("SELECT count(*) FROM sakura_disks", [], |r| r.get(0))?;
    let mut statement = tx.prepare(
        "SELECT id, generation, name, description, size_mb, plan_id, connection, created, modified
         FROM sakura_disks ORDER BY id LIMIT ? OFFSET ?",
    )?;
    let mut rows = statement.query([count, from])?;
    let mut disks = Vec::new();
    while let Some(row) = rows.next()? {
        let disk = Disk {
            id: row.get(0)?,
            name: row.get(2)?,
            description: row.get(3)?,
            size_mb: row.get(4)?,
            plan_id: row.get(5)?,
            connection: row.get(6)?,
            created: row.get(7)?,
            modified: row.get(8)?,
        };
        let created = OffsetDateTime::parse(&disk.created, &Rfc3339)?;
        let modified = OffsetDateTime::parse(&disk.modified, &Rfc3339)?;
        StoredDisk {
            id: disk.id,
            generation: &row.get::<_, String>(1)?,
            name: &disk.name,
            description: &disk.description,
            size_mb: disk.size_mb,
            plan_id: disk.plan_id,
            connection: &disk.connection,
        }
        .validate(next, created <= modified)?;
        disks.push(disk);
    }
    Ok(Page { from, total, disks })
}

#[cfg(test)]
mod tests {
    use super::*;

    const CONFIG: [&str; 4] = ["local", "practice", "is1a", "learner"];

    fn setup(tx: &Transaction<'_>) -> Result<()> {
        let new = crate::schema::check(tx, CONFIG)?;
        tx.execute_batch(include_str!("../../../generated/schema/sakura.sql"))?;
        crate::schema::bind(tx, CONFIG, new)?;
        Ok(())
    }

    #[test]
    fn list_keeps_total_and_orders_by_id_across_gaps() -> Result<()> {
        let mut db = rusqlite::Connection::open_in_memory()?;
        let tx = db.transaction()?;
        setup(&tx)?;
        let list = |start, count| list_from_count(&tx, CONFIG, "learner", start, count);
        assert_eq!(list(0, 100)?.total, 0);
        tx.execute_batch(
            "INSERT INTO sakura_disks VALUES
             (3,'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','Alpha','練習用',20480,4,'virtio','2026-01-01T00:00:00Z','2026-01-01T00:00:00.123456789Z'),
             (1,'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','Zeta','',20480,4,'virtio','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
             UPDATE sakura_disk_scope SET next_id=4;",
        )?;
        let changes = tx.total_changes();
        assert_eq!(list(0, 1)?.disks[0].name, "Zeta");
        let page = list(1, 100)?;
        assert_eq!((page.from, page.total, page.disks.len()), (1, 2, 1));
        assert_eq!(page.disks[0].id, 3);
        assert_eq!(page.disks[0].description, "練習用");
        let end = list(2, 1)?;
        assert!(end.disks.is_empty());
        assert_eq!(end.total, 2);
        assert_eq!(changes, tx.total_changes());
        Ok(())
    }

    #[test]
    fn list_requires_an_existing_binding_owner_and_bounded_page() -> Result<()> {
        let mut db = rusqlite::Connection::open_in_memory()?;
        let tx = db.transaction()?;
        assert!(list_from_count(&tx, CONFIG, "learner", 0, 1).is_err());
        setup(&tx)?;
        let changes = tx.total_changes();
        assert!(list_from_count(&tx, CONFIG, "other", 0, 1).is_err());
        for index in 0..4 {
            let mut other = CONFIG;
            other[index] = "other";
            assert!(list_from_count(&tx, other, other[3], 0, 1).is_err());
        }
        for (start, count) in [(-1, 1), (0, 0), (0, 101)] {
            assert!(list_from_count(&tx, CONFIG, "learner", start, count).is_err());
        }
        assert_eq!(changes, tx.total_changes());
        Ok(())
    }
}

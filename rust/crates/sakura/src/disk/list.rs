//! Disk collection view for an admitted GET. The caller owns HTTP admission
//! and passes the unnamed JSON query after one round of URI decoding.
use super::{Disk, list_from_count};
use rusqlite::{Connection, OptionalExtension, Transaction};
use serde::Deserialize;
use serde_json::{Value, json};
use tenka_sim_core::schema::Result;

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    InvalidPage,
    State,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields, rename_all = "PascalCase")]
struct Query {
    from: i64,
    count: i64,
}

pub fn response(
    db: &mut Connection,
    configured: [&str; 4],
    identity: &str,
    query: &str,
) -> std::result::Result<String, Error> {
    let page = if query.is_empty() {
        Query::default()
    } else {
        // A collection query is a JSON object, never a positional sequence.
        if query.len() > 8192 || !query.trim_start().starts_with('{') {
            return Err(Error::InvalidPage);
        }
        serde_json::from_str(query).map_err(|_| Error::InvalidPage)?
    };
    let count = tenka_sim_rules::scope::sakura_disk::collection_count(page.from, page.count)
        .ok_or(Error::InvalidPage)?;
    read(db, configured, identity, page.from, count).map_err(|_| Error::State)
}

fn read(
    db: &mut Connection,
    configured: [&str; 4],
    identity: &str,
    from: i64,
    count: i64,
) -> Result<String> {
    let tx = db.transaction()?;
    let page = list_from_count(&tx, configured, identity, from, count)?;
    let disks = page
        .disks
        .into_iter()
        .map(|disk| view(&tx, disk))
        .collect::<Result<Vec<_>>>()?;
    tx.commit()?;
    Ok(
        json!({"is_ok":true,"From":page.from,"Count":disks.len(),"Total":page.total,"Disks":disks})
            .to_string(),
    )
}

fn view(tx: &Transaction<'_>, disk: Disk) -> Result<Value> {
    let mut row = json!({
        "ID":disk.id.to_string(), "Name":disk.name, "Description":disk.description,
        "Plan":{"ID":disk.plan_id}, "SizeMB":disk.size_mb, "Connection":disk.connection,
        "CreatedAt":disk.created, "ModifiedAt":disk.modified
    });
    let labels = tx
        .query_row(
            "SELECT tags,icon FROM sakura_disk_labels WHERE id=?",
            [disk.id],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, Option<i64>>(1)?)),
        )
        .optional()?;
    if let Some((tags, icon)) = labels {
        let tags: Vec<String> = serde_json::from_str(&tags)?;
        if !tags.is_empty() {
            row["Tags"] = json!(tags);
        }
        if let Some(id) = icon {
            let name: String = tx.query_row(
                "SELECT name FROM sakura_resources WHERE id=? AND kind='icon'",
                [id],
                |r| r.get(0),
            )?;
            row["Icon"] = json!({"ID":id.to_string(),"Name":name,"Scope":"user"});
        }
    }
    let server = tx.query_row(
        "SELECT a.server,s.name FROM sakura_attachments a LEFT JOIN sakura_servers s ON s.id=a.server WHERE a.disk=?",
        [disk.id], |r| Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?)),
    ).optional()?;
    if let Some((id, name)) = server {
        row["Server"] = json!({"ID":id.to_string(),"Name":name});
    }
    Ok(row)
}

#[cfg(test)]
mod tests {
    use super::*;
    use rusqlite::Connection;
    const SCOPE: [&str; 4] = ["local", "practice", "is1a", "learner"];

    #[test]
    fn list_pages_preserve_metadata_and_do_not_change_state() -> Result<()> {
        let mut db = Connection::open_in_memory()?;
        let tx = db.transaction()?;
        tx.execute_batch(include_str!("../../../../generated/schema/sakura.sql"))?;
        crate::schema::bind(&tx, SCOPE, [true, true])?;
        tx.execute_batch(
            "INSERT INTO sakura_disks VALUES
            (1,'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','東京','保存済み',20480,4,'virtio','2026-01-01T00:00:00Z','2026-01-01T00:00:01Z'),
            (3,'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','Alpha','',20480,4,'virtio','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
            UPDATE sakura_disk_scope SET next_id=4;
            INSERT INTO sakura_disk_labels(id,tags) VALUES(1,'[\"demo\"]');",
        )?;
        tx.commit()?;
        let changes = db.total_changes();
        let mut page = |query| -> Result<Value> {
            Ok(serde_json::from_str(
                &response(&mut db, SCOPE, "learner", query).unwrap(),
            )?)
        };
        let all = page("")?;
        assert_eq!(all, page(r#"{"Count":0}"#)?);
        assert_eq!(all["Total"], 2);
        assert_eq!(
            all["Disks"][0],
            json!({
                "ID":"1","Name":"東京","Description":"保存済み","SizeMB":20480,
                "Plan":{"ID":4},"Connection":"virtio","Tags":["demo"],
                "CreatedAt":"2026-01-01T00:00:00Z","ModifiedAt":"2026-01-01T00:00:01Z"
            })
        );
        let second = page(r#"{"From":1,"Count":1}"#)?;
        assert_eq!(second["Disks"][0]["ID"], "3");
        assert!(second["Disks"][0].get("Tags").is_none());
        assert_eq!(
            page(r#"{"From":3}"#)?,
            json!({"From":3,"Count":0,"Total":2,"Disks":[],"is_ok":true})
        );
        assert_eq!(response(&mut db, SCOPE, "other", ""), Err(Error::State));
        assert_eq!(changes, db.total_changes());
        Ok(())
    }
}

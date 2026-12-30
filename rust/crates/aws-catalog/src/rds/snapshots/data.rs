//! Snapshot payloads are copied after insertion, inside the same transaction.
//! DocumentDB uses negative snapshot owners and remaps collection and key IDs.
use super::*;
use sha2::{Digest, Sha256};

const MAX: i64 = 8 << 20;
const TOTAL: i64 = 64 << 20;

fn digest(tx: &Transaction<'_>, owner: i64) -> Result<(i64, String)> {
    let size:i64=tx.query_row("SELECT coalesce(sum(length(CAST(data AS BLOB))),0) FROM aws_aurora_sql_rows WHERE cluster_seq=?",[owner],|r|r.get(0)).map_err(store::Error::from)?;
    if size > MAX {
        return Ok((size, String::new()));
    }
    let mut sum = Sha256::new();
    for sql in [
        "SELECT name,columns,next_id FROM aws_aurora_sql_tables WHERE cluster_seq=? ORDER BY name",
        "SELECT name,data,id FROM aws_aurora_sql_rows WHERE cluster_seq=? ORDER BY name,id",
    ] {
        let mut stmt = tx.prepare(sql).map_err(store::Error::from)?;
        let mut rows = stmt.query([owner]).map_err(store::Error::from)?;
        while let Some(row) = rows.next().map_err(store::Error::from)? {
            for i in 0..2 {
                let bytes = row
                    .get_ref(i)
                    .map_err(store::Error::from)?
                    .as_bytes()
                    .map_err(|_| store::Error::Invalid("invalid Aurora row"))?;
                sum.update(format!("{}:", bytes.len()).as_bytes());
                sum.update(bytes);
            }
            let number: i64 = row.get(2).map_err(store::Error::from)?;
            sum.update(format!("{number};").as_bytes());
        }
    }
    use std::fmt::Write;
    let mut hex = String::with_capacity(64);
    for byte in sum.finalize() {
        write!(hex, "{byte:02x}").unwrap();
    }
    Ok((size, hex))
}
pub(super) fn hold_room(tx: &Transaction<'_>, size: i64) -> Result<()> {
    let held:i64=tx.query_row("SELECT CAST(total(CASE WHEN json_valid(document) THEN json_extract(document,'$.SimulatorAuroraData.Bytes') END) AS INTEGER)
 FROM aws_catalog_resources WHERE service='rds' AND kind='dbClusterSnapshot'",[],|r|r.get(0)).map_err(store::Error::from)?;
    if held.wrapping_add(size) > TOTAL {
        return Err(fail(
            "limit",
            "SnapshotQuotaExceededFault",
            format!(
                "The simulator keeps at most {TOTAL} bytes of row data in all DB cluster snapshots."
            ),
        ));
    }
    Ok(())
}

pub(super) fn capture(tx: &Transaction<'_>, cluster: &Row) -> Result<Raw> {
    let (size, digest) = digest(tx, cluster.seq)?;
    if size > MAX {
        return Err(fail(
            "limit",
            "SnapshotQuotaExceededFault",
            format!(
                "The DB cluster {} has {size} bytes of row data; a snapshot holds at most {MAX}.",
                cluster.name
            ),
        ));
    }
    hold_room(tx, size)?;
    Ok(Raw::Object(Fields::from([
        ("Bytes".into(), Raw::Number(size.to_string())),
        ("SHA256".into(), Raw::String(digest)),
    ])))
}

pub(super) fn bytes(held: &Fields) -> i64 {
    if let Some(Raw::Number(n)) = held.get("Bytes") {
        n.parse().unwrap_or_default()
    } else {
        0
    }
}

pub(super) fn verify(tx: &Transaction<'_>, snapshot: &Row) -> Result<()> {
    let (size, digest) = digest(tx, snapshot.seq)?;
    if !digest.is_empty()
        && let Some(Raw::Object(held)) = snapshot.document.get(SQL)
        && bytes(held) == size
        && text(held, "SHA256") == digest
    {
        return Ok(());
    }
    Err(conflict(format!(
        "The SQL data of the DB cluster snapshot {} is damaged: it is not what the snapshot was stored with.",
        snapshot.name
    )))
}

pub fn drop_data(tx: &Transaction<'_>, seq: i64) -> Result<()> {
    for sql in [
        "DELETE FROM aws_aurora_sql_rows WHERE cluster_seq=?",
        "DELETE FROM aws_aurora_sql_tables WHERE cluster_seq=?",
    ] {
        tx.execute(sql, [seq]).map_err(store::Error::from)?;
    }
    Ok(())
}

fn owner(r: &Row) -> i64 {
    if r.kind == "dbClusterSnapshot" {
        -r.seq
    } else {
        r.seq
    }
}

const COPIES: &[&str] = &[
    "INSERT INTO aws_docdb_collections(owner,db,name) SELECT ?1,db,name FROM aws_docdb_collections WHERE owner=?2 ORDER BY id",
    "INSERT INTO aws_docdb_indexes(collection,name,spec) SELECT n.id,i.name,i.spec FROM aws_docdb_collections o
 JOIN aws_docdb_collections n ON n.owner=?1 AND n.db=o.db AND n.name=o.name JOIN aws_docdb_indexes i ON i.collection=o.id WHERE o.owner=?2 ORDER BY i.id",
    "INSERT INTO aws_docdb_documents(owner,collection,key,size,document) SELECT ?1,n.id,d.key,d.size,d.document FROM aws_docdb_collections o
 JOIN aws_docdb_collections n ON n.owner=?1 AND n.db=o.db AND n.name=o.name JOIN aws_docdb_documents d ON d.collection=o.id WHERE o.owner=?2 ORDER BY d.id",
    "INSERT INTO aws_docdb_keys(idx,key,document) SELECT ni.id,k.key,nd.id FROM aws_docdb_collections o
 JOIN aws_docdb_collections n ON n.owner=?1 AND n.db=o.db AND n.name=o.name JOIN aws_docdb_indexes i ON i.collection=o.id
 JOIN aws_docdb_indexes ni ON ni.collection=n.id AND ni.name=i.name JOIN aws_docdb_keys k ON k.idx=i.id
 JOIN aws_docdb_documents d ON d.id=k.document JOIN aws_docdb_documents nd ON nd.collection=n.id AND nd.key=d.key WHERE o.owner=?2",
];

fn documents(tx: &Transaction<'_>, to: i64, from: i64) -> Result<()> {
    let (count,size):(i64,i64)=tx.query_row("SELECT sum(documents), sum(bytes) FROM (
 SELECT count(*) AS documents, coalesce(sum(size),0) AS bytes FROM aws_docdb_documents WHERE (owner<0)=(?1<0)
 UNION ALL SELECT count(*), coalesce(sum(size),0) FROM aws_docdb_documents WHERE owner=?2)",[to,from],|r|Ok((r.get(0)?,r.get(1)?))).map_err(store::Error::from)?;
    if count > 40000 || size > TOTAL {
        let (code, all) = if to < 0 {
            ("SnapshotQuotaExceededFault", "snapshots of docdb clusters")
        } else {
            ("StorageQuotaExceededFault", "docdb clusters")
        };
        return Err(fail(
            "limit",
            code,
            format!("The simulator keeps at most 40000 documents and 64 MB in all {all}."),
        ));
    }
    for sql in COPIES {
        tx.execute(sql, [to, from]).map_err(store::Error::from)?;
    }
    Ok(())
}
pub fn stored(tx: &Transaction<'_>, row: &Row, source: Option<&Row>) -> Result<()> {
    let Some(source) = source else { return Ok(()) };
    if !clusters::docdb(&row.document).is_empty() {
        return documents(tx, owner(row), owner(source));
    }
    for sql in [
        "INSERT INTO aws_aurora_sql_tables(cluster_seq,name,columns,next_id) SELECT ?,name,columns,next_id FROM aws_aurora_sql_tables WHERE cluster_seq=?",
        "INSERT INTO aws_aurora_sql_rows(cluster_seq,name,id,data) SELECT ?,name,id,data FROM aws_aurora_sql_rows WHERE cluster_seq=?",
    ] {
        tx.execute(sql, [row.seq, source.seq])
            .map_err(store::Error::from)?;
    }
    Ok(())
}

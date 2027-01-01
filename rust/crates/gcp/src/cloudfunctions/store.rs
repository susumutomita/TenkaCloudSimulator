//! The stored functions.
use crate::front::{Result, exhausted, exists as taken, fault, missing};
use crate::{PROJECT, regional::resource, rest::go_json};
use rusqlite::{Transaction, params};
use tenka_sim_rules::gcp::cloudfunctions::{Function, MOST_FUNCTIONS};

/// A stored function.
#[derive(Clone)]
pub struct Record {
    pub function: Function,
    pub location: String,
    pub id: String,
    /// The files of the function and the module of the simulator.
    pub code: Vec<u8>,
    /// What the check of the deployment found: http or cloudevent, and the
    /// name in main.py.
    pub kind: String,
    pub entry: String,
    pub revision: i64,
}

pub fn name(location: &str, id: &str) -> String {
    resource(location, "functions", id)
}

/// The functions of a location by their IDs, without their code.
pub fn list(tx: &Transaction<'_>, location: &str) -> Result<Vec<Function>> {
    let specs: Vec<String> = tx
        .prepare(
            "SELECT spec FROM gcp_cloudfunctions_functions WHERE project=? AND location=? ORDER BY id",
        )?
        .query_map([PROJECT.get(), location], |r| r.get(0))?
        .collect::<rusqlite::Result<_>>()?;
    specs
        .iter()
        .map(|spec| Ok(serde_json::from_str(spec)?))
        .collect()
}

pub fn find(tx: &Transaction<'_>, location: &str, id: &str) -> Result<Option<Record>> {
    let mut statement = tx.prepare(
        "SELECT spec, code, kind, entry, revision FROM gcp_cloudfunctions_functions
         WHERE project=? AND location=? AND id=?",
    )?;
    let mut rows = statement.query([PROJECT.get(), location, id])?;
    let Some(row) = rows.next()? else {
        return Ok(None);
    };
    Ok(Some(Record {
        function: serde_json::from_str(&row.get::<_, String>(0)?)?,
        location: location.into(),
        id: id.into(),
        code: row.get(1)?,
        kind: row.get(2)?,
        entry: row.get(3)?,
        revision: row.get(4)?,
    }))
}

pub fn get(tx: &Transaction<'_>, location: &str, id: &str) -> Result<Record> {
    find(tx, location, id)?.ok_or_else(|| {
        missing(format!(
            "The function {} does not exist.",
            name(location, id)
        ))
    })
}

pub fn is_taken(location: &str, id: &str) -> crate::front::Fault {
    taken(format!(
        "The function {} already exists.",
        name(location, id)
    ))
}

pub fn insert(tx: &Transaction<'_>, r: &Record) -> Result<()> {
    let (count, exists): (i64, bool) = tx.query_row(
        "SELECT COUNT(*), TOTAL(location=? AND id=?)>0 FROM gcp_cloudfunctions_functions WHERE project=?",
        [&r.location, &r.id, PROJECT.get()],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    if exists {
        return Err(is_taken(&r.location, &r.id));
    }
    if count >= MOST_FUNCTIONS as i64 {
        return Err(exhausted(format!(
            "The simulator holds at most {MOST_FUNCTIONS} functions."
        )));
    }
    tx.execute(
        "INSERT INTO gcp_cloudfunctions_functions(project,location,id,spec,code,kind,entry,revision)
         VALUES(?,?,?,?,?,?,?,?)",
        params![
            PROJECT,
            r.location,
            r.id,
            go_json(&r.function)?,
            r.code,
            r.kind,
            r.entry,
            r.revision
        ],
    )?;
    Ok(())
}

/// Writes r in place of the function that before is.
pub fn replace(tx: &Transaction<'_>, r: &Record, before: &Record) -> Result<()> {
    let now = get(tx, &r.location, &r.id)?;
    if now.revision != before.revision
        || now.function.update_time != before.function.update_time
        || now.function.create_time != before.function.create_time
    {
        return Err(fault(
            409,
            "ABORTED",
            "Another request changed the function at the same time.",
        ));
    }
    tx.execute(
        "UPDATE gcp_cloudfunctions_functions SET spec=?, code=?, kind=?, entry=?, revision=?
         WHERE project=? AND location=? AND id=?",
        params![
            go_json(&r.function)?,
            r.code,
            r.kind,
            r.entry,
            r.revision,
            PROJECT,
            r.location,
            r.id
        ],
    )?;
    Ok(())
}

pub fn delete(tx: &Transaction<'_>, location: &str, id: &str) -> Result<()> {
    tx.execute(
        "DELETE FROM gcp_cloudfunctions_functions WHERE project=? AND location=? AND id=?",
        [PROJECT.get(), location, id],
    )?;
    Ok(())
}

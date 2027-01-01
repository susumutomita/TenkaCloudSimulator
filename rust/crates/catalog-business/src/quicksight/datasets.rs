//! Data set writes and refreshes. One transaction reads the data source, its
//! manifest and files and stores the outcome, so nothing read can be replaced
//! before it is recorded.
use super::manifest::{Counts, Failed, MAX_FILE, MAX_MANIFEST, Object, delimiter, failed, files};
use super::metadata::{capacity, plain, stored};
use super::*;
use rusqlite::Transaction;
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{attach, lookup::lookup_path};

const DAY: i64 = 24 * 60 * 60 * 1000;
const REFRESHES: i64 = 32;
const KEPT: i64 = 100;

/// The one S3 table of a data set.
struct Table {
    source: String,
    columns: Vec<String>,
    settings: Fields,
}
type Run = std::result::Result<Counts, Failed>;

fn object<'a>(fields: &'a Fields, path: &str) -> Option<&'a Fields> {
    match lookup_path(fields, path) {
        Some(Raw::Object(v)) => Some(v),
        _ => None,
    }
}

fn columns(source: Option<&Fields>) -> Result<Vec<String>> {
    let items = match source.and_then(|s| s.get("InputColumns")) {
        Some(Raw::Array(items)) => items.as_slice(),
        _ => &[],
    };
    if !(1..=2000).contains(&items.len()) {
        return Err(invalid("InputColumns must hold 1 to 2000 columns."));
    }
    let mut seen = BTreeSet::new();
    let mut names = Vec::new();
    for item in items {
        let Raw::Object(column) = item else {
            return Err(internal().into());
        };
        let name = text(column, "Name").unwrap_or_default();
        let kind = text(column, "Type").unwrap_or_default();
        if kind != "STRING" {
            return Err(invalid(format!(
                "Column {name} has Type {kind}: for files that aren't JSON, only STRING data types are supported in input columns."
            )));
        }
        if column.contains_key("SubType") {
            return Err(invalid(format!(
                "Column {name}: SubType applies only to decimal columns."
            )));
        }
        if name.chars().count() > 127 {
            return Err(invalid("Column names have at most 127 characters."));
        }
        plain("InputColumns.Name", name)?;
        if !seen.insert(name) {
            return Err(invalid(format!("Column {name} is declared twice.")));
        }
        names.push(name.to_owned());
    }
    Ok(names)
}

fn upload(settings: &Fields) -> Result<()> {
    if let Some(format) = text(settings, "Format").filter(|f| !matches!(*f, "CSV" | "TSV")) {
        return Err(invalid(format!(
            "UploadSettings.Format {format} is not supported: the simulator reads CSV and TSV files."
        )));
    }
    if let Some(qualifier) = text(settings, "TextQualifier").filter(|q| *q != "DOUBLE_QUOTE") {
        return Err(invalid(format!(
            "UploadSettings.TextQualifier {qualifier} is not supported: the simulator reads double-quoted fields."
        )));
    }
    if settings.contains_key("CustomCellAddressRange") {
        return Err(invalid(
            "UploadSettings.CustomCellAddressRange applies to Excel files, which the simulator does not read.",
        ));
    }
    if text(settings, "Delimiter").is_some_and(|d| delimiter(d).is_none()) {
        return Err(invalid(
            "UploadSettings.Delimiter must be one printable character other than a double quote.",
        ));
    }
    Ok(())
}

fn table(input: &Fields, id: &str) -> Result<Table> {
    for member in [
        "LogicalTableMap",
        "ColumnGroups",
        "FieldFolders",
        "Permissions",
        "RowLevelPermissionDataSet",
        "RowLevelPermissionTagConfiguration",
        "ColumnLevelPermissionRules",
        "Tags",
        "DataSetUsageConfiguration",
        "DatasetParameters",
        "FolderArns",
        "PerformanceConfiguration",
        "UseAs",
        "DataPrepConfiguration",
        "SemanticModelConfiguration",
    ] {
        if input.contains_key(member) {
            return Err(invalid(format!(
                "{member} is not supported by the simulator: the simulator imports one S3Source table of STRING columns as it is and keeps no transforms, permissions or configuration."
            )));
        }
    }
    let mode = text(input, "ImportMode").unwrap_or_default();
    if mode != "SPICE" {
        return Err(invalid(format!(
            "ImportMode {mode} is not supported: the simulator runs no query engine, so a dataset is imported into SPICE."
        )));
    }
    metadata::resource("DataSetId", id, 96)?;
    plain("Name", text(input, "Name").unwrap_or_default())?;
    let mut tables = match input.get("PhysicalTableMap") {
        Some(Raw::Object(tables)) => tables.values(),
        _ => return Err(internal().into()),
    };
    let (Some(Raw::Object(table)), None) = (tables.next(), tables.next()) else {
        return Err(invalid(
            "PhysicalTableMap must hold exactly one table in the simulator.",
        ));
    };
    if let Some(kind) = table.keys().find(|kind| *kind != "S3Source") {
        return Err(invalid(format!(
            "PhysicalTable {kind} is not supported: {}.",
            metadata::ENGINE
        )));
    }
    let source = object(table, "S3Source");
    let columns = columns(source)?;
    let settings = object(table, "S3Source.UploadSettings").cloned();
    let settings = settings.unwrap_or_default();
    upload(&settings)?;
    Ok(Table {
        source: source
            .and_then(|s| text(s, "DataSourceArn"))
            .unwrap_or_default()
            .into(),
        columns,
        settings,
    })
}

fn read(q: &Lookup, tx: &Transaction, file: &Object, limit: i64) -> Result<Option<Vec<u8>>> {
    let platform = q.rds.platform.unwrap_or(&attach::Alone);
    Ok(platform.object(tx, &q.call.region, &file.bucket, &file.key, limit)?)
}

/// The first object that the caller may not read. Whether it exists is not told.
fn denied(q: &mut Lookup, files: &[Object], what: &str) -> Result<Option<Failed>> {
    for (i, file) in files.iter().enumerate() {
        let arn = format!("arn:aws:s3:::{}/{}", file.bucket, file.key);
        let decision = q.auth.evaluate("s3:GetObject", &arn)?;
        if decision != "allowed" {
            let place = if what == "the manifest" {
                what.to_owned()
            } else {
                format!("{what} (URI {})", i + 1)
            };
            return Ok(Some(failed(
                "PERMISSION_DENIED",
                format!("IAM evaluation of s3:GetObject on {place}: {decision}."),
            )));
        }
    }
    Ok(None)
}

/// Read the manifest and then its files, each only after every permission for
/// it. A refusal of the data is a failed run. Only a storage fault is an error.
fn ingest(q: &mut Lookup, tx: &Transaction, table: &Table) -> Result<Run> {
    let place = tx
        .query_row(
            "SELECT bucket,key FROM aws_qs_data_sources WHERE arn=? AND region=?",
            params![table.source, q.call.region],
            |r| {
                Ok(Object {
                    bucket: r.get(0)?,
                    key: r.get(1)?,
                })
            },
        )
        .optional()
        .map_err(store::Error::from)?;
    let Some(place) = place else {
        return Ok(Err(failed(
            "DATA_SOURCE_NOT_FOUND",
            format!("Data source {} was not found.", table.source),
        )));
    };
    if let Some(refusal) = denied(q, std::slice::from_ref(&place), "the manifest")? {
        return Ok(Err(refusal));
    }
    let manifest = read(q, tx, &place, MAX_MANIFEST)?;
    let (files, upload) = match files(manifest.as_deref(), &table.settings) {
        Ok(found) => found,
        Err(refusal) => return Ok(Err(refusal)),
    };
    if let Some(refusal) = denied(q, &files, "a file the manifest names")? {
        return Ok(Err(refusal));
    }
    let mut counts = Counts::default();
    for file in &files {
        let data = read(q, tx, file, MAX_FILE)?;
        if let Err(refusal) = counts.add(file, data.as_deref(), &upload, table.columns.len()) {
            return Ok(Err(refusal));
        }
    }
    Ok(Ok(counts))
}

/// Store one finished ingestion, the row count of a completed one, and keep
/// the newest of the data set.
fn record(tx: &Transaction, set: &str, id: &str, kind: &str, run: &Run, now: i64) -> Result<()> {
    let seq = write::next_seq(tx)?;
    let (state, counts, refusal) = match run {
        Ok(counts) => ("COMPLETED", Some(counts), None),
        Err(refusal) => ("FAILED", None, Some(refusal)),
    };
    let rows = counts.map(|c| c.ingested);
    if let Some(rows) = rows {
        write::exactly_one(tx.execute(
            "UPDATE aws_qs_data_sets SET total_rows=? WHERE arn=?",
            params![rows, set],
        ))?;
    }
    write::exactly_one(tx.execute(
        "INSERT INTO aws_qs_ingestions(data_set,id,status,error_type,error_message,rows_ingested,rows_dropped,total_rows,size_bytes,request_type,created_ms,seq)
         VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
        params![
            set,
            id,
            state,
            refusal.map(|f| f.kind),
            refusal.map(|f| &f.message),
            rows,
            counts.map(|c| c.dropped),
            rows,
            counts.map(|c| c.size),
            kind,
            now,
            seq
        ],
    ))?;
    tx.execute(
        "DELETE FROM aws_qs_ingestions WHERE data_set=?1 AND seq NOT IN
         (SELECT seq FROM aws_qs_ingestions WHERE data_set=?1 ORDER BY seq DESC LIMIT ?2)",
        params![set, KEPT],
    )
    .map_err(store::Error::from)?;
    Ok(())
}

/// Create or replace a data set and import it.
pub(super) fn save(q: &mut Lookup, arn: &str, id: &str, now: i64) -> Result<Fields> {
    let table = table(q.input, id)?;
    let name = text(q.input, "Name").unwrap_or_default();
    let update = q.call.name == "UpdateDataSet";
    if update {
        q.auth.authorize(arn)?;
    }
    q.auth.authorize(&table.source)?;
    q.auth.action("quicksight:PassDataSource", &table.source)?;
    let region = &q.call.region;
    let scope = format!("arn:aws:quicksight:{region}:{}:datasource/", q.env.account);
    if !table
        .source
        .strip_prefix(&scope)
        .is_some_and(|id| !id.is_empty() && !id.contains('/'))
    {
        return Err(missing(format!(
            "Data source {} was not found in this account and Region.",
            table.source
        )));
    }
    let token = attach::issue(q, "hex:32")?;
    let ingestion = [0..8, 8..12, 12..16, 16..20, 20..32]
        .map(|part| &token[part])
        .join("-");
    let physical = definition::encode(&q.input["PhysicalTableMap"])?;
    let names = table.columns.iter().cloned().map(Raw::String).collect();
    let names = definition::encode(&Raw::Array(names))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let run = ingest(q, &tx, &table)?;
    if run
        .as_ref()
        .is_err_and(|f| f.kind == "DATA_SOURCE_NOT_FOUND")
    {
        return Err(missing(format!(
            "Data source {} was not found.",
            table.source
        )));
    }
    if update {
        stored(q, &tx, arn, id)?;
        write::exactly_one(tx.execute(
            "UPDATE aws_qs_data_sets SET name=?,source_arn=?,physical=?,columns=?,gen=gen+1,updated_ms=? WHERE arn=?",
            params![name, table.source, physical, names, now, arn],
        ))?;
    } else {
        let counts = tx
            .query_row(
                "SELECT count(*),coalesce(max(id=?),0) FROM aws_qs_data_sets WHERE region=?",
                params![id, region],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .map_err(store::Error::from)?;
        capacity(
            counts,
            100,
            format!("Dataset {id} already exists."),
            "The simulator keeps at most 100 datasets per Region.",
        )?;
        let seq = write::next_seq(&tx)?;
        write::exactly_one(tx.execute(
            "INSERT INTO aws_qs_data_sets(arn,region,id,name,source_arn,physical,columns,created_ms,updated_ms,seq)
             VALUES(?,?,?,?,?,?,?,?,?,?)",
            params![arn, region, id, name, table.source, physical, names, now, now, seq],
        ))?;
    }
    let kind = if update { "EDIT" } else { "INITIAL_INGESTION" };
    record(&tx, arn, &ingestion, kind, &run, now)?;
    mutation::commit(q.call.request, tx)?;
    fields(json!({
        "Arn": arn, "DataSetId": id,
        "IngestionArn": format!("{arn}/ingestion/{ingestion}"), "IngestionId": ingestion
    }))
}

/// Import a stored data set again.
pub(super) fn refresh(q: &mut Lookup, set: &str, id: &str, now: i64) -> Result<Fields> {
    if let Some(kind) = text(q.input, "IngestionType").filter(|k| *k != "FULL_REFRESH") {
        return Err(invalid(format!(
            "IngestionType {kind} is not supported: the simulator keeps no incremental refresh configuration."
        )));
    }
    let run = text(q.input, "IngestionId").unwrap_or_default();
    let arn = format!("{set}/ingestion/{run}");
    q.auth.authorize(&arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let current = stored(q, &tx, set, id)?;
    let Raw::Object(tables) = &current.physical else {
        return Err(internal().into());
    };
    let settings = tables.values().next().and_then(|table| match table {
        Raw::Object(table) => object(table, "S3Source.UploadSettings"),
        _ => None,
    });
    let table = Table {
        source: current.source,
        settings: settings.cloned().unwrap_or_default(),
        columns: current.columns,
    };
    let outcome = ingest(q, &tx, &table)?;
    let since = now - DAY;
    tx.execute(
        "DELETE FROM aws_qs_refreshes WHERE data_set=? AND created_ms<=?",
        params![set, since],
    )
    .map_err(store::Error::from)?;
    // Pruned history still counts through its refresh records, as do manual
    // refreshes stored before those records existed.
    let (exists, recent): (bool, i64) = tx
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_qs_ingestions WHERE data_set=?1 AND id=?2
              UNION ALL SELECT 1 FROM aws_qs_refreshes WHERE data_set=?1 AND id=?2),
             (SELECT count(*) FROM (SELECT id FROM aws_qs_refreshes WHERE data_set=?1 AND created_ms>?3
              UNION SELECT id FROM aws_qs_ingestions WHERE data_set=?1 AND request_type='FULL_REFRESH' AND created_ms>?3))",
            params![set, run, since],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .map_err(store::Error::from)?;
    capacity(
        (recent, exists),
        REFRESHES,
        format!("Ingestion {run} of dataset {id} already exists."),
        "A dataset can be refreshed manually 32 times in a 24-hour period.",
    )?;
    write::exactly_one(tx.execute(
        "INSERT INTO aws_qs_refreshes(data_set,id,created_ms) VALUES(?,?,?)",
        params![set, run, now],
    ))?;
    record(&tx, set, run, "FULL_REFRESH", &outcome, now)?;
    mutation::commit(q.call.request, tx)?;
    let state = if outcome.is_ok() {
        "COMPLETED"
    } else {
        "FAILED"
    };
    fields(json!({"Arn": arn, "IngestionId": run, "IngestionStatus": state}))
}

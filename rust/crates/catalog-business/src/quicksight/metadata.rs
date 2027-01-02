//! QuickSight catalog metadata. Registering an S3 manifest never opens it.
use super::*;
use rusqlite::Row;
use tenka_sim_aws_catalog::lookup::lookup_path;

pub(super) fn plain(key: &str, s: &str) -> Result<()> {
    if s.chars().any(char::is_control) {
        return Err(invalid(format!(
            "{key} must not contain control characters."
        )));
    }
    Ok(())
}
fn group_doc(arn: &str, name: &str, description: Option<&str>) -> Value {
    let mut doc = json!({"Arn": arn, "GroupName": name });
    if let Some(d) = description {
        doc["Description"] = json!(d);
    }
    doc
}

pub(super) fn group(q: &mut Lookup, now: i64) -> Result<Fields> {
    let ns = text(q.input, "Namespace").unwrap_or_default();
    if ns != "default" {
        return Err(invalid(format!(
            "Namespace {ns} is not supported: the simulator keeps groups in the default namespace only."
        )));
    }
    let region = &q.call.region;
    if q.call.name == "ListGroups" {
        let (limit, after) = paging(q, ns)?;
        q.auth.authorize("*")?;
        let mut stmt = q.db.prepare("SELECT seq,arn,name,description FROM aws_qs_groups WHERE region=? AND namespace=? AND seq>? ORDER BY seq LIMIT ?").map_err(store::Error::from)?;
        let rows = stmt
            .query(params![region, ns, after, limit + 1])
            .map_err(store::Error::from)?;
        return collect(q, rows, "GroupList", ns, limit, |r| {
            Ok(group_doc(
                &string(r, 1)?,
                &string(r, 2)?,
                get::<Option<String>>(r, 3)?.as_deref(),
            ))
        });
    }
    let name = text(q.input, "GroupName").ok_or_else(internal)?;
    let desc = text(q.input, "Description");
    plain("GroupName", name)?;
    plain("Description", desc.unwrap_or_default())?;
    let arn = format!(
        "arn:aws:quicksight:{region}:{}:group/{ns}/{name}",
        q.env.account
    );
    q.auth.authorize(&arn)?;
    let absent = || missing(format!("Group {name} was not found."));
    match q.call.name {
        "CreateGroup" => {
            let tx = mutation::begin(q.call.request, q.db)?;
            let counts = tx.query_row("SELECT count(*),coalesce(max(name=?),0) FROM aws_qs_groups WHERE region=? AND namespace=?", params![name, region, ns], |r|Ok((r.get(0)?, r.get(1)?))).map_err(store::Error::from)?;
            capacity(
                counts,
                10000,
                format!("Group {name} already exists."),
                "A namespace holds at most 10000 groups.",
            )?;
            let seq = write::next_seq(&tx)?;
            write::exactly_one(tx.execute("INSERT INTO aws_qs_groups(arn,region,namespace,name,description,created_ms,seq) VALUES(?,?,?,?,?,?,?)", params![arn, region, ns, name, desc, now, seq]))?;
            mutation::commit(q.call.request, tx)?;
            fields(json!({"Group": group_doc(&arn, name, desc) }))
        }
        "DeleteGroup" => {
            let tx = mutation::begin(q.call.request, q.db)?;
            if tx
                .execute(
                    "DELETE FROM aws_qs_groups WHERE arn=? AND region=?",
                    params![arn, region],
                )
                .map_err(store::Error::from)?
                == 0
            {
                return Err(absent());
            }
            tx.execute(
                "DELETE FROM aws_qs_dashboard_grants WHERE principal=?",
                [arn],
            )
            .map_err(store::Error::from)?;
            mutation::commit(q.call.request, tx)?;
            Ok(Fields::new())
        }
        "DescribeGroup" => {
            let stored: Option<String> =
                q.db.query_row(
                    "SELECT description FROM aws_qs_groups WHERE arn=? AND region=?",
                    params![arn, region],
                    |r| r.get(0),
                )
                .optional()
                .map_err(store::Error::from)?
                .ok_or_else(absent)?;
            fields(json!({"Group": group_doc(&arn, name, stored.as_deref()) }))
        }
        _ => Err(internal().into()),
    }
}

pub(super) fn capacity(
    (count, exists): (i64, bool),
    max: i64,
    duplicate: String,
    limit: &str,
) -> Result<()> {
    if exists {
        return Err(failure("conflict", "ResourceExistsException", duplicate));
    }
    if count >= max {
        return Err(failure("limit", "LimitExceededException", limit));
    }
    Ok(())
}

pub(super) fn get<T: rusqlite::types::FromSql>(row: &Row, i: usize) -> Result<T> {
    Ok(row.get(i).map_err(store::Error::from)?)
}
pub(super) fn string(row: &Row, i: usize) -> Result<String> {
    get(row, i)
}
pub(super) fn paging(q: &Lookup, scope: &str) -> Result<(i64, i64)> {
    let limit = integer(q.input, "MaxResults").unwrap_or(100);
    let after = match text(q.input, "NextToken") {
        Some(t) => page::page_after(t, q.call.name, &q.call.region, scope).ok_or_else(|| {
            failure(
                "token",
                "InvalidNextTokenException",
                "The NextToken is not valid for this request.",
            )
        })?,
        None => 0,
    };
    Ok((limit, after))
}
/// The first selected column is the cursor. Only a following row warrants a token.
pub(super) fn collect(
    q: &Lookup,
    mut rows: rusqlite::Rows,
    key: &str,
    scope: &str,
    limit: i64,
    doc: impl Fn(&Row) -> Result<Value>,
) -> Result<Fields> {
    let mut out = json!({});
    let mut items = Vec::new();
    let mut last = 0;
    while let Some(r) = rows.next().map_err(store::Error::from)? {
        if items.len() == limit as usize {
            out["NextToken"] = json!(page::page_token(q.call.name, &q.call.region, scope, last));
            break;
        }
        last = get(r, 0)?;
        items.push(doc(r)?);
    }
    out[key] = Value::Array(items);
    fields(out)
}

/// An identifier that becomes part of an ARN.
pub(super) fn resource(key: &str, id: &str, max: usize) -> Result<()> {
    if id.is_empty() || id.chars().count() > max || id.contains('/') {
        return Err(invalid(format!(
            "{key} must be 1 to {max} characters without a slash."
        )));
    }
    plain(key, id)
}

pub(super) const ENGINE: &str =
    "the simulator reads Amazon S3 manifests only and embeds no other data engine";
fn location<'a>(input: &'a Fields, id: &str, name: &str) -> Result<(&'a str, &'a str)> {
    for k in [
        "Credentials",
        "Permissions",
        "VpcConnectionProperties",
        "SslProperties",
        "Tags",
        "FolderArns",
    ] {
        if input.contains_key(k) {
            return Err(invalid(format!(
                "{k} is not supported by the simulator: the simulator stores only the name and the S3 manifest location."
            )));
        }
    }
    if let Some(kind) = text(input, "Type").filter(|k| *k != "S3") {
        return Err(invalid(format!("Type {kind} is not supported: {ENGINE}.")));
    }
    resource("DataSourceId", id, 128)?;
    plain("Name", name)?;
    let Some(Raw::Object(p)) = input.get("DataSourceParameters") else {
        return Err(invalid(
            "DataSourceParameters with S3Parameters is required.",
        ));
    };
    if let Some(k) = p.keys().find(|k| *k != "S3Parameters") {
        return Err(invalid(format!(
            "DataSourceParameters.{k} is not supported: {ENGINE}."
        )));
    }
    if lookup_path(p, "S3Parameters.RoleArn").is_some() {
        return Err(invalid(
            "S3Parameters.RoleArn is not supported: the simulator evaluates the caller's own s3:GetObject permission when an ingestion reads.",
        ));
    }
    let loc = match lookup_path(p, "S3Parameters.ManifestFileLocation") {
        Some(Raw::Object(v)) => Some(v),
        _ => None,
    };
    let bucket = loc.and_then(|v| text(v, "Bucket")).unwrap_or_default();
    let key = loc.and_then(|v| text(v, "Key")).unwrap_or_default();
    if !manifest::bucket_name(bucket) {
        return Err(invalid(
            "ManifestFileLocation.Bucket must be an Amazon S3 bucket name.",
        ));
    }
    plain("ManifestFileLocation.Key", key)?;
    Ok((bucket, key))
}

fn summary(r: &Row, source: bool) -> Result<Value> {
    let mut doc = json!({"Arn": string(r, 1)?, "Name": string(r, 3)?, "CreatedTime": stamp(get(r, 4)?)?, "LastUpdatedTime": stamp(get(r, 5)?)?});
    if source {
        doc["Type"] = json!("S3");
        doc["DataSourceId"] = json!(string(r, 2)?);
    } else {
        doc["DataSetId"] = json!(string(r, 2)?);
        doc["ImportMode"] = json!("SPICE");
        doc["RowLevelPermissionTagConfigurationApplied"] = json!(false);
        doc["ColumnLevelPermissionRulesApplied"] = json!(false);
    }
    Ok(doc)
}
pub(super) fn data(q: &mut Lookup, now: i64) -> Result<Fields> {
    let region = &q.call.region;
    let source = q.call.name.ends_with("DataSource") || q.call.name == "ListDataSources";
    let (kind, key, label) = if source {
        ("datasource", "DataSourceId", "Data source")
    } else {
        ("dataset", "DataSetId", "Dataset")
    };
    let id = text(q.input, key).unwrap_or_default();
    let arn = format!("arn:aws:quicksight:{region}:{}:{kind}/{id}", q.env.account);
    let absent = || missing(format!("{label} {id} was not found."));
    let mut out = json!({"Arn": arn, (key): id });
    match q.call.name {
        "ListDataSources" | "ListDataSets" => {
            let (limit, after) = paging(q, "")?;
            q.auth.authorize("*")?;
            let (sql, key) = if source {
                (
                    "SELECT seq,arn,id,name,created_ms,updated_ms FROM aws_qs_data_sources WHERE region=? AND seq>? ORDER BY seq LIMIT ?",
                    "DataSources",
                )
            } else {
                (
                    "SELECT seq,arn,id,name,created_ms,updated_ms FROM aws_qs_data_sets WHERE region=? AND seq>? ORDER BY seq LIMIT ?",
                    "DataSetSummaries",
                )
            };
            let mut stmt = q.db.prepare(sql).map_err(store::Error::from)?;
            let rows = stmt
                .query(params![region, after, limit + 1])
                .map_err(store::Error::from)?;
            return collect(q, rows, key, "", limit, |r| summary(r, source));
        }
        "CreateDataSource" | "UpdateDataSource" => {
            let name = text(q.input, "Name").unwrap_or_default();
            let (bucket, key) = location(q.input, id, name)?;
            let create = q.call.name == "CreateDataSource";
            q.auth.authorize(if create { "*" } else { &arn })?;
            let tx = mutation::begin(q.call.request, q.db)?;
            if create {
                let counts = tx.query_row("SELECT count(*),coalesce(max(id=?),0) FROM aws_qs_data_sources WHERE region=?", params![id, region], |r|Ok((r.get(0)?, r.get(1)?))).map_err(store::Error::from)?;
                capacity(
                    counts,
                    100,
                    format!("Data source {id} already exists."),
                    "The simulator keeps at most 100 data sources per Region.",
                )?;
                let seq = write::next_seq(&tx)?;
                write::exactly_one(tx.execute("INSERT INTO aws_qs_data_sources(arn,region,id,name,bucket,key,created_ms,updated_ms,seq) VALUES(?,?,?,?,?,?,?,?,?)", params![arn, region, id, name, bucket, key, now, now, seq]))?;
                out["CreationStatus"] = json!("CREATION_SUCCESSFUL");
            } else {
                if tx.execute("UPDATE aws_qs_data_sources SET name=?,bucket=?,key=?,gen=gen+1,updated_ms=? WHERE arn=? AND region=?", params![name, bucket, key, now, arn, region]).map_err(store::Error::from)? == 0 { return Err(absent()) }
                out["UpdateStatus"] = json!("UPDATE_SUCCESSFUL");
            }
            mutation::commit(q.call.request, tx)?;
        }
        "DeleteDataSource" | "DeleteDataSet" => {
            q.auth.authorize(&arn)?;
            let tx = mutation::begin(q.call.request, q.db)?;
            let sql = if source {
                "DELETE FROM aws_qs_data_sources WHERE arn=? AND region=?"
            } else {
                "DELETE FROM aws_qs_data_sets WHERE arn=? AND region=?"
            };
            if tx
                .execute(sql, params![arn, region])
                .map_err(store::Error::from)?
                == 0
            {
                return Err(absent());
            }
            mutation::commit(q.call.request, tx)?;
        }
        "DescribeDataSource" => {
            q.auth.authorize(&arn)?;
            let mut stmt = q.db.prepare("SELECT seq,arn,id,name,created_ms,updated_ms,bucket,key,gen FROM aws_qs_data_sources WHERE arn=? AND region=?").map_err(store::Error::from)?;
            let mut rows = stmt
                .query(params![arn, region])
                .map_err(store::Error::from)?;
            let r = rows
                .next()
                .map_err(store::Error::from)?
                .ok_or_else(absent)?;
            let mut doc = summary(r, true)?;
            doc["Status"] = json!(status(get::<i64>(r, 8)? > 1, false));
            doc["DataSourceParameters"] = json!({"S3Parameters": {"ManifestFileLocation": {"Bucket": string(r, 6)?, "Key": string(r, 7)?}}});
            out = json!({"DataSource": doc });
        }
        "CreateDataSet" | "UpdateDataSet" => return datasets::save(q, &arn, id, now),
        "CreateIngestion" => return datasets::refresh(q, &arn, id, now),
        _ => return ingestion(q, &arn, id),
    }
    fields(out)
}

const HISTORY: &str = "SELECT seq,id,status,error_type,error_message,rows_ingested,rows_dropped,total_rows,size_bytes,request_type,created_ms FROM aws_qs_ingestions";
fn record(r: &Row, set: &str) -> Result<Value> {
    let id = string(r, 1)?;
    let mut doc = json!({"Arn": format!("{set}/ingestion/{id}"), "IngestionId": id, "IngestionStatus": string(r, 2)?, "CreatedTime": stamp(get(r, 10)?)?, "IngestionTimeInSeconds": 0, "RequestSource": "MANUAL", "RequestType": string(r, 9)?});
    if let Some(kind) = get::<Option<String>>(r, 3)? {
        doc["ErrorInfo"] =
            json!({"Type": kind, "Message": get::<Option<String>>(r, 4)?.unwrap_or_default() });
    }
    if let Some(rows) = get::<Option<i64>>(r, 5)? {
        doc["RowInfo"] = json!({"RowsIngested": rows, "RowsDropped": get::<Option<i64>>(r, 6)?.unwrap_or_default(), "TotalRowsInDataset": get::<Option<i64>>(r, 7)?.unwrap_or_default() });
        doc["IngestionSizeInBytes"] = json!(get::<Option<i64>>(r, 8)?.unwrap_or_default());
    }
    Ok(doc)
}
/// A stored data set whose documents were checked.
pub(super) struct DataSet {
    name: String,
    pub source: String,
    created: i64,
    updated: i64,
    pub physical: Raw,
    pub columns: Vec<String>,
}
pub(super) fn stored(q: &Lookup, db: &Connection, arn: &str, id: &str) -> Result<DataSet> {
    let mut stmt = db.prepare("SELECT name,source_arn,created_ms,updated_ms,physical,columns FROM aws_qs_data_sets WHERE arn=? AND region=?").map_err(store::Error::from)?;
    let mut rows = stmt
        .query(params![arn, q.call.region])
        .map_err(store::Error::from)?;
    let r = rows
        .next()
        .map_err(store::Error::from)?
        .ok_or_else(|| missing(format!("Dataset {id} was not found.")))?;
    let columns: Vec<String> = serde_json::from_str(&string(r, 5)?).map_err(|_| internal())?;
    if columns.is_empty() {
        return Err(internal().into());
    }
    Ok(DataSet {
        name: string(r, 0)?,
        source: string(r, 1)?,
        created: get(r, 2)?,
        updated: get(r, 3)?,
        physical: definition::checked(q, "PhysicalTableMap", &string(r, 4)?)?,
        columns,
    })
}
fn ingestion(q: &mut Lookup, arn: &str, id: &str) -> Result<Fields> {
    let run = text(q.input, "IngestionId").unwrap_or_default();
    let page = match q.call.name {
        "ListIngestions" => {
            let p = paging(q, id)?;
            q.auth.authorize("*")?;
            Some(p)
        }
        "DescribeIngestion" => {
            q.auth.authorize(&format!("{arn}/ingestion/{run}"))?;
            None
        }
        "DescribeDataSet" => {
            q.auth.authorize(arn)?;
            None
        }
        _ => return Err(internal().into()),
    };
    let set = stored(q, q.db, arn, id)?;
    if q.call.name == "DescribeDataSet" {
        let output: Vec<_> = set
            .columns
            .iter()
            .map(|c| json!({"Name": c, "Type": "STRING"}))
            .collect();
        let mut doc = fields(
            json!({"Arn": arn, "DataSetId": id, "Name": set.name, "CreatedTime": stamp(set.created)?, "LastUpdatedTime": stamp(set.updated)?, "ImportMode": "SPICE", "OutputColumns": output }),
        )?;
        doc.insert("PhysicalTableMap".into(), set.physical);
        return Ok(Fields::from([("DataSet".into(), Raw::Object(doc))]));
    }
    if let Some((limit, after)) = page {
        let mut stmt =
            q.db.prepare(&format!(
                "{HISTORY} WHERE data_set=? AND seq>? ORDER BY seq LIMIT ?"
            ))
            .map_err(store::Error::from)?;
        let rows = stmt
            .query(params![arn, after, limit + 1])
            .map_err(store::Error::from)?;
        return collect(q, rows, "Ingestions", id, limit, |r| record(r, arn));
    }
    let mut stmt =
        q.db.prepare(&format!("{HISTORY} WHERE data_set=? AND id=?"))
            .map_err(store::Error::from)?;
    let mut rows = stmt.query(params![arn, run]).map_err(store::Error::from)?;
    let r = rows
        .next()
        .map_err(store::Error::from)?
        .ok_or_else(|| missing(format!("Ingestion {run} of dataset {id} was not found.")))?;
    fields(json!({"Ingestion": record(r, arn)?}))
}

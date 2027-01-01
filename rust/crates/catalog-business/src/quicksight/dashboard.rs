//! Versions are immutable. Publishing changes only the dashboard pointer.
use super::metadata::{collect, get, paging, string};
use super::*;
pub(super) struct Dashboard {
    name: String,
    published: i64,
    next: i64,
    created: i64,
    updated: i64,
    published_at: i64,
    seq: i64,
}
pub(super) fn load(q: &Lookup, db: &Connection, arn: &str, id: &str) -> Result<Dashboard> {
    db.query_row("SELECT name,published,next_version,created_ms,updated_ms,published_ms,seq FROM aws_qs_dashboards WHERE arn=? AND region=?", params![arn, q.call.region], |r|Ok(Dashboard { name: r.get(0)?, published: r.get(1)?, next: r.get(2)?, created: r.get(3)?, updated: r.get(4)?, published_at: r.get(5)?, seq: r.get(6)?})).optional().map_err(store::Error::from)?.ok_or_else( || missing(format!("Dashboard {id} was not found.")))
}
struct Version {
    definition: Raw,
    options: Option<Raw>,
    summary: Value,
}
fn version_summary(arn: &str, number: i64, desc: Option<String>, created: i64) -> Result<Value> {
    let mut doc = json!({"Arn": format!("{arn}/version/{number}"), "VersionNumber": number, "Status": "CREATION_SUCCESSFUL", "CreatedTime": stamp(created)?});
    if let Some(s) = desc {
        doc["Description"] = json!(s);
    }
    Ok(doc)
}
fn version(q: &Lookup, db: &Connection, arn: &str, n: i64) -> Result<Version> {
    let mut stmt = db.prepare("SELECT definition,data_sets,sheets,description,publish_options,created_ms FROM aws_qs_dashboard_versions WHERE dashboard=? AND version=?").map_err(store::Error::from)?;
    let mut rows = stmt.query(params![arn, n]).map_err(store::Error::from)?;
    let r = rows
        .next()
        .map_err(store::Error::from)?
        .ok_or_else(|| missing(format!("Version {n} of the dashboard was not found.")))?;
    let definition = definition::checked(q, "DashboardVersionDefinition", &string(r, 0)?)?;
    let options = get::<Option<String>>(r, 4)?
        .map(|s| definition::checked(q, "DashboardPublishOptions", &s))
        .transpose()?;
    let mut summary = version_summary(arn, n, get(r, 3)?, get(r, 5)?)?;
    let array = |i| -> Result<Vec<Value>> {
        serde_json::from_str(&string(r, i)?).map_err(|_| internal().into())
    };
    summary["DataSetArns"] = Value::Array(array(1)?);
    let sheets = array(2)?;
    if !sheets.is_empty() {
        summary["Sheets"] = Value::Array(sheets);
    }
    Ok(Version {
        definition,
        options,
        summary,
    })
}
fn describe(q: &Lookup, arn: &str, id: &str) -> Result<Fields> {
    let number = integer(q.input, "VersionNumber");
    let alias = text(q.input, "AliasName");
    if number.is_some() && alias.is_some() {
        return Err(invalid("Send VersionNumber or AliasName, not both."));
    }
    let d = load(q, q.db, arn, id)?;
    let n = match (number, alias) {
        (Some(n), _) => n,
        (_, None | Some("$PUBLISHED")) => d.published,
        (_, Some("$LATEST")) => {
            q.db.query_row(
                "SELECT max(version) FROM aws_qs_dashboard_versions WHERE dashboard=?",
                [arn],
                |r| r.get(0),
            )
            .map_err(store::Error::from)?
        }
        (_, Some(a)) => {
            return Err(missing(format!(
                "Alias {a} was not found: dashboards have only the $LATEST and $PUBLISHED aliases."
            )));
        }
    };
    let v = version(q, q.db, arn, n)?;
    if q.call.name == "DescribeDashboardDefinition" {
        let mut out = fields(
            json!({"DashboardId": id, "Name": d.name, "ResourceStatus": "CREATION_SUCCESSFUL"}),
        )?;
        out.insert("Definition".into(), v.definition);
        if let Some(options) = v.options {
            out.insert("DashboardPublishOptions".into(), options);
        }
        return Ok(out);
    }
    fields(
        json!({"Dashboard": {"DashboardId": id, "Arn": arn, "Name": d.name, "Version": v.summary, "CreatedTime": stamp(d.created)?, "LastPublishedTime": stamp(d.published_at)?, "LastUpdatedTime": stamp(d.updated)?}}),
    )
}
fn save(q: &mut Lookup, arn: &str, id: &str, now: i64) -> Result<Fields> {
    let name = text(q.input, "Name").ok_or_else(internal)?;
    definition::validate_asset(q.input)?;
    for k in ["LinkSharingConfiguration", "LinkEntities"] {
        if q.input.contains_key(k) {
            return Err(invalid(format!(
                "{k} is not supported by the simulator: the simulator keeps no shareable links or linked analyses."
            )));
        }
    }
    let desc = text(q.input, "VersionDescription");
    metadata::plain("Name", name)?;
    metadata::plain("VersionDescription", desc.unwrap_or_default())?;
    let mut grants = sharing::Grants::new();
    sharing::apply(q.input, "Permissions", &mut grants)?;
    let d = definition::parse_body(q.input)?;
    q.auth.authorize(arn)?;
    for set in &d.sets {
        q.auth.action("quicksight:PassDataSet", set)?;
    }
    let options = q
        .input
        .get("DashboardPublishOptions")
        .map(definition::encode)
        .transpose()?;
    let tx = mutation::begin(q.call.request, q.db)?;
    d.check(q, &tx)?;
    let region = &q.call.region;
    let n = if q.call.name == "UpdateDashboard" {
        let current = load(q, &tx, arn, id)?;
        let count: i64 = tx
            .query_row(
                "SELECT count(*) FROM aws_qs_dashboard_versions WHERE dashboard=?",
                [arn],
                |r| r.get(0),
            )
            .map_err(store::Error::from)?;
        if count >= 100 {
            return Err(failure(
                "limit",
                "LimitExceededException",
                "The simulator keeps at most 100 versions per dashboard; delete one first.",
            ));
        }
        write::exactly_one(tx.execute("UPDATE aws_qs_dashboards SET name=?,next_version=next_version+1,updated_ms=? WHERE arn=? AND seq=? AND next_version=?", params![name, now, arn, current.seq, current.next]))?;
        current.next
    } else {
        sharing::check(&tx, region, &grants)?;
        let counts = tx
            .query_row(
                "SELECT count(*),coalesce(max(id=?),0) FROM aws_qs_dashboards WHERE region=?",
                params![id, region],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .map_err(store::Error::from)?;
        metadata::capacity(
            counts,
            100,
            format!("Dashboard {id} already exists."),
            "The simulator keeps at most 100 dashboards per Region.",
        )?;
        let seq = write::next_seq(&tx)?;
        write::exactly_one(tx.execute("INSERT INTO aws_qs_dashboards(arn,region,id,name,published,next_version,created_ms,updated_ms,published_ms,seq) VALUES(?,?,?,?,1,2,?,?,?,?)", params![arn, region, id, name, now, now, now, seq]))?;
        sharing::save(&tx, arn, &grants)?;
        1
    };
    let def = definition::encode(d.raw)?;
    let sets = definition::encode(&Raw::Array(d.sets.into_iter().map(Raw::String).collect()))?;
    let sheets = definition::encode(&Raw::Array(d.sheets))?;
    write::exactly_one(tx.execute("INSERT INTO aws_qs_dashboard_versions(dashboard,version,definition,data_sets,sheets,description,publish_options,created_ms) VALUES(?,?,?,?,?,?,?,?)", params![arn, n, def, sets, sheets, desc, options, now]))?;
    mutation::commit(q.call.request, tx)?;
    fields(
        json!({"Arn": arn, "VersionArn": format!("{arn}/version/{n}"), "DashboardId": id, "CreationStatus": "CREATION_SUCCESSFUL"}),
    )
}
fn change(q: &Lookup, arn: &str, id: &str, now: i64) -> Result<Fields> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let d = load(q, &tx, arn, id)?;
    let publish = q.call.name == "UpdateDashboardPublishedVersion";
    if let Some(n) = integer(q.input, "VersionNumber") {
        version(q, &tx, arn, n)?;
        if publish {
            write::exactly_one(tx.execute(
                "UPDATE aws_qs_dashboards SET published=?,published_ms=? WHERE arn=? AND seq=?",
                params![n, now, arn, d.seq],
            ))?;
        } else {
            if n == d.published {
                return Err(conflict(format!(
                    "Version {n} is the published version; publish another version first."
                )));
            }
            write::exactly_one(tx.execute(
                "DELETE FROM aws_qs_dashboard_versions WHERE dashboard=? AND version=?",
                params![arn, n],
            ))?;
        }
    } else if publish {
        return Err(internal().into());
    } else {
        write::exactly_one(tx.execute(
            "DELETE FROM aws_qs_dashboards WHERE arn=? AND seq=?",
            params![arn, d.seq],
        ))?;
    }
    mutation::commit(q.call.request, tx)?;
    let key = if publish { "DashboardArn" } else { "Arn" };
    fields(json!({"DashboardId": id, (key): arn }))
}
pub(super) fn serve(q: &mut Lookup, now: i64) -> Result<Fields> {
    if matches!(q.call.name, "ListDashboards" | "SearchDashboards") {
        return sharing::list(q);
    }
    let id = text(q.input, "DashboardId").ok_or_else(internal)?;
    let arn = format!(
        "arn:aws:quicksight:{}:{}:dashboard/{id}",
        q.call.region, q.env.account
    );
    match q.call.name {
        "CreateDashboard" | "UpdateDashboard" => return save(q, &arn, id, now),
        "UpdateDashboardPermissions" | "DescribeDashboardPermissions" => {
            return sharing::permissions(q, &arn, id);
        }
        _ => q.auth.authorize(&arn)?,
    }
    match q.call.name {
        "DeleteDashboard" | "UpdateDashboardPublishedVersion" => change(q, &arn, id, now),
        "DescribeDashboard" | "DescribeDashboardDefinition" => describe(q, &arn, id),
        "ListDashboardVersions" => {
            let (limit, after) = paging(q, id)?;
            load(q, q.db, &arn, id)?;
            let mut stmt = q.db.prepare("SELECT version,description,created_ms FROM aws_qs_dashboard_versions WHERE dashboard=? AND version>? ORDER BY version LIMIT ?").map_err(store::Error::from)?;
            let rows = stmt
                .query(params![arn, after, limit + 1])
                .map_err(store::Error::from)?;
            collect(q, rows, "DashboardVersionSummaryList", id, limit, |r| {
                version_summary(&arn, get(r, 0)?, get(r, 1)?, get(r, 2)?)
            })
        }
        _ => Err(internal().into()),
    }
}

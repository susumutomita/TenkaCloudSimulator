//! Local Migration Hub stream records and timestamped reports.
use super::*;
use crate::{
    mutation, raw,
    store::{read, write},
};
use rusqlite::OptionalExtension;

pub(crate) const MIGRATION: &[Attachment] = &[
    ("mgh.ListMigrationTasks.handle", Hook::Handle(handle)),
    ("mgh.ListMigrationTaskUpdates.handle", Hook::Handle(handle)),
    ("mgh.ListApplicationStates.handle", Hook::Handle(handle)),
    ("mgh.ListDiscoveredResources.handle", Hook::Handle(handle)),
    ("mgh.CreateProgressUpdateStream", Hook::Handle(handle)),
    ("mgh.DeleteProgressUpdateStream", Hook::Handle(handle)),
    ("mgh.ImportMigrationTask", Hook::Handle(handle)),
    (
        "mgh.AssociateDiscoveredResource.handle",
        Hook::Handle(handle),
    ),
    (
        "mgh.DisassociateDiscoveredResource.handle",
        Hook::Handle(handle),
    ),
    ("mgh.NotifyMigrationTaskState.handle", Hook::Handle(handle)),
    ("mgh.NotifyApplicationState.handle", Hook::Handle(handle)),
    ("mgh.DescribeApplicationState.handle", Hook::Handle(handle)),
];

fn handle(q: &mut Lookup, input: &Input, projection: &mut Projection) -> Result<Fields> {
    let base = format!(
        "arn:aws:mgh:{}:{}:progressUpdateStream",
        q.call.region, q.env.account
    );
    let arn = match q.call.name {
        "CreateProgressUpdateStream" | "DeleteProgressUpdateStream" => {
            format!("{base}/{}", text(q.input, "ProgressUpdateStreamName"))
        }
        "ImportMigrationTask"
        | "ListDiscoveredResources"
        | "ListMigrationTaskUpdates"
        | "NotifyMigrationTaskState"
        | "AssociateDiscoveredResource"
        | "DisassociateDiscoveredResource" => format!(
            "{base}/{}/migrationTask/{}",
            text(q.input, "ProgressUpdateStream"),
            text(q.input, "MigrationTaskName")
        ),
        _ => "*".to_string(),
    };
    if matches!(input.get("DryRun"), Some(Canonical::Bool(true))) {
        let err = match q.auth.authorize(&arn) {
            Ok(()) => attach::fault(
                "validation",
                "DryRunOperation",
                "The caller is authorized for this operation.",
            ),
            Err(e) if e.fault.kind == "denied" => attach::fault(
                "validation",
                "UnauthorizedOperation",
                "The caller lacks permission for this dry run.",
            ),
            Err(e) => e,
        };
        return Err(err.into());
    }
    if matches!(
        q.call.name,
        "CreateProgressUpdateStream" | "DeleteProgressUpdateStream" | "ImportMigrationTask"
    ) {
        let mut fields = q.input.clone();
        fields.remove("DryRun");
        let mut args = input.clone();
        args.remove("DryRun");
        let mut local = Lookup {
            rds: q.rds,
            db: q.db,
            call: q.call,
            input: &fields,
            env: q.env,
            auth: q.auth,
            owner: q.owner.clone(),
            ancestor: q.ancestor.clone(),
        };
        return attach::generic(&mut local, &args, projection);
    }
    q.auth.authorize(&arn)?;
    if matches!(
        q.call.name,
        "ListMigrationTasks" | "ListMigrationTaskUpdates"
    ) {
        return migration_list(q, input, &arn);
    }
    let date = match input.get("UpdateDateTime") {
        Some(Canonical::Timestamp(t)) => *t,
        _ => q.env.now,
    };
    if q.call.name == "NotifyMigrationTaskState" {
        return notify_task(q, &arn, date);
    }
    if q.call.region != "us-east-1" {
        return Err(attach::fault(
            "validation",
            "HomeRegionNotSetException",
            "The local Migration Hub inventory is served in us-east-1.",
        )
        .into());
    }
    if matches!(
        q.call.name,
        "ListApplicationStates" | "ListDiscoveredResources"
    ) {
        return migration_list(q, input, &arn);
    }
    if matches!(
        q.call.name,
        "AssociateDiscoveredResource" | "DisassociateDiscoveredResource"
    ) {
        return associate(q, &arn);
    }
    let id = text(q.input, "ApplicationId");
    let tx = mutation::begin(q.call.request, q.db)?;
    let (status, updated) = tx
        .query_row(
            "SELECT coalesce(s.status,'NOT_STARTED'),s.updated FROM aws_ads_configurations c
 LEFT JOIN aws_mgh_application_states s ON s.app=c.id
 WHERE c.region=? AND c.id=? AND c.kind='APPLICATION'",
            [q.call.region.as_str(), id],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, Option<String>>(1)?)),
        )
        .optional()?
        .ok_or_else(|| attach::missing("The imported application does not exist."))?;
    if q.call.name == "DescribeApplicationState" {
        let mut doc = json!({"ApplicationStatus":status});
        if let Some(t) = updated {
            doc["LastUpdatedTime"] = json!(t)
        }
        return attach::reply(q, &doc);
    }
    let next = text(q.input, "Status");
    if let Some(t) = updated {
        let prior = parse(&t)?;
        if date < prior || date == prior && next != status {
            return Err(Failure::from(raw::Fault::invalid(
                "The application report conflicts with a newer or simultaneous stored report.",
            ))
            .into());
        }
    }
    write::exactly_one(tx.execute(
        "INSERT INTO aws_mgh_application_states(app,status,updated) VALUES(?,?,?)
 ON CONFLICT(app) DO UPDATE SET status=excluded.status,updated=excluded.updated",
        rusqlite::params![id, next, stamp::format(date)],
    ))?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn parse(t: &str) -> Result<OffsetDateTime> {
    Ok(
        OffsetDateTime::parse(t, &time::format_description::well_known::Rfc3339)
            .map_err(|_| attach::internal())?,
    )
}

fn notify_task(q: &Lookup, arn: &str, date: OffsetDateTime) -> Result<Fields> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut task = match read::find_arn(&tx, "mgh", arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(attach::missing("The migration task does not exist.").into());
        }
        result => result?,
    };
    let state = q.input.get("Task").ok_or_else(attach::internal)?;
    if let Some(previous) = task.document.get("Task") {
        let old = parse(text(&task.document, "UpdateDateTime"))?;
        if date < old {
            return Err(Failure::from(raw::Fault::invalid(
                "The update predates the stored task report.",
            ))
            .into());
        }
        if date == old {
            if state != previous {
                return Err(Failure::from(raw::Fault::invalid(
                    "A different task report already exists at that time.",
                ))
                .into());
            }
            return Ok(Fields::new());
        }
    }
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_mgh_updates WHERE task=?",
        [arn],
        |r| r.get(0),
    )?;
    if count >= 1000 {
        return Err(attach::fault(
            "limit",
            "",
            "The local migration inventory limit was reached.",
        )
        .into());
    }
    let data = String::from_utf8(raw::encode(state).map_err(Failure::from)?)
        .map_err(|_| attach::internal())?;
    let stamp = stamp::format(date);
    task.document.insert("Task".into(), state.clone());
    task.document
        .insert("UpdateDateTime".into(), Raw::String(stamp.clone()));
    write::update_row(&tx, &task)?;
    write::exactly_one(tx.execute(
        "INSERT INTO aws_mgh_updates(task,updated,state) VALUES(?,?,?)",
        rusqlite::params![arn, stamp, data],
    ))?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn associate(q: &Lookup, arn: &str) -> Result<Fields> {
    let tx = mutation::begin(q.call.request, q.db)?;
    match read::find_arn(&tx, "mgh", arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(attach::missing("The migration task does not exist.").into());
        }
        result => {
            result?;
        }
    }
    if q.call.name == "DisassociateDiscoveredResource" {
        if tx.execute(
            "DELETE FROM aws_mgh_associations WHERE task=? AND server=?",
            [arn, text(q.input, "ConfigurationId")],
        )? == 0
        {
            return Err(attach::missing("The association does not exist.").into());
        }
    } else {
        let Some(Raw::Object(resource)) = q.input.get("DiscoveredResource") else {
            return Err(attach::internal().into());
        };
        let id = text(resource, "ConfigurationId");
        let desc = text(resource, "Description");
        let exists:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_ads_configurations WHERE id=? AND region=? AND kind='SERVER')",[id,q.call.region.as_str()],|r|r.get(0))?;
        if !exists {
            return Err(attach::missing("The imported server does not exist.").into());
        }
        let prior: Option<String> = tx
            .query_row(
                "SELECT description FROM aws_mgh_associations WHERE task=? AND server=?",
                [arn, id],
                |r| r.get(0),
            )
            .optional()?;
        if let Some(prior) = prior {
            if prior != desc {
                return Err(Failure::from(raw::Fault::invalid(
                    "Remove the existing association before changing its description.",
                ))
                .into());
            }
            return Ok(Fields::new());
        }
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_mgh_associations WHERE task=?",
            [arn],
            |r| r.get(0),
        )?;
        if count >= 100 {
            return Err(attach::fault(
                "limit",
                "",
                "The local migration inventory limit was reached.",
            )
            .into());
        }
        write::exactly_one(tx.execute(
            "INSERT INTO aws_mgh_associations(task,server,description) VALUES(?,?,?)",
            [arn, id, desc],
        ))?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

pub(super) fn deletion(q: &mut Lookup) -> Result<Fields> {
    let region = q.call.region.as_str();
    if q.call.name == "DescribeBatchDeleteConfigurationTask" {
        let data: String =
            q.db.query_row(
                "SELECT doc FROM aws_ads_tasks WHERE region=? AND kind='DELETE' AND id=?",
                [region, text(q.input, "taskId")],
                |r| r.get(0),
            )
            .optional()?
            .ok_or_else(|| attach::missing("The deletion task does not exist."))?;
        let task: Value = serde_json::from_str(&data).map_err(|_| attach::internal())?;
        return attach::reply(q, &json!({"task":task}));
    }
    let Some(Raw::Array(ids)) = q.input.get("configurationIds") else {
        return Err(attach::internal().into());
    };
    if ids.len() > 200 {
        return Err(attach::fault(
            "validation",
            "LimitExceededException",
            "The limit of 200 configuration IDs per request has been exceeded.",
        )
        .into());
    }
    if ids.is_empty() {
        return Err(
            Failure::from(raw::Fault::invalid("Supply 1 to 200 configuration IDs.")).into(),
        );
    }
    let mut requested = vec![];
    for id in ids {
        let Raw::String(id) = id else {
            return Err(attach::internal().into());
        };
        if requested.contains(&id) {
            return Err(Failure::from(raw::Fault::invalid("Repeated configuration ID.")).into());
        }
        requested.push(id);
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut deleted = vec![];
    let mut failed = vec![];
    for id in &requested {
        if tx.execute(
            "DELETE FROM aws_ads_configurations WHERE region=? AND kind='SERVER' AND id=?",
            [region, id.as_str()],
        )? == 1
        {
            deleted.push(id)
        } else {
            failed.push(json!({"configurationId":id,"errorStatusCode":404,"errorMessage":"No server has this configuration ID."}));
        }
    }
    let task = crate::generate::Generator::parse("uuid")
        .and_then(|g| g.issue("", q.env.entropy))
        .map_err(|_| attach::internal())?;
    let now = stamp::format(q.env.now);
    let doc = json!({"taskId":task,"status":"COMPLETED","startTime":now,"endTime":now,
 "configurationType":text(q.input,"configurationType"),"requestedConfigurations":requested,
 "deletedConfigurations":deleted,"failedConfigurations":failed,"deletionWarnings":[]});
    write::exactly_one(tx.execute(
        "INSERT INTO aws_ads_tasks(id,region,kind,doc) VALUES(?,?,'DELETE',?)",
        rusqlite::params![task, region, doc.to_string()],
    ))?;
    tx.execute(
        "DELETE FROM aws_ads_tasks WHERE region=?1 AND kind='DELETE' AND seq NOT IN
 (SELECT seq FROM aws_ads_tasks WHERE region=?1 AND kind='DELETE' ORDER BY seq DESC LIMIT 32)",
        [region],
    )?;
    let result = attach::reply(q, &json!({"taskId":task}))?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}

pub(super) fn delete_imports(q: &Lookup) -> Result<Fields> {
    let Some(Raw::Array(ids)) = q.input.get("importTaskIds") else {
        return Err(attach::internal().into());
    };
    if !(1..=32).contains(&ids.len()) {
        return Err(Failure::from(raw::Fault::invalid("Supply 1 to 32 import task IDs.")).into());
    }
    let mut tasks = Vec::new();
    for value in ids {
        let Raw::String(id) = value else {
            return Err(attach::internal().into());
        };
        if tasks.contains(&id) {
            return Err(Failure::from(raw::Fault::invalid("Repeated import task ID.")).into());
        }
        tasks.push(id);
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let region = q.call.region.as_str();
    let mut errors = Vec::new();
    for id in tasks {
        let scope = [region, id.as_str()];
        let exists: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ads_imports WHERE region=? AND id=?)",
            scope,
            |row| row.get(0),
        )?;
        if !exists {
            errors.push(json!({"importTaskId":id,"errorCode":"NOT_FOUND","errorDescription":"The import task does not exist."}));
            continue;
        }
        // A collector can own a server even after the CSV that named it is gone.
        tx.execute(
            "UPDATE aws_ads_configurations SET import_id='collected',external=NULL
 WHERE region=? AND import_id=? AND id IN (SELECT server FROM aws_ads_collected)",
            scope,
        )?;
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_ads_configurations WHERE region=? AND import_id=?",
            scope,
            |r| r.get(0),
        )?;
        if tx.execute(
            "DELETE FROM aws_ads_configurations WHERE region=? AND import_id=?",
            scope,
        )? as i64
            != count
        {
            return Err(attach::internal().into());
        }
        if matches!(q.input.get("deleteHistory"), Some(Raw::Bool(true))) {
            write::exactly_one(
                tx.execute("DELETE FROM aws_ads_imports WHERE region=? AND id=?", scope),
            )?;
        } else {
            write::exactly_one(tx.execute(
                "UPDATE aws_ads_imports SET deleted=coalesce(deleted,?) WHERE region=? AND id=?",
                rusqlite::params![stamp::format(q.env.now), region, id],
            ))?;
        }
    }
    let result = attach::reply(q, &json!({"errors":errors}))?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}

// Return caller order. Duplicate IDs, mixed kinds and absent rows all fail
// the whole request instead of returning a partial configuration set.
pub(super) fn configurations(q: &Lookup) -> Result<Fields> {
    let Some(Raw::Array(ids)) = q.input.get("configurationIds") else {
        return Err(attach::internal().into());
    };
    if !(1..=100).contains(&ids.len()) {
        return Err(Failure::from(raw::Fault::invalid(
            "Supply one to 100 configuration IDs of the same asset type.",
        ))
        .into());
    }
    let tx = q.db.unchecked_transaction()?;
    describe_ids(q, &tx, ids)
}

fn describe_ids(q: &Lookup, tx: &rusqlite::Transaction, ids: &[Raw]) -> Result<Fields> {
    let invalid = || {
        Failure::from(raw::Fault::invalid(
            "Every configuration ID must exist and describe the same asset type.",
        ))
    };
    let mut stmt = tx.prepare(
        "SELECT c.kind,c.name,(SELECT count(*) FROM aws_ads_members m WHERE m.app=c.id),
   (SELECT json_group_array(json_object('applicationId',a.id,'name',a.name) ORDER BY a.name)
    FROM aws_ads_members m JOIN aws_ads_configurations a ON a.id=m.app WHERE m.server=c.id),
   f.agent,f.created,f.interfaces
  FROM aws_ads_configurations c LEFT JOIN aws_ads_collected f ON f.server=c.id
  WHERE c.region=? AND c.id=?",
    )?;
    let mut seen = std::collections::BTreeSet::new();
    let mut expected = None;
    let mut docs = vec![];
    for value in ids {
        let Raw::String(id) = value else {
            return Err(attach::internal().into());
        };
        if !seen.insert(id) {
            return Err(invalid().into());
        }
        let mut rows = stmt.query([&q.call.region, id])?;
        let row = rows.next()?.ok_or_else(invalid)?;
        let kind: String = row.get(0)?;
        if expected.get_or_insert(kind.clone()) != &kind {
            return Err(invalid().into());
        }
        let name: String = row.get(1)?;
        if kind == "APPLICATION" {
            docs.push(
                json!({"application.configurationId":id,"application.name":name,
 "application.serverCount":row.get::<_,i64>(2)?.to_string()}),
            );
            continue;
        }
        let mut doc = json!({"server.configurationId":id,"server.hostName":name,
 "server.applications":raw::escape(&row.get::<_,String>(3)?),"server.applications.hasMoreValues":"false"});
        if let Some(agent) = row.get::<_, Option<String>>(4)?.filter(|s| !s.is_empty()) {
            let date = parse(&row.get::<_, String>(5)?)?;
            let format = time::macros::format_description!(
                "[year]-[month]-[day] [hour]:[minute]:[second].[subsecond digits:1]"
            );
            doc["server.agentId"] = json!(agent);
            doc["server.timeOfCreation"] =
                json!(date.format(format).map_err(|_| attach::internal())?);
            if q.call.name == "ListConfigurations" {
                docs.push(doc);
                continue;
            }
            let interfaces: Vec<std::collections::BTreeMap<String, String>> =
                serde_json::from_str(&row.get::<_, String>(6)?).map_err(|_| attach::internal())?;
            doc["server.networkInterfaceInfo"] = json!(raw::escape(&json!(interfaces).to_string()));
            doc["server.networkInterfaceInfo.hasMoreValues"] = json!("false");
        }
        docs.push(doc);
    }
    attach::reply(q, &json!({"configurations":docs}))
}

// Never expose a partial page without the per-team Migration Hub cursor.
fn needs_cursor() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Discovery pagination is not available.",
    )
}

fn invalid_filter(message: &str) -> Failure {
    raw::Fault::invalid(message).into()
}

pub(super) fn inventory_page(q: &Lookup, input: &Input) -> Result<Fields> {
    let imports = q.call.name == "DescribeImportTasks";
    let kind = text(q.input, "configurationType");
    if !imports {
        if !matches!(kind, "SERVER" | "APPLICATION") {
            return Err(invalid_filter(
                "Only APPLICATION and SERVER configurations are available.",
            )
            .into());
        }
        if input.contains_key("orderBy") {
            return Err(invalid_filter("Custom configuration ordering is unsupported.").into());
        }
    }
    let filters = match q.input.get("filters") {
        Some(Raw::Array(v)) => v.as_slice(),
        _ => &[],
    };
    let (field, values) = match filters {
        [] => ("", Vec::new()),
        [Raw::Object(f)] => {
            let name = text(f, "name");
            let values: Vec<_> = match f.get("values") {
                Some(Raw::Array(v)) => v
                    .iter()
                    .filter_map(|x| {
                        if let Raw::String(v) = x {
                            Some(v.as_str())
                        } else {
                            None
                        }
                    })
                    .collect(),
                _ => vec![],
            };
            if imports {
                if values.is_empty()
                    || !matches!(
                        name,
                        "NAME" | "STATUS" | "IMPORT_TASK_ID" | "FILE_CLASSIFICATION"
                    )
                {
                    return Err(invalid_filter("Supply a named import filter with values.").into());
                }
            } else {
                if values.is_empty() || !matches!(text(f, "condition"), "EQ" | "EQUALS") {
                    return Err(invalid_filter(
                        "Configuration filters require equality and at least one value.",
                    )
                    .into());
                }
                if !matches!(
                    (kind, name),
                    (
                        "APPLICATION",
                        "application.configurationId" | "application.name"
                    ) | (
                        "SERVER",
                        "server.configurationId"
                            | "server.hostName"
                            | "server.application.configurationId"
                            | "server.application.name"
                            | "server.agentId"
                    )
                ) {
                    return Err(invalid_filter(
                        "Unsupported configuration filter for the selected asset type.",
                    )
                    .into());
                }
            }
            (name, values)
        }
        _ => {
            return Err(invalid_filter(if imports {
                "Supply at most one import filter."
            } else {
                "Supply a single configuration filter."
            })
            .into());
        }
    };
    let size = match input.get("maxResults") {
        Some(Canonical::Integer(n @ 1..=100)) => *n,
        None => 100,
        _ => return Err(invalid_filter("Page size must be 1 through 100.").into()),
    };
    if input.contains_key("nextToken") {
        return Err(needs_cursor().into());
    }
    let tx = q.db.unchecked_transaction()?;
    if imports {
        // The collector's ownership anchor is not a user import receipt.
        let mut stmt = tx.prepare(
            "SELECT id,name,uri,token,created,deleted,servers,apps FROM aws_ads_imports
             WHERE region=? AND id<>'collected' ORDER BY id",
        )?;
        let mut rows = stmt.query([&q.call.region])?;
        let mut items = Vec::new();
        while let Some(row) = rows.next()? {
            let id: String = row.get(0)?;
            let name: String = row.get(1)?;
            let deleted: Option<String> = row.get(5)?;
            let status = if deleted.is_some() {
                "DELETE_COMPLETE"
            } else {
                "IMPORT_COMPLETE"
            };
            let value = match field {
                "NAME" => &name,
                "STATUS" => status,
                "IMPORT_TASK_ID" => &id,
                _ => "IMPORT_TEMPLATE",
            };
            if !field.is_empty() && !values.contains(&value) {
                continue;
            }
            if items.len() == size as usize {
                return Err(needs_cursor().into());
            }
            let created: String = row.get(4)?;
            let mut item = json!({"importTaskId":id,"name":name,"importUrl":row.get::<_,String>(2)?,
                "status":status,"importRequestTime":created,"importCompletionTime":created,"fileClassification":"IMPORT_TEMPLATE",
                "serverImportSuccess":row.get::<_,i64>(6)?,"applicationImportSuccess":row.get::<_,i64>(7)?,
                "serverImportFailure":0,"applicationImportFailure":0});
            if let Some(t) = row.get::<_, Option<String>>(3)? {
                item["clientRequestToken"] = json!(t);
            }
            if let Some(t) = deleted {
                item["importDeletedTime"] = json!(t);
            }
            items.push(item);
        }
        return attach::reply(q, &json!({"tasks":items}));
    }
    let predicate = match field {
        "server.configurationId" | "application.configurationId" => "c.id IN wanted",
        "server.hostName" | "application.name" => "c.name IN wanted",
        "server.agentId" => "coalesce(f.agent,'') IN wanted",
        "server.application.configurationId" => {
            "EXISTS(SELECT 1 FROM aws_ads_members m WHERE m.server=c.id AND m.app IN wanted)"
        }
        "server.application.name" => {
            "EXISTS(SELECT 1 FROM aws_ads_members m JOIN aws_ads_configurations a ON m.app=a.id WHERE m.server=c.id AND a.region=c.region AND a.name IN wanted)"
        }
        _ => "1",
    };
    let mut stmt = tx.prepare(&format!(
        "WITH wanted AS (SELECT value FROM json_each(?1))
        SELECT c.id FROM aws_ads_configurations c LEFT JOIN aws_ads_collected f ON f.server=c.id
        WHERE c.region=?2 AND c.kind=?3 AND {predicate} ORDER BY c.id LIMIT ?4"
    ))?;
    let ids = stmt
        .query_map(
            rusqlite::params![json!(values).to_string(), q.call.region, kind, size + 1],
            |r| Ok(Raw::String(r.get(0)?)),
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if ids.len() > size as usize {
        return Err(needs_cursor().into());
    }
    describe_ids(q, &tx, &ids)
}

// Serve only complete result sets. Never emit a partial response or use a
// caller-supplied continuation without the team-bound cursor implementation.
fn migration_list(q: &Lookup, input: &Input, arn: &str) -> Result<Fields> {
    let op = q.call.name;
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n @ 1..=100)) => *n as usize,
        None if op == "ListDiscoveredResources" => 10,
        None => 100,
        _ => return Err(invalid_filter("Page size must be 1 through 100.").into()),
    };
    let unsupported = || {
        attach::fault(
            "unimplemented",
            "",
            "Migration Hub pagination is not available.",
        )
    };
    if input.contains_key("NextToken") {
        return Err(unsupported().into());
    }
    let tx = q.db.unchecked_transaction()?;
    let region = &q.call.region;
    if matches!(op, "ListMigrationTaskUpdates" | "ListDiscoveredResources") {
        let exists: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
            WHERE service='mgh' AND region=? AND kind='migrationTask' AND arn=?)",
            [region.as_str(), arn],
            |r| r.get(0),
        )?;
        if !exists {
            return Err(attach::missing("The migration task does not exist.").into());
        }
    }
    let mut items = Vec::new();
    let member = match op {
        "ListApplicationStates" => {
            let mut wanted = std::collections::BTreeSet::new();
            if let Some(Raw::Array(ids)) = q.input.get("ApplicationIds") {
                for value in ids {
                    let Raw::String(id) = value else {
                        return Err(attach::internal().into());
                    };
                    if !wanted.insert(id) {
                        return Err(invalid_filter("Repeated application ID.").into());
                    }
                }
            }
            let mut stmt = tx.prepare(
                "SELECT c.id,coalesce(s.status,'NOT_STARTED'),s.updated
                FROM aws_ads_configurations c LEFT JOIN aws_mgh_application_states s ON s.app=c.id
                WHERE c.region=?1 AND c.kind='APPLICATION'
                AND (?2='[]' OR c.id IN (SELECT value FROM json_each(?2))) ORDER BY c.id LIMIT ?3",
            )?;
            let mut rows = stmt.query(rusqlite::params![
                region,
                json!(wanted).to_string(),
                limit as i64 + 1
            ])?;
            while let Some(row) = rows.next()? {
                let mut doc = json!({"ApplicationId":row.get::<_,String>(0)?,"ApplicationStatus":row.get::<_,String>(1)?});
                if let Some(updated) = row.get::<_, Option<String>>(2)? {
                    doc["LastUpdatedTime"] = json!(updated);
                }
                items.push(doc);
            }
            "ApplicationStateList"
        }
        "ListDiscoveredResources" => {
            let mut stmt = tx.prepare(
                "SELECT server,description FROM aws_mgh_associations
                WHERE task=? ORDER BY server LIMIT ?",
            )?;
            let mut rows = stmt.query(rusqlite::params![arn, limit as i64 + 1])?;
            while let Some(row) = rows.next()? {
                let mut doc = json!({"ConfigurationId":row.get::<_,String>(0)?});
                let desc: String = row.get(1)?;
                if !desc.is_empty() {
                    doc["Description"] = json!(desc);
                }
                items.push(doc);
            }
            "DiscoveredResourceList"
        }
        "ListMigrationTaskUpdates" => {
            let mut stmt =
                tx.prepare("SELECT updated,state FROM aws_mgh_updates WHERE task=? LIMIT ?")?;
            let mut rows = stmt.query(rusqlite::params![arn, limit as i64 + 1])?;
            let mut updates = Vec::new();
            while let Some(row) = rows.next()? {
                let stamp: String = row.get(0)?;
                let state: Value = serde_json::from_str(&row.get::<_, String>(1)?)
                    .map_err(|_| attach::internal())?;
                updates.push((
                    parse(&stamp)?,
                    json!({
                        "UpdateDateTime":stamp,
                        "UpdateType":"MIGRATION_TASK_STATE_UPDATED",
                        "MigrationTaskState":state
                    }),
                ));
            }
            updates.sort_by_key(|(when, _)| std::cmp::Reverse(*when));
            items.extend(updates.into_iter().map(|(_, v)| v));
            "MigrationTaskUpdateList"
        }
        "ListMigrationTasks" => {
            let mut stmt = tx.prepare(
                "SELECT r.arn,r.name,r.parent,r.document FROM aws_catalog_resources r
                WHERE r.service='mgh' AND r.region=?1 AND r.kind='migrationTask' AND
                (?2='' OR EXISTS(SELECT 1 FROM aws_mgh_associations a JOIN aws_ads_configurations c ON c.id=a.server
                 WHERE a.task=r.arn AND c.region=r.region AND (c.id=?2 OR c.name=?2))) LIMIT ?3",
            )?;
            let mut rows = stmt.query(rusqlite::params![
                region,
                text(q.input, "ResourceName"),
                limit as i64 + 1
            ])?;
            let mut tasks = Vec::new();
            while let Some(row) = rows.next()? {
                let doc: Value = serde_json::from_str(&row.get::<_, String>(3)?)
                    .map_err(|_| attach::internal())?;
                let stamp = doc["UpdateDateTime"]
                    .as_str()
                    .ok_or_else(attach::internal)?;
                let mut item = json!({"MigrationTaskName":row.get::<_,String>(1)?,"ProgressUpdateStream":row.get::<_,String>(2)?,"UpdateDateTime":stamp});
                for key in ["Status", "ProgressPercent", "StatusDetail"] {
                    if let Some(value) = doc["Task"].get(key) {
                        item[key] = value.clone();
                    }
                }
                tasks.push(((parse(stamp)?, row.get::<_, String>(0)?), item));
            }
            tasks.sort_by(|a, b| b.0.cmp(&a.0));
            items.extend(tasks.into_iter().map(|(_, v)| v));
            "MigrationTaskSummaryList"
        }
        _ => return Err(attach::internal().into()),
    };
    if items.len() > limit {
        return Err(unsupported().into());
    }
    attach::reply(q, &json!({(member):items}))
}

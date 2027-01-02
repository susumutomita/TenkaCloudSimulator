//! Regional metadata kept outside the common catalog resource table.
use crate::{
    attach::{self, Attachment, Hook, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, page},
    value::{Canonical, Failure, stamp},
};
use serde_json::{Value, json};
use time::OffsetDateTime;

mod a2i;
pub(crate) mod applications;
pub(crate) mod appsync;
pub(crate) mod assets;
pub(crate) mod branches;
pub(crate) mod dashboard;
pub(crate) mod deployment_configs;
pub(crate) mod packages;
pub(crate) mod sampling;
pub(crate) use a2i::LOOPS;
mod collection;
pub(crate) mod configured_tables;
pub(crate) mod environments;
pub(crate) mod facets;
mod fields;
pub(crate) mod games;
pub(crate) mod geofence;
mod graph;
mod launch;
pub(crate) mod license;
pub(crate) mod meetings;
mod migration;
pub(crate) mod opensearch;
pub(crate) mod versions;
pub(crate) use migration::MIGRATION;
pub(crate) mod pools;
pub(crate) mod settings;

pub(crate) const GRAPHS: &[Attachment] = &[
    (
        "neptune-graph.CreateGraph.handle",
        Hook::Handle(graph::change),
    ),
    (
        "neptune-graph.UpdateGraph.handle",
        Hook::Handle(graph::change),
    ),
    (
        "neptune-graph.DeleteGraph.handle",
        Hook::Handle(graph::change),
    ),
    (
        "neptune-graph.CreateGraphSnapshot.handle",
        Hook::Handle(graph::change),
    ),
    (
        "neptune-graph.DeleteGraphSnapshot.handle",
        Hook::Handle(graph::change),
    ),
    (
        "neptune-graph.GetGraphSummary.handle",
        Hook::Handle(graph::summary),
    ),
    (
        "neptune-graph.TagResource.handle",
        Hook::Handle(graph::tags),
    ),
    (
        "neptune-graph.UntagResource.handle",
        Hook::Handle(graph::tags),
    ),
    (
        "neptune-graph.ListTagsForResource.handle",
        Hook::Handle(graph::tags),
    ),
    ("neptune-graph.GetGraph.handle", Hook::Handle(graph::read)),
    (
        "neptune-graph.GetGraphSnapshot.handle",
        Hook::Handle(graph::read),
    ),
    ("neptune-graph.ListGraphs.handle", Hook::Handle(graph::read)),
    (
        "neptune-graph.ListGraphSnapshots.handle",
        Hook::Handle(graph::read),
    ),
];
pub(crate) const DEPLOYMENTS: &[Attachment] = &[
    (
        "launch-wizard.GetDeployment.handle",
        Hook::Handle(launch::deployment),
    ),
    (
        "launch-wizard.DeleteDeployment.handle",
        Hook::Handle(launch::deployment),
    ),
    (
        "launch-wizard.ListDeploymentEvents.handle",
        Hook::Handle(launch::deployment),
    ),
    (
        "launch-wizard.TagResource.handle",
        Hook::Handle(launch::deployment),
    ),
    (
        "launch-wizard.UntagResource.handle",
        Hook::Handle(launch::deployment),
    ),
    (
        "launch-wizard.ListTagsForResource.handle",
        Hook::Handle(launch::deployment),
    ),
    (
        "launch-wizard.ListDeployments.handle",
        Hook::Handle(launch::list),
    ),
];
pub(crate) const PIPELINES: &[Attachment] = &[
    (
        "datapipeline.DescribePipelines.handle",
        Hook::Handle(pending_pipeline),
    ),
    (
        "datapipeline.DeletePipeline.handle",
        Hook::Handle(pending_pipeline),
    ),
    ("datapipeline.ListPipelines.handle", Hook::Handle(pipelines)),
    (
        "datapipeline.CreatePipeline.handle",
        Hook::Handle(pipeline_record),
    ),
    (
        "datapipeline.GetPipelineDefinition.handle",
        Hook::Handle(pipeline_record),
    ),
];
pub(crate) const COLLECTIONS: &[Attachment] = &[
    (
        "devops-guru.UpdateResourceCollection.handle",
        Hook::Handle(collection::read),
    ),
    (
        "devops-guru.GetResourceCollection.handle",
        Hook::Handle(collection::read),
    ),
];

pub(crate) const INDEX_FIELDS: &[Attachment] = &[
    (
        "cloudsearch.CreateDomain.handle",
        Hook::Handle(attach::generic),
    ),
    (
        "cloudsearch.DescribeDomains.handle",
        Hook::Handle(fields::domains),
    ),
    (
        "cloudsearch.DeleteDomain.handle",
        Hook::Handle(attach::generic),
    ),
    (
        "cloudsearch.DefineIndexField.handle",
        Hook::Handle(fields::change),
    ),
    (
        "cloudsearch.DeleteIndexField.handle",
        Hook::Handle(fields::change),
    ),
    (
        "cloudsearch.DescribeIndexFields.handle",
        Hook::Handle(fields::describe),
    ),
];

pub(crate) fn timestamp(ms: i64) -> Result<String> {
    let time = OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_err(|_| store::Error::Invalid("stored inventory timestamp"))?;
    Ok(stamp::format(time))
}

fn limit(input: &Input, default: usize) -> usize {
    match input.get("maxResults") {
        Some(Canonical::Integer(n)) => *n as usize,
        _ => default,
    }
}

// ListPipelines reads identifiers only. Pipelines with runs cannot be described here.
fn pipelines(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    let call = q.call;
    let after = match text(q.input, "marker") {
        "" => 0,
        token => page::page_after(token, call.name, &call.region, "").ok_or_else(|| {
            attach::fault(
                "validation",
                "InvalidRequestException",
                "The marker is not valid for this request.",
            )
        })?,
    };
    let mut statement = q.db.prepare(
        "SELECT seq,id,name FROM aws_dp_pipelines WHERE region=? AND seq>? ORDER BY seq LIMIT 26",
    )?;
    let mut rows = statement.query(rusqlite::params![call.region, after])?;
    let mut items = Vec::new();
    let mut last = 0;
    let mut out = json!({"hasMoreResults":false});
    while let Some(row) = rows.next()? {
        if items.len() == 25 {
            out["hasMoreResults"] = json!(true);
            out["marker"] = json!(page::page_token(call.name, &call.region, "", last));
            break;
        }
        last = row.get(0)?;
        items.push(json!({"id":row.get::<_,String>(1)?,"name":row.get::<_,String>(2)?}));
    }
    out["pipelineIdList"] = Value::Array(items);
    attach::reply(q, &out)
}

// Only the name and ARN are part of the inventory. No traffic evaluation.
pub(crate) fn firewalls(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    let mut vpcs = std::collections::BTreeSet::new();
    if let Some(Raw::Array(ids)) = q.input.get("VpcIds") {
        for id in ids {
            let Raw::String(id) = id else {
                return Err(attach::internal().into());
            };
            vpcs.insert(id.as_str());
        }
    }
    let scope = vpcs.iter().copied().collect::<Vec<_>>().join(",");
    let call = q.call;
    let mut after = if q.input.contains_key("NextToken") {
        page::page_after(text(q.input, "NextToken"), call.name, &call.region, &scope).ok_or_else(
            || {
                attach::fault(
                    "validation",
                    "InvalidRequestException",
                    "The NextToken is not valid for this request.",
                )
            },
        )?
    } else {
        0
    };
    let max = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) => *n as usize,
        _ => usize::MAX,
    };
    let mut out = json!({});
    let mut items = Vec::new();
    for row in store::read::list(q.db, "network-firewall", &call.region, "firewall", "")? {
        if row.seq <= after || !vpcs.is_empty() && !vpcs.contains(text(&row.document, "VpcId")) {
            continue;
        }
        if items.len() == max {
            out["NextToken"] = json!(page::page_token(call.name, &call.region, &scope, after));
            break;
        }
        items.push(json!({"FirewallName":row.name,"FirewallArn":row.arn}));
        after = row.seq;
    }
    out["Firewalls"] = Value::Array(items);
    attach::reply(q, &out)
}

pub(crate) const DISCOVERY: &[Attachment] = &[
    (
        "discovery.ListConfigurations.handle",
        Hook::Handle(discovery),
    ),
    (
        "discovery.DescribeImportTasks.handle",
        Hook::Handle(discovery),
    ),
    (
        "discovery.DescribeConfigurations.handle",
        Hook::Handle(discovery),
    ),
    (
        "discovery.BatchDeleteImportData.handle",
        Hook::Handle(discovery),
    ),
    (
        "discovery.GetDiscoverySummary.handle",
        Hook::Handle(discovery),
    ),
    (
        "discovery.StartBatchDeleteConfigurationTask.handle",
        Hook::Handle(discovery),
    ),
    (
        "discovery.DescribeBatchDeleteConfigurationTask.handle",
        Hook::Handle(discovery),
    ),
];
fn discovery(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    if q.call.region != "us-east-1" {
        return Err(attach::fault(
            "validation",
            "HomeRegionNotSetException",
            "The local Migration Hub inventory is served in us-east-1.",
        )
        .into());
    }
    if matches!(q.call.name, "ListConfigurations" | "DescribeImportTasks") {
        return migration::inventory_page(q, input);
    }
    if q.call.name == "DescribeConfigurations" {
        return migration::configurations(q);
    }
    if q.call.name == "BatchDeleteImportData" {
        return migration::delete_imports(q);
    }
    if q.call.name != "GetDiscoverySummary" {
        return migration::deletion(q);
    }
    let tx = q.db.unchecked_transaction()?;
    let (servers, apps, mapped) = tx.query_row(
        "SELECT count(*) FILTER(WHERE kind='SERVER'),count(*) FILTER(WHERE kind='APPLICATION'),
 count(*) FILTER(WHERE EXISTS(SELECT 1 FROM aws_ads_members m WHERE m.server=c.id))
 FROM aws_ads_configurations c WHERE region=?",
        [&q.call.region],
        |r| {
            Ok((
                r.get::<_, i64>(0)?,
                r.get::<_, i64>(1)?,
                r.get::<_, i64>(2)?,
            ))
        },
    )?;
    let mut out = json!({"servers":servers,"applications":apps,"serversMappedToApplications":mapped,"serversMappedtoTags":0});
    for (field, suffix, blocked) in [
        ("agentSummary", "Agents", "blackListed"),
        ("connectorSummary", "Connectors", "blackListed"),
        ("meCollectorSummary", "MeCollectors", "denyListed"),
        (
            "agentlessCollectorSummary",
            "AgentlessCollectors",
            "denyListed",
        ),
    ] {
        for counter in [
            "active",
            "healthy",
            blocked,
            "shutdown",
            "unhealthy",
            "total",
            "unknown",
        ] {
            out[field][format!("{counter}{suffix}")] = json!(0);
        }
    }
    let cutoff = (q.env.now - time::Duration::hours(1))
        .replace_nanosecond(0)
        .map_err(|_| attach::internal())?;
    let mut stmt = tx.prepare(
        "SELECT CASE WHEN health<>'SHUTDOWN' AND pinged<? THEN 'UNKNOWN'
 WHEN collecting THEN 'RUNNING' ELSE health END AS state,count(*) FROM (
 SELECT health,pinged,0 AS collecting FROM aws_ads_agents WHERE region=?
 UNION ALL SELECT health,pinged,collecting FROM aws_ads_collectors) GROUP BY state",
    )?;
    let mut rows = stmt.query(rusqlite::params![stamp::format(cutoff), q.call.region])?;
    let mut total = 0;
    while let Some(row) = rows.next()? {
        let key = match row.get::<_, String>(0)?.as_str() {
            "RUNNING" => "activeAgents",
            "HEALTHY" => "healthyAgents",
            "UNHEALTHY" => "unhealthyAgents",
            "SHUTDOWN" => "shutdownAgents",
            "UNKNOWN" => "unknownAgents",
            _ => return Err(attach::internal().into()),
        };
        let count = row.get::<_, i64>(1)?;
        total += count;
        out["agentSummary"][key] = json!(count);
    }
    out["agentSummary"]["totalAgents"] = json!(total);
    attach::reply(q, &out)
}

pub(crate) const GROUPS: &[Attachment] = &[
    ("scheduler.DeleteSchedule", Hook::Handle(group)),
    ("scheduler.CreateScheduleGroup", Hook::Handle(group)),
    ("scheduler.GetScheduleGroup", Hook::Handle(group)),
    ("scheduler.ListScheduleGroups", Hook::Handle(group)),
    ("scheduler.ListScheduleGroups.keep", Hook::Keep(name_prefix)),
    ("scheduler.DeleteScheduleGroup", Hook::Handle(group)),
    ("scheduler.TagResource", Hook::Handle(group)),
    ("scheduler.UntagResource", Hook::Handle(group)),
    ("scheduler.ListTagsForResource", Hook::Handle(group)),
    ("scheduler.ListSchedules", Hook::Handle(group)),
    ("scheduler.ListSchedules.keep", Hook::Keep(name_prefix)),
    ("scheduler.GetSchedule", Hook::Handle(group)),
];

fn name_prefix(input: &Input, doc: &Fields) -> bool {
    match input.get("NamePrefix") {
        Some(Canonical::String(name)) => text(doc, "Name").starts_with(name),
        _ => true,
    }
}

// Scheduler creates the regional default before the ordinary catalog operation.
// This is a write of its own, as in Go (provideBuiltIn): every Region has the
// group, whatever becomes of the request that first asks for it.
// Schedule creation, planning and delivery are not provided here.
fn group(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let name = q.call.name;
    if name == "DeleteScheduleGroup" && text(q.input, "Name") == "default" {
        return Err(Failure::from(crate::raw::Fault::invalid(
            "The default schedule group cannot be deleted.",
        ))
        .into());
    }
    let res = q
        .call
        .service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == "scheduleGroup" && r["BuiltIn"] == json!(["default"]))
        .ok_or_else(attach::internal)?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    if !store::read::name_taken(
        &tx,
        "scheduler",
        &q.call.region,
        "scheduleGroup",
        "",
        "default",
    )? {
        let mut row = store::Row {
            service: "scheduler".into(),
            region: q.call.region.clone(),
            kind: "scheduleGroup".into(),
            id: "default".into(),
            name: "default".into(),
            ..Default::default()
        };
        row.arn = q
            .env
            .arn(crate::members::text(res, "ARN"), &row, None, &Fields::new());
        row.document
            .insert("Name".into(), Raw::String(row.name.clone()));
        row.document
            .insert("Arn".into(), Raw::String(row.arn.clone()));
        for (key, v) in res["Generate"].as_object().ok_or_else(attach::internal)? {
            let value = q
                .env
                .generated(v, &row, None)
                .map_err(|_| attach::internal())?
                .ok_or_else(attach::internal)?;
            row.document.insert(key.clone(), value);
        }
        crate::admit::insert(&tx, res, &mut row, None)?;
    }
    crate::mutation::commit(q.call.request, tx)?;
    if matches!(name, "GetSchedule" | "DeleteSchedule") && !input.contains_key("GroupName") {
        let mut fields = q.input.clone();
        fields.insert("GroupName".into(), Raw::String("default".into()));
        let mut args = input.clone();
        args.insert("GroupName".into(), Canonical::String("default".into()));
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
        return attach::generic(&mut local, &args, out);
    }
    attach::generic(q, input, out)
}

// Reads of a saved definition have no side effects. In particular, do not
// settle runs here, even when the requested version is "active".
fn pipeline_record(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    use rusqlite::OptionalExtension;
    let invalid = |message: String| attach::fault("validation", "InvalidRequestException", message);
    let region = &q.call.region;
    if q.call.name == "CreatePipeline" {
        if matches!(q.input.get("tags"),Some(Raw::Array(tags)) if !tags.is_empty()) {
            return Err(
                invalid("Tags are not supported by the local Data Pipeline.".into()).into(),
            );
        }
        q.auth.authorize("*")?;
        let name = text(q.input, "name");
        let unique = text(q.input, "uniqueId");
        let tx = crate::mutation::begin(q.call.request, q.db)?;
        let existing: Option<String> = tx
            .query_row(
                "SELECT id FROM aws_dp_pipelines WHERE region=? AND name=? AND unique_id=?",
                [region.as_str(), name, unique],
                |row| row.get(0),
            )
            .optional()?;
        let id = if let Some(id) = existing {
            id
        } else {
            let count: i64 = tx.query_row(
                "SELECT count(*) FROM aws_dp_pipelines WHERE region=?",
                [region],
                |r| r.get(0),
            )?;
            if count >= 100 {
                return Err(invalid("At most 100 pipelines can exist in a Region.".into()).into());
            }
            let mut bytes = [0; 19];
            q.env
                .entropy
                .fill(&mut bytes)
                .map_err(|_| attach::internal())?;
            let mut id = String::from("df-");
            for byte in bytes {
                id.push(b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"[usize::from(byte) % 36] as char);
            }
            let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
            store::write::exactly_one(tx.execute(
 "INSERT INTO aws_dp_pipelines(region,id,name,unique_id,description,created_ms) VALUES(?,?,?,?,?,?)",
 rusqlite::params![region,id,name,unique,text(q.input,"description"),now]))?;
            id
        };
        let output = attach::reply(q, &json!({"pipelineId":id}))?;
        crate::mutation::commit(q.call.request, tx)?;
        return Ok(output);
    }
    let id = text(q.input, "pipelineId");
    q.auth.authorize(&format!(
        "arn:aws:datapipeline:{region}:{}:pipeline/{id}",
        q.env.account
    ))?;
    let active = match q.input.get("version") {
        None => false,
        Some(Raw::String(v)) if v == "latest" => false,
        Some(Raw::String(v)) if v == "active" => true,
        _ => return Err(invalid("version must be latest or active.".into()).into()),
    };
    let raw: Option<String> =
        q.db.query_row(
            "SELECT latest,active FROM aws_dp_pipelines WHERE region=? AND id=?",
            [region.as_str(), id],
            |row| row.get(usize::from(active)),
        )
        .optional()?
        .ok_or_else(|| {
            attach::fault(
                "notfound",
                "PipelineNotFoundException",
                format!("Pipeline {id} does not exist."),
            )
        })?;
    if active && raw.is_none() {
        return Err(invalid(format!(
            "Pipeline {id} has never been activated; it has no active definition."
        ))
        .into());
    }
    let objects: Vec<Value> =
        serde_json::from_str(raw.as_deref().unwrap_or("[]")).map_err(|_| attach::internal())?;
    attach::reply(q, &json!({"pipelineObjects":objects}))
}

// A pipeline with a run may need to settle it before description or deletion.
// Only unactivated records with no run history are owned by this path.
fn pending_pipeline(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    use rusqlite::OptionalExtension;
    let delete = q.call.name == "DeletePipeline";
    let ids = if delete {
        vec![text(q.input, "pipelineId")]
    } else {
        let Some(Raw::Array(raw)) = q.input.get("pipelineIds") else {
            return Err(attach::internal().into());
        };
        if raw.is_empty() {
            q.auth.authorize("*")?;
            return Err(attach::fault(
                "validation",
                "InvalidRequestException",
                "Name at least one pipeline identifier.",
            )
            .into());
        }
        if raw.len() > 25 {
            return Err(attach::fault(
                "validation",
                "InvalidRequestException",
                "At most 25 pipeline identifiers can be described at once.",
            )
            .into());
        }
        raw.iter()
            .map(|v| match v {
                Raw::String(id) => Ok(id.as_str()),
                _ => Err(attach::internal()),
            })
            .collect::<std::result::Result<Vec<_>, _>>()?
    };
    let region = &q.call.region;
    for id in &ids {
        q.auth.authorize(&format!(
            "arn:aws:datapipeline:{region}:{}:pipeline/{id}",
            q.env.account
        ))?;
    }
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let mut descriptions = Vec::new();
    for id in ids {
        let (seq, name, unique, description, pending) = tx
            .query_row(
                "SELECT seq,name,unique_id,description,
                activated=0 AND deactivated=0 AND active IS NULL
                AND NOT EXISTS(SELECT 1 FROM aws_dp_runs WHERE pipeline=p.seq)
             FROM aws_dp_pipelines p WHERE region=? AND id=?",
                [region.as_str(), id],
                |row| {
                    Ok((
                        row.get::<_, i64>(0)?,
                        row.get::<_, String>(1)?,
                        row.get::<_, String>(2)?,
                        row.get::<_, Option<String>>(3)?,
                        row.get::<_, bool>(4)?,
                    ))
                },
            )
            .optional()?
            .ok_or_else(|| {
                attach::fault(
                    "notfound",
                    "PipelineNotFoundException",
                    format!("Pipeline {id} does not exist."),
                )
            })?;
        if !pending {
            return Err(attach::fault(
                "unimplemented",
                "",
                "Only pending pipelines without runs are supported.",
            )
            .into());
        }
        if delete {
            store::write::exactly_one(
                tx.execute("DELETE FROM aws_dp_pipelines WHERE seq=?", [seq]),
            )?;
        } else {
            let mut doc = json!({"pipelineId":id,"name":name,"fields":[
                {"key":"@pipelineState","stringValue":"PENDING"},
                {"key":"@accountId","stringValue":q.env.account},
                {"key":"uniqueId","stringValue":unique}
            ]});
            if let Some(description) = description.filter(|v| !v.is_empty()) {
                doc["description"] = json!(description);
            }
            descriptions.push(doc);
        }
    }
    let out = if delete {
        Fields::new()
    } else {
        attach::reply(q, &json!({"pipelineDescriptionList":descriptions}))?
    };
    crate::mutation::commit(q.call.request, tx)?;
    Ok(out)
}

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

mod collection;
pub(crate) mod environments;
mod fields;
pub(crate) mod geofence;
mod graph;
mod launch;
pub(crate) mod pools;

pub(crate) const GRAPHS: &[Attachment] = &[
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
pub(crate) const DEPLOYMENTS: &[Attachment] = &[(
    "launch-wizard.ListDeployments.handle",
    Hook::Handle(launch::list),
)];
pub(crate) const PIPELINES: &[Attachment] =
    &[("datapipeline.ListPipelines.handle", Hook::Handle(pipelines))];
pub(crate) const COLLECTIONS: &[Attachment] = &[(
    "devops-guru.GetResourceCollection.handle",
    Hook::Handle(collection::read),
)];

pub(crate) const INDEX_FIELDS: &[Attachment] = &[(
    "cloudsearch.DescribeIndexFields.handle",
    Hook::Handle(fields::describe),
)];

fn timestamp(ms: i64) -> Result<String> {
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

// ListPipelines reads identifiers only. Describing a pipeline can start a due run.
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

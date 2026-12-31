//! Configuration only. Go mediaConvertPrepare handles CreateJob exclusively.
//! Keep the default queue, reference checks and queue counters without running jobs.
use crate::{
    Service, admit,
    dispatch::{Context, Fields},
    lookup::Lookup,
    members::text,
    mutation,
    project::{Hooks, View},
    raw::{Fault, Raw},
    references,
    store::{self, Row, read},
    value::Failure,
};
use rusqlite::Connection;
use serde_json::Value;

const MODEL: &str = "mediaconvert";

pub(super) fn queue_resource(service: &Service, res: &Value) -> bool {
    service.definition().model == MODEL
        && res["Kind"] == "queue"
        && res["At"] == "mediaconvert.Resources.queue.at"
        && res["BuiltIn"] == serde_json::json!(["Default"])
        && res["ParentService"].is_null()
        && res
            .as_object()
            .is_some_and(|m| m.iter().all(|(k, v)| k == "At" || !service.is_callback(v)))
}

pub(crate) fn metadata(service: &Service, name: &str, spec: &Value) -> bool {
    let d = service.definition();
    if d.model != MODEL
        || !d
            .attributes
            .get("Preflight")
            .is_some_and(|v| v == "mediaconvert.preflight")
        || !d.resources.iter().any(|r| queue_resource(service, r))
        || d.resources
            .iter()
            .any(|r| r.get("BuiltIn").is_some() && r["Kind"] != "queue")
        || spec["Name"] != name
    {
        return false;
    }
    let resource = text(spec, "Resource");
    let kind = text(spec, "Kind");
    match (resource, name, kind) {
        ("queue", "CreateQueue", "create")
        | ("jobTemplate", "CreateJobTemplate", "create")
        | ("preset", "CreatePreset", "create") => spec["Check"] == format!("{MODEL}.{name}.check"),
        ("queue", "GetQueue", "read")
        | ("jobTemplate", "GetJobTemplate", "read")
        | ("preset", "GetPreset", "read")
        | ("jobTemplate", "UpdateJobTemplate", "update")
        | ("preset", "UpdatePreset", "update")
        | ("jobTemplate", "DeleteJobTemplate", "delete")
        | ("preset", "DeletePreset", "delete") => spec["Lookup"] == "Name",
        ("queue", "ListQueues", "list") => true,
        ("job", "GetJob", "read") => {
            spec["Lookup"] == "Id" && spec.as_object().is_some_and(|m| m.len() == 4)
        }
        ("jobTemplate", "ListJobTemplates", "list") | ("preset", "ListPresets", "list") => {
            spec["Filters"]["Category"] == "Category"
        }
        ("queue", "UpdateQueue", "update") => {
            spec["Lookup"] == "Name"
                && spec["Check"] == "mediaconvert.UpdateQueue.check"
                && spec["Merged"] == "mediaconvert.UpdateQueue.merged"
                && spec.as_object().is_some_and(|m| m.len() == 8)
        }
        ("queue", "DeleteQueue", "delete") => {
            spec["Lookup"] == "Name"
                && spec["CheckInUse"] == "mediaconvert.DeleteQueue.checkInUse"
                && spec.as_object().is_some_and(|m| m.len() == 5)
        }
        _ => false,
    }
}

fn bad_request(message: &str) -> Failure {
    Failure {
        code: Some("BadRequestException".into()),
        fields: Fields::new(),
        fault: Fault::invalid(message),
    }
}

pub(super) fn check(fields: &Fields) -> Result<(), Failure> {
    if matches!(fields.get("PricingPlan"),Some(Raw::String(plan)) if plan=="RESERVED")
        || fields.contains_key("ReservationPlanSettings")
    {
        return Err(bad_request(
            "Reserved queues are a purchase and are not available in the simulator.",
        ));
    }
    if matches!(fields.get("Tags"),Some(Raw::Object(tags)) if !tags.is_empty()) {
        return Err(bad_request(
            "The simulator does not implement the MediaConvert tag APIs, so tags cannot be stored.",
        ));
    }
    Ok(())
}

pub(super) fn provide_default(q: &mut Lookup<'_, '_, '_, '_>) -> references::Result<()> {
    let service = q.call.service;
    let res = service
        .definition()
        .resources
        .iter()
        .find(|r| queue_resource(service, r))
        .ok_or(store::Error::Invalid("missing queue declaration"))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    if !read::name_taken(&tx, MODEL, &q.call.region, "queue", "", "Default")? {
        let mut row = Row {
            service: MODEL.into(),
            region: q.call.region.clone(),
            kind: "queue".into(),
            id: "Default".into(),
            name: "Default".into(),
            ..Row::default()
        };
        row.arn = q.env.arn(text(res, "ARN"), &row, None, &Fields::new());
        row.document
            .insert("Arn".into(), Raw::String(row.arn.clone()));
        row.document
            .insert("Name".into(), Raw::String(row.name.clone()));
        for (member, gen_value) in res["Generate"]
            .as_object()
            .ok_or(store::Error::Invalid("missing queue defaults"))?
        {
            let value = q
                .env
                .generated(gen_value, &row, None)
                .map_err(|_| store::Error::Invalid("queue default"))?
                .ok_or(store::Error::Invalid("empty queue default"))?;
            row.document.insert(member.clone(), value);
        }
        row.document
            .insert("Type".into(), Raw::String("SYSTEM".into()));
        admit::insert(&tx, res, &mut row, None)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(())
}

/// Apply the generated queue At callback only to an exact supported route.
pub(crate) fn system(call: &Context<'_>, res: &Value, rows: &mut [Row]) -> bool {
    if !metadata(call.service, call.name, call.spec)
        || call.spec["Resource"] != "queue"
        || !queue_resource(call.service, res)
    {
        return false;
    }
    for row in rows {
        if row.name == "Default" {
            row.document
                .insert("Type".into(), Raw::String("SYSTEM".into()));
        }
    }
    true
}

pub(crate) fn mutable(row: &Row) -> store::Result<()> {
    if row.name == "Default"
        || matches!(row.document.get("Type"),Some(Raw::String(kind)) if kind=="SYSTEM")
    {
        return Err(Fault::invalid(
            "The queue Default is a system queue, which cannot be modified or deleted.",
        )
        .into());
    }
    Ok(())
}

pub(crate) fn unused(db: &Connection, row: &Row) -> store::Result<()> {
    mutable(row)?;
    let count: i64 = db.query_row(
        "SELECT count(*) FROM aws_mediaconvert_work WHERE queue=?1",
        [&row.arn],
        |r| r.get(0),
    )?;
    if count > 0 {
        return Err(store::Error::Fault(Fault {
            kind: "dependents".into(),
            message: format!(
                "The queue has {count} unprocessed jobs. Cancel them or let them end first."
            ),
        }));
    }
    Ok(())
}

pub(super) struct Counts<'a>(pub &'a Connection);
impl Hooks for Counts<'_> {
    fn decorate(
        &mut self,
        view: View,
        call: &Context<'_>,
        _: &Value,
        row: &Row,
        _: &str,
        doc: &mut Fields,
    ) -> Result<(), Failure> {
        if view != View::MediaConvertCounts
            || row.service != MODEL
            || row.kind != "queue"
            || call.service.definition().model != MODEL
        {
            return Err(Fault {
                kind: "unimplemented".into(),
                message: "Unsupported queue view".into(),
            }
            .into());
        }
        let counts: rusqlite::Result<(i64, i64)> = self.0.query_row(
            "SELECT count(*) FILTER (WHERE attempts=0), count(*) FILTER (WHERE attempts>0)
             FROM aws_mediaconvert_work WHERE queue=?1",
            [&row.arn],
            |r| Ok((r.get(0)?, r.get(1)?)),
        );
        match counts {
            Ok((waiting, running)) => {
                doc.insert(
                    "SubmittedJobsCount".into(),
                    Raw::Number(waiting.to_string()),
                );
                doc.insert(
                    "ProgressingJobsCount".into(),
                    Raw::Number(running.to_string()),
                );
            }
            Err(_) => {
                doc.remove("SubmittedJobsCount");
                doc.remove("ProgressingJobsCount");
            }
        }
        Ok(())
    }
}

#[cfg(all(test, any(feature = "all-services", feature = "service-mediaconvert")))]
#[test]
fn only_metadata_is_advertised() {
    let service = crate::load(MODEL).unwrap();
    let (enabled, _) = crate::describe::advertised(&service);
    assert_eq!(
        enabled,
        [
            "CreateQueue",
            "GetQueue",
            "ListQueues",
            "UpdateQueue",
            "DeleteQueue",
            "CreateJobTemplate",
            "GetJobTemplate",
            "ListJobTemplates",
            "UpdateJobTemplate",
            "DeleteJobTemplate",
            "CreatePreset",
            "GetPreset",
            "ListPresets",
            "UpdatePreset",
            "DeletePreset",
            "GetJob"
        ]
    );
}

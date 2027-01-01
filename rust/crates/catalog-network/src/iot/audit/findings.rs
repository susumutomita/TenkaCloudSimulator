//! The stored findings of audits.
use super::super::{
    BY_TOKEN, Item, answer, fields, flag, given, not_found, object, paged, refuse, scope, shown,
    words,
};
use super::{checks::check, cutoff, period};
use rusqlite::{params_from_iter, types::Value};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::Error::Database,
    value::Failure,
};

pub(in crate::iot) const HOOKS: &[Attachment] = &[
    ("iot.DescribeAuditFinding.handle", Hook::Handle(describe)),
    ("iot.ListAuditFindings.handle", Hook::Handle(list)),
];

/// The findings that are still kept, newest first.
fn findings(q: &Lookup<'_, '_, '_, '_>, filter: &str, args: Vec<Value>) -> Result<Vec<Item>> {
    let mut all = vec![
        Value::from(q.call.region.to_string()),
        Value::from(cutoff(q)),
    ];
    all.extend(args);
    let mut statement = q
        .db
        .prepare(&format!("SELECT f.seq,f.id,f.name,f.code,f.reason,f.resource,t.id,t.started FROM aws_iot_audit_findings f
            JOIN aws_iot_audit_tasks t ON t.region=f.region AND t.id=f.task WHERE t.region=? AND t.started>=?{filter} ORDER BY f.seq DESC"))
        .map_err(Database)?;
    let mut rows = statement.query(params_from_iter(all)).map_err(Database)?;
    let mut items = Vec::new();
    while let Some(row) = rows.next().map_err(Database)? {
        let of = |column| row.get::<_, String>(column).map_err(Database);
        let (name, resource) = (of(2)?, of(5)?);
        let resource = raw::json_object(resource.as_bytes()).map_err(Failure::from)?;
        let at = shown(row.get(7).map_err(Database)?)?;
        let (severity, kind) =
            check(&name).map_or(("", ""), |check| (check.severity, check.resource));
        let finding = object([
            ("findingId", words(of(1)?)),
            ("taskId", words(of(6)?)),
            ("checkName", words(name)),
            ("taskStartTime", at.clone()),
            ("findingTime", at),
            ("severity", words(severity)),
            (
                "nonCompliantResource",
                object([
                    ("resourceType", words(kind)),
                    ("resourceIdentifier", Raw::Object(resource)),
                ]),
            ),
            ("relatedResources", Raw::Array(Vec::new())),
            ("reasonForNonCompliance", words(of(4)?)),
            ("reasonForNonComplianceCode", words(of(3)?)),
            ("isSuppressed", Raw::Bool(false)),
        ]);
        items.push((row.get(0).map_err(Database)?, finding));
    }
    Ok(items)
}

fn describe(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let id = text(q.input, "findingId");
    let found = findings(q, " AND f.id=?", vec![Value::from(id.to_owned())])?;
    let (_, finding) = found
        .into_iter()
        .next()
        .ok_or_else(|| not_found(format!("The audit finding {id} does not exist.")))?;
    answer(q, fields([("finding", finding)]))
}

/// The conditions that a resource identifier sets on the stored one.
fn matching(at: &str, members: &Fields, filter: &mut String, args: &mut Vec<Value>) {
    for (name, value) in members {
        let at = format!("{at}.{name}");
        let value = match value {
            Raw::Object(nested) => {
                matching(&at, nested, filter, args);
                continue;
            }
            Raw::String(text) | Raw::Number(text) => Value::from(text.clone()),
            Raw::Bool(value) => Value::from(*value),
            _ => Value::Null,
        };
        filter.push_str(" AND json_extract(f.resource,?)=?");
        args.extend([Value::from(at), value]);
    }
}

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let task = given(q.input, "taskId");
    let (from, to) = (
        q.input.contains_key("startTime"),
        q.input.contains_key("endTime"),
    );
    if task.is_some() == (from || to) || from != to {
        return Err(refuse("Specify either taskId, or startTime and endTime.").into());
    }
    let (start, end) = period(input)?;
    let (mut filter, mut args) = match task {
        Some(task) => (
            String::from(" AND t.id=?"),
            vec![Value::from(task.to_owned())],
        ),
        None => (
            String::from(" AND t.started BETWEEN ? AND ?"),
            vec![Value::from(start), Value::from(end)],
        ),
    };
    if let Some(name) = given(q.input, "checkName") {
        filter.push_str(" AND f.name=?");
        args.push(Value::from(name.to_owned()));
    }
    if flag(q.input, "listSuppressedFindings") {
        filter.push_str(" AND 0"); // no suppression can be created
    }
    if let Some(Raw::Object(resource)) = q.input.get("resourceIdentifier") {
        matching("$", resource, &mut filter, &mut args);
    }
    let items = findings(q, &filter, args)?;
    paged(q, items, &scope(input)?, false, &BY_TOKEN, "findings")
}

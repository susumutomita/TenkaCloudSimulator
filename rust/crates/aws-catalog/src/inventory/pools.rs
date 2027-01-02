//! Private Device Farm pool definitions scoped to their project.
//! Rules are validated and stored, never evaluated against devices.
use super::*;
use crate::{
    mutation,
    store::{Row, read, write},
};
use rusqlite::{Transaction, params};

const MODEL: &str = "devicefarm";
fn project_tags(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let arn = text(q.input, "ResourceARN");
    if !arn
        .split_once(":project:")
        .is_some_and(|(_, id)| !id.is_empty() && !id.contains('/'))
    {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Only local project tags are supported.",
        )
        .into());
    }
    attach::generic(q, input, out)
}

pub(crate) const HOOKS: &[Attachment] = &[
    ("devicefarm.TagResource", Hook::Handle(project_tags)),
    ("devicefarm.UntagResource", Hook::Handle(project_tags)),
    ("devicefarm.ListTagsForResource", Hook::Handle(project_tags)),
    ("devicefarm.CreateDevicePool.handle", Hook::Handle(serve)),
    ("devicefarm.GetDevicePool.handle", Hook::Handle(serve)),
    ("devicefarm.UpdateDevicePool.handle", Hook::Handle(serve)),
    ("devicefarm.DeleteDevicePool.handle", Hook::Handle(serve)),
    ("devicefarm.ListDevicePools.handle", Hook::Handle(serve)),
];

fn argument(message: impl Into<String>) -> Failure {
    attach::fault("validation", "ArgumentException", message)
}

fn validate_text(label: &str, value: &str, lines: bool) -> Result<()> {
    if value
        .bytes()
        .any(|c| c.is_ascii_control() && !(lines && matches!(c, b'\n' | b'\r' | b'\t')))
    {
        return Err(argument(format!("{label} must not contain control characters.")).into());
    }
    Ok(())
}

fn operator_valid(attribute: &str, operator: &str) -> bool {
    match attribute {
        "APPIUM_VERSION" | "INSTANCE_LABELS" => operator == "CONTAINS",
        "AVAILABILITY" | "FLEET_TYPE" | "REMOTE_ACCESS_ENABLED" | "REMOTE_DEBUG_ENABLED" => {
            operator == "EQUALS"
        }
        "INSTANCE_ARN" => matches!(operator, "IN" | "NOT_IN"),
        "MODEL" if operator == "CONTAINS" => true,
        "OS_VERSION"
            if matches!(
                operator,
                "GREATER_THAN" | "GREATER_THAN_OR_EQUALS" | "LESS_THAN" | "LESS_THAN_OR_EQUALS"
            ) =>
        {
            true
        }
        "ARN" | "FORM_FACTOR" | "MANUFACTURER" | "MODEL" | "OS_VERSION" | "PLATFORM" => {
            matches!(operator, "EQUALS" | "IN" | "NOT_IN")
        }
        _ => false,
    }
}

fn validate(input: &Fields) -> Result<()> {
    validate_text("name", text(input, "name"), false)?;
    validate_text("description", text(input, "description"), true)?;
    if let Some(Raw::Array(rules)) = input.get("rules") {
        for (index, rule) in rules.iter().enumerate() {
            let Raw::Object(fields) = rule else {
                return Err(crate::authorize::internal().into());
            };
            let attribute = text(fields, "attribute");
            let operator = text(fields, "operator");
            if attribute.is_empty()
                || operator.is_empty()
                || !matches!(fields.get("value"), Some(Raw::String(_)))
            {
                return Err(argument(format!(
                    "Rule {} needs attribute, operator and value.",
                    index + 1
                ))
                .into());
            }
            if !operator_valid(attribute, operator) {
                return Err(argument(format!(
                    "The {attribute} attribute does not support the {operator} operator."
                ))
                .into());
            }
            validate_text("The rule value", text(fields, "value"), false)?;
        }
    }
    if input.contains_key("maxDevices") && input.contains_key("clearMaxDevices") {
        return Err(
            argument("maxDevices and clearMaxDevices cannot be used in the same request.").into(),
        );
    }
    Ok(())
}

fn find(tx: &Transaction<'_>, region: &str, kind: &str, arn: &str) -> Result<Row> {
    match read::find_arn(tx, MODEL, arn) {
        Ok(row) if row.kind == kind && row.region == region => Ok(row),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let label = if kind == "project" {
                "project"
            } else {
                "device pool"
            };
            Err(attach::fault(
                "notfound",
                "NotFoundException",
                format!("The {label} {arn} was not found."),
            )
            .into())
        }
        Err(e) => Err(e.into()),
    }
}

fn list(q: &Lookup, tx: &Transaction<'_>, arn: &str) -> Result<Fields> {
    let region = &q.call.region;
    let kind = text(q.input, "type");
    let scope = format!("{arn}\0{kind}");
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => page::page_after(token, q.call.name, region, &scope)
            .ok_or_else(|| argument("The nextToken is not valid for this request."))?,
        _ => 0,
    };
    let parent = find(tx, region, "project", arn)?;
    let mut out = Fields::new();
    let mut items = vec![];
    let mut last = after;
    if kind != "CURATED" {
        for row in read::list(tx, MODEL, region, "devicePool", &parent.id)? {
            if row.seq <= after {
                continue;
            }
            if items.len() == 50 {
                out.insert(
                    "nextToken".into(),
                    Raw::String(page::page_token(q.call.name, region, &scope, last)),
                );
                break;
            }
            last = row.seq;
            items.push(Raw::Object(row.document));
        }
    }
    out.insert("devicePools".into(), Raw::Array(items));
    Ok(out)
}

fn apply(row: &mut Row, input: &Fields) {
    for key in ["name", "description", "maxDevices", "rules"] {
        if let Some(value) = input.get(key) {
            row.document.insert(key.into(), value.clone());
        }
    }
    if input.get("clearMaxDevices") == Some(&Raw::Bool(true)) {
        row.document.remove("maxDevices");
    }
    row.name = text(&row.document, "name").to_owned();
}

fn reply(row: Row) -> Fields {
    Fields::from([("devicePool".into(), Raw::Object(row.document))])
}

fn serve(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let op = q.call.name;
    let region = &q.call.region;
    if matches!(op, "CreateDevicePool" | "UpdateDevicePool") {
        validate(q.input)?;
    }
    let arn = text(
        q.input,
        if op == "CreateDevicePool" {
            "projectArn"
        } else {
            "arn"
        },
    );
    q.auth.authorize(arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let response = match op {
        "CreateDevicePool" => {
            let parent = find(&tx, region, "project", arn)?;
            if read::count_kind(&tx, MODEL, region, "devicePool", &parent.id)? >= 100 {
                return Err(attach::fault(
                    "limit",
                    "LimitExceededException",
                    "A project holds at most 100 device pools in the simulator.",
                )
                .into());
            }
            let id = attach::issue(q, "uuid")?;
            let arn = format!(
                "arn:aws:devicefarm:{region}:{}:devicepool:{}/{id}",
                q.env.account, parent.id
            );
            let mut row = Row {
                service: MODEL.into(),
                region: region.clone(),
                kind: "devicePool".into(),
                id,
                parent: parent.id,
                arn: arn.clone(),
                seq: write::next_seq(&tx)?,
                ..Default::default()
            };
            apply(&mut row, q.input);
            row.document.insert("arn".into(), Raw::String(arn));
            row.document
                .insert("type".into(), Raw::String("PRIVATE".into()));
            write::insert_row(&tx, &row)?;
            reply(row)
        }
        "UpdateDevicePool" => {
            let mut pool = find(&tx, region, "devicePool", arn)?;
            apply(&mut pool, q.input);
            write::exactly_one(tx.execute(
                "UPDATE aws_catalog_resources SET name=?
                 WHERE service=? AND arn=? AND seq=? AND generation=?",
                params![pool.name, MODEL, arn, pool.seq, pool.generation],
            ))?;
            write::update_row(&tx, &pool)?;
            reply(pool)
        }
        "GetDevicePool" => reply(find(&tx, region, "devicePool", arn)?),
        "DeleteDevicePool" => {
            write::delete_row(&tx, &find(&tx, region, "devicePool", arn)?)?;
            Fields::new()
        }
        "ListDevicePools" => list(q, &tx, arn)?,
        _ => return Err(crate::authorize::internal().into()),
    };
    let result = attach::output(q, response)?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}

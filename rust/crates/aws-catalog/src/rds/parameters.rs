//! Only user-set values exist. Parameters and their events commit together.
use super::{checks, events};
use crate::{
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row, read, write},
    value::Failure,
};
use rusqlite::{Connection, Transaction};
use std::collections::BTreeSet;
use time::OffsetDateTime;

#[cfg(test)]
mod tests;
const NAME: &str = "DBParameterGroupName";
const VALUES: &str = "SimulatorParameters";
const MODIFY: &str = "ModifyDBParameterGroup";
const RESET: &str = "ResetDBParameterGroup";
const DESCRIBE: &str = "DescribeDBParameters";
const NOTE: &str = "Set by ModifyDBParameterGroup. The simulator keeps only changed values: it has no list of this engine's parameters or default values and applies none to a database.";

fn string<'a>(fields: &'a Fields, key: &str) -> Option<&'a str> {
    match fields.get(key) {
        Some(Raw::String(v)) => Some(v),
        _ => None,
    }
}
fn items(input: &Fields) -> &[Raw] {
    match input.get("Parameters") {
        Some(Raw::Array(a)) => a,
        _ => &[],
    }
}
fn printable(value: &str, min: usize, max: usize) -> bool {
    (min..=max).contains(&value.chars().count()) && !value.chars().any(char::is_control)
}

pub fn check(op: &str, v: &mut Fields) -> std::result::Result<(), Failure> {
    if op == DESCRIBE {
        match string(v,"Source"){
            None|Some("user")=>{},
            Some(source@("system"|"engine-default"))=>return Err(Fault::invalid(format!("Source {source} is not supported: the simulator keeps only the values that ModifyDBParameterGroup set (Source user) and has no list of default parameters.")).into()),
            Some(_)=>return Err(Fault::invalid("Source must be user, system or engine-default.").into()),
        }
        checks::no_filters(v)?;
        checks::lower(v, NAME);
        return checks::max_records(v);
    }
    checks::lower(v, NAME);
    let list = items(v);
    match op {
        MODIFY if list.is_empty() => {
            return Err(Fault::invalid("Parameters must name at least one parameter.").into());
        }
        RESET => match (list.is_empty(), v.get("ResetAllParameters")) {
            (false, Some(Raw::Bool(true))) => {
                return Err(Fault::invalid(
                    "Specify either Parameters or ResetAllParameters true, not both.",
                )
                .into());
            }
            (true, Some(Raw::Bool(false))) => {
                return Err(Fault::invalid(
                    "Parameters is required when ResetAllParameters is false.",
                )
                .into());
            }
            _ => {}
        },
        MODIFY => {}
        _ => return Err(internal()),
    }
    if list.len() > 20 {
        return Err(Fault::invalid("At most 20 parameters can be changed in one request.").into());
    }
    let mut seen = BTreeSet::new();
    let empty = Fields::new();
    for item in list {
        let fields = if let Raw::Object(fields) = item {
            fields
        } else {
            &empty
        };
        for key in fields.keys() {
            if !matches!(key.as_str(), "ParameterName" | "ApplyMethod")
                && (key != "ParameterValue" || op != MODIFY)
            {
                return Err(Fault::invalid(format!(
                    "{key} of a parameter cannot be set by this operation."
                ))
                .into());
            }
        }
        let name = string(fields, "ParameterName").unwrap_or_default();
        if !printable(name, 1, 255) {
            return Err(Fault::invalid(
                "ParameterName is required: 1 to 255 characters without control characters.",
            )
            .into());
        }
        if !seen.insert(name) {
            return Err(Fault::invalid(format!("The parameter {name} is listed twice.")).into());
        }
        if !fields.contains_key("ApplyMethod") {
            return Err(Fault::invalid(format!(
                "ApplyMethod of the parameter {name} is required: immediate or pending-reboot."
            ))
            .into());
        }
        if op == MODIFY && !string(fields, "ParameterValue").is_some_and(|s| printable(s, 0, 2048))
        {
            return Err(Fault::invalid(format!("ParameterValue of the parameter {name} is required: at most 2048 characters without control characters.")).into());
        }
    }
    Ok(())
}

fn group(db: &Connection, region: &str, name: &str) -> Result<Row> {
    match read::find_by(db, "rds", region, "dbParameterGroup", "", name, "name") {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Err(Failure {
            code: Some("DBParameterGroupNotFoundFault".into()),
            fields: Fields::new(),
            fault: Fault {
                kind: "notfound".into(),
                message: format!("DBParameterGroup {name} not found."),
            },
        }
        .into()),
        row => Ok(row?),
    }
}

pub fn run(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let name = string(q.input, NAME).unwrap_or_default();
    let res = q
        .call
        .service
        .definition()
        .resources
        .iter()
        .find(|v| v["Kind"] == "dbParameterGroup")
        .ok_or_else(internal)?;
    let arn = q.env.arn(
        crate::members::text(res, "ARN"),
        &Row {
            id: name.into(),
            name: name.into(),
            ..Row::default()
        },
        None,
        q.input,
    );
    q.auth.authorize(&arn)?;
    match q.call.name {
        DESCRIBE => describe(group(q.db, &q.call.region, name)?, q.input),
        MODIFY | RESET => {
            let tx = mutation::begin(q.call.request, q.db)?;
            let row = group(&tx, &q.call.region, name)?;
            let out = change(&tx, row, q.input, q.call.name == RESET, q.env.now)?;
            mutation::commit(q.call.request, tx)?;
            Ok(out)
        }
        _ => Err(internal().into()),
    }
}
fn change(
    tx: &Transaction<'_>,
    mut row: Row,
    input: &Fields,
    reset: bool,
    now: OffsetDateTime,
) -> Result<Fields> {
    let list = items(input);
    let mut values = match row.document.remove(VALUES) {
        Some(Raw::Object(values)) if !reset || !list.is_empty() => values,
        _ => Fields::new(),
    };
    for item in list {
        let Raw::Object(fields) = item else {
            return Err(internal().into());
        };
        let name = string(fields, "ParameterName").ok_or_else(internal)?;
        if reset {
            values.remove(name);
            continue;
        }
        let value = string(fields, "ParameterValue").ok_or_else(internal)?;
        let method = string(fields, "ApplyMethod").ok_or_else(internal)?;
        values.insert(
            name.into(),
            Raw::Object(Fields::from([
                ("ParameterValue".into(), Raw::String(value.into())),
                ("ApplyMethod".into(), Raw::String(method.into())),
            ])),
        );
        events::parameter(tx, &row, now, name, value, method)?;
    }
    if values.len() > 200 {
        return Err(Failure::from(Fault::invalid(
            "The simulator keeps at most 200 changed parameters in a DB parameter group.",
        ))
        .into());
    }
    row.document.insert(VALUES.into(), Raw::Object(values));
    write::update_row(tx, &row)?;
    Ok(Fields::from([(NAME.into(), Raw::String(row.name))]))
}

fn describe(row: Row, input: &Fields) -> Result<Fields> {
    let mut listed = Vec::new();
    if let Some(Raw::Object(values)) = row.document.get(VALUES) {
        for (name, value) in values {
            let mut parameter = Fields::from([
                ("ParameterName".into(), Raw::String(name.clone())),
                ("Source".into(), Raw::String("user".into())),
                ("Description".into(), Raw::String(NOTE.into())),
            ]);
            if let Raw::Object(fields) = value {
                parameter.extend(fields.clone());
            }
            if checks::selects(input, &parameter) {
                listed.push(Raw::Object(parameter));
            }
        }
    }
    let page = events::Paging::new(DESCRIBE, &row.region, input, Some(&row))?;
    let start = usize::try_from(page.after.unwrap_or_default())
        .ok()
        .filter(|n| *n <= listed.len())
        .ok_or_else(events::invalid_token)?;
    let end = start.saturating_add(page.limit).min(listed.len());
    let mut out = Fields::new();
    if end < listed.len() {
        page.mark(&mut out, end as i64);
    }
    out.insert(
        "Parameters".into(),
        Raw::Array(listed.drain(start..end).collect()),
    );
    Ok(out)
}

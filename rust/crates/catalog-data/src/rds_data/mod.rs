//! ExecuteStatement of the RDS Data API on the tracked Aurora DB clusters of
//! the rds service. Every statement runs alone in one transaction.
mod engine;
mod parse;
mod store;
#[cfg(test)]
mod tests;

use engine::{Parameters, Selection, lower};
use parse::Value;
use store::{Outcome, Session, raw};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, Input, fault, internal, platform, text},
    dispatch::Fields,
    handover::quote,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Raw, encode, json_object},
    rds::clusters,
    references::Result,
    store::{Error, Row, read},
    value::Failure,
};

pub(crate) const HOOKS: &[Attachment] = &[
    ("rds-data.ExecuteStatement.check", Hook::Check(check)),
    ("rds-data.ExecuteStatement.handle", Hook::Handle(execute)),
];

/// One text value or VARCHAR, in bytes. A limit of the simulator.
const MAX_TEXT: usize = 16384;
/// The documented size of one answer of the Data API.
const MAX_RESULT: usize = 1 << 20;

fn sql_error(message: impl Into<String>) -> Failure {
    fault("validation", "DatabaseErrorException", message)
}
fn bad(message: impl Into<String>) -> Failure {
    fault("validation", "BadRequestException", message)
}

fn parameter(name: &str, value: &Fields) -> std::result::Result<Value, Failure> {
    let (Some((member, value)), 1) = (value.first_key_value(), value.len()) else {
        return Err(bad(format!(
            "The parameter {name} needs exactly one value member."
        )));
    };
    match (member.as_str(), value) {
        ("isNull", Raw::Bool(true)) => Ok(Value::Null),
        ("isNull", _) => Err(bad(format!("isNull of parameter {name} must be true."))),
        ("booleanValue", Raw::Bool(value)) => Ok(Value::Bool(*value)),
        ("longValue", Raw::Number(value)) => {
            value.parse().map(Value::Integer).map_err(|_| internal())
        }
        ("stringValue", Raw::String(value)) if value.contains('\0') => Err(bad(format!(
            "The parameter {name} may not contain NUL characters."
        ))),
        ("stringValue", Raw::String(value)) => Ok(Value::Text(value.clone())),
        _ => Err(bad(format!(
            "{member} parameters are not supported by the simulator's SQL subset."
        ))),
    }
}

fn parameters(input: &Fields) -> std::result::Result<Parameters, Failure> {
    let mut found = Parameters::new();
    let Some(Raw::Array(items)) = input.get("parameters") else {
        return Ok(found);
    };
    for item in items {
        let none = Fields::new();
        let item = match item {
            Raw::Object(item) => item,
            _ => &none,
        };
        let name = text(item, "name");
        if name.is_empty() {
            return Err(bad(
                "Every parameter needs a name; positional parameters are not supported.",
            ));
        }
        if found.contains_key(&lower(name)) {
            return Err(bad(format!(
                "The parameter {name} is given more than once."
            )));
        }
        if item.contains_key("typeHint") {
            return Err(bad(
                "typeHint is not supported by the simulator's SQL subset.",
            ));
        }
        let value = match item.get("value") {
            Some(Raw::Object(value)) => value,
            _ => &none,
        };
        found.insert(lower(name), parameter(name, value)?);
    }
    Ok(found)
}

/// Refuse the members that the SQL subset cannot honour.
fn check(input: &mut Fields) -> Checked {
    if input.contains_key("schema") {
        return Err(bad("Schema parameter isn't supported."));
    }
    if text(input, "sql").contains('\0') {
        return Err(bad("The SQL statement may not contain NUL characters."));
    }
    parameters(input).map(drop)
}

fn state(message: String) -> Failure {
    fault("validation", "InvalidResourceStateException", message)
}

/// The cluster that a statement runs on, when it and its writer can serve one.
fn connect(q: &Lookup<'_, '_, '_, '_>, db: &rusqlite::Connection, arn: &str) -> Result<Row> {
    let disabled = || {
        fault(
            "validation",
            "HttpEndpointNotEnabledException",
            format!("HttpEndpoint isn't enabled for cluster {arn}"),
        )
    };
    let cluster = match read::find_arn(db, "rds", arn) {
        Ok(row) => row,
        Err(Error::Database(rusqlite::Error::QueryReturnedNoRows)) => return Err(disabled().into()),
        Err(error) => return Err(error.into()),
    };
    let (name, document) = (&cluster.name, &cluster.document);
    if cluster.kind != "dbCluster" || cluster.region != q.call.region || !clusters::aurora(document)
    {
        return Err(disabled().into());
    }
    if !clusters::aurora_tracked(document) {
        return Err(state(format!("The DB cluster {name} is creating: it was stored by an earlier simulator release and has no lifecycle.")).into());
    }
    let status = clusters::aurora_status(document, q.env.now)?;
    if document.get("HttpEndpointEnabled") != Some(&Raw::Bool(true)) {
        return Err(disabled().into());
    }
    if status != "available" {
        return Err(state(format!("The DB cluster {name} is {status}.")).into());
    }
    let members = clusters::members(db, &cluster, true)?;
    let Some(writer) = members.first() else {
        return Err(fault(
            "notfound",
            "DatabaseNotFoundException",
            "The DB cluster doesn't have a DB instance.",
        )
        .into());
    };
    if clusters::aurora_status(&writer.document, q.env.now)? != "available" {
        return Err(fault(
            "validation",
            "DatabaseUnavailableException",
            "The writer instance in the DB cluster isn't available.",
        )
        .into());
    }
    let class = text(&writer.document, "DBInstanceClass");
    if class.starts_with("db.t") {
        return Err(state(format!(
            "Data API isn't supported on T DB instance classes; the writer {} is {class}.",
            writer.name
        ))
        .into());
    }
    Ok(cluster)
}

fn finite(value: &Raw) -> bool {
    match value {
        Raw::Number(n) => n.parse::<f64>().is_ok_and(f64::is_finite),
        Raw::Array(items) => items.iter().all(finite),
        Raw::Object(fields) => fields.values().all(finite),
        _ => true,
    }
}

/// The user name of a secret that holds one with its password.
fn user(secret: &str) -> Option<String> {
    serde_json::from_str::<&serde_json::value::RawValue>(secret).ok()?;
    let fields = json_object(secret.as_bytes()).ok()?;
    let named = !text(&fields, "username").is_empty() && !text(&fields, "password").is_empty();
    (named && fields.values().all(finite)).then(|| text(&fields, "username").to_owned())
}

/// Only the user name of the secret is compared with the cluster: the
/// simulator stores no database password.
fn authenticate(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &rusqlite::Transaction<'_>,
    cluster: &Row,
    secret: &str,
) -> Result<()> {
    let missing = |message: &str| fault("validation", "SecretsErrorException", message);
    if !secret.starts_with("arn:") {
        return Err(missing("The secret provided wasn't found: the simulator resolves secretArn only as a full secret ARN.").into());
    }
    let value = platform(q)
        .secret(tx, &q.call.region, secret)?
        .ok_or_else(|| missing("The secret provided wasn't found."))?;
    let user = user(&value).ok_or_else(|| {
        fault(
            "validation",
            "InvalidSecretException",
            "The secret is not a JSON object with username and password.",
        )
    })?;
    if user != text(&cluster.document, "MasterUsername") {
        return Err(sql_error(format!(
            "The user {user} is not the master user of DB cluster {}; the simulator has only the master user.",
            cluster.name
        ))
        .into());
    }
    Ok(())
}

fn execute(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "resourceArn");
    let secret = text(q.input, "secretArn");
    q.auth.authorize(arn)?;
    q.auth.action("secretsmanager:GetSecretValue", secret)?;
    if let Some(Raw::String(id)) = q.input.get("transactionId") {
        return Err(fault(
            "notfound",
            "TransactionNotFoundException",
            format!("Transaction {id} isn't found"),
        )
        .into());
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let cluster = connect(q, &tx, arn)?;
    authenticate(q, &tx, &cluster, secret)?;
    if let Some(Raw::String(database)) = q.input.get("database")
        && database != text(&cluster.document, "DatabaseName")
    {
        return Err(sql_error(format!("database {} does not exist", quote(database))).into());
    }
    let statement = parse::statement(text(q.input, "sql"))?;
    let outcome = Session {
        tx: &tx,
        cluster: cluster.seq,
        parameters: parameters(q.input)?,
        nulls_first: text(&cluster.document, "Engine") == "aurora-mysql",
    }
    .run(statement)?;
    mutation::commit(q.call.request, tx)?;
    Ok(answer(q.input, outcome)?)
}

fn too_large() -> Failure {
    fault(
        "validation",
        "UnsupportedResultException",
        "Database response exceeded size limit",
    )
}

fn answer(input: &Fields, outcome: Outcome) -> std::result::Result<Fields, Failure> {
    let (changed, selected) = match outcome {
        Outcome::Changed(changed) => (changed, None),
        Outcome::Selected(table, selection) => (0, Some((table, selection))),
    };
    let mut out = Fields::from([(
        "numberOfRecordsUpdated".into(),
        Raw::Number(changed.to_string()),
    )]);
    let Some((table, selection)) = selected else {
        return Ok(out);
    };
    let as_text = matches!(input.get("resultSetOptions"), Some(Raw::Object(options)) if text(options, "longReturnType") == "STRING");
    if text(input, "formatRecordsAs") == "JSON" {
        let text = formatted(&selection, as_text)?;
        if text.len() > MAX_RESULT {
            return Err(too_large());
        }
        out.insert("formattedRecords".into(), Raw::String(text));
        return Ok(out);
    }
    let records = selection.rows.iter().map(|row| {
        Raw::Array(
            row.iter()
                .map(|value| Raw::Object(field(value, as_text)))
                .collect(),
        )
    });
    out.insert("records".into(), Raw::Array(records.collect()));
    if input.get("includeResultMetadata") == Some(&Raw::Bool(true)) {
        let columns = selection
            .columns
            .iter()
            .map(|column| Raw::Object(metadata(&table, column)));
        out.insert("columnMetadata".into(), Raw::Array(columns.collect()));
    }
    if encode(&Raw::Object(out.clone()))?.len() > MAX_RESULT {
        return Err(too_large());
    }
    Ok(out)
}

fn field(value: &Value, as_text: bool) -> Fields {
    let (member, value) = match value {
        Value::Null => ("isNull", Raw::Bool(true)),
        Value::Integer(n) if as_text => ("stringValue", Raw::String(n.to_string())),
        Value::Integer(_) => ("longValue", raw(value)),
        Value::Text(_) => ("stringValue", raw(value)),
        Value::Bool(_) => ("booleanValue", raw(value)),
    };
    Fields::from([(member.into(), value)])
}

/// The description of a column. `type` is a code of java.sql.Types.
fn metadata(table: &str, column: &parse::Column) -> Fields {
    let string = |text: &str| Raw::String(text.into());
    let code = match column.kind.as_str() {
        "BIGINT" => "-5",
        "BOOLEAN" => "16",
        _ => "12",
    };
    let nullable = if column.not_null { "0" } else { "1" };
    Fields::from([
        ("name".into(), string(&column.name)),
        ("label".into(), string(&column.name)),
        ("typeName".into(), string(&column.kind)),
        ("type".into(), Raw::Number(code.into())),
        ("nullable".into(), Raw::Number(nullable.into())),
        ("isSigned".into(), Raw::Bool(column.kind == "BIGINT")),
        ("tableName".into(), string(table)),
        ("schemaName".into(), string("")),
    ])
}

/// The rows as the text of a JSON array of objects, with the members in the
/// order of the SELECT.
fn formatted(selection: &Selection, as_text: bool) -> std::result::Result<String, Failure> {
    let mut out = Vec::from(*b"[");
    for (i, row) in selection.rows.iter().enumerate() {
        out.extend_from_slice(if i > 0 { b",{" } else { b"{" });
        for (j, (column, value)) in selection.columns.iter().zip(row).enumerate() {
            if j > 0 {
                out.push(b',');
            }
            out.extend(encode(&Raw::String(column.name.clone()))?);
            out.push(b':');
            out.extend(encode(&match value {
                Value::Integer(n) if as_text => Raw::String(n.to_string()),
                value => raw(value),
            })?);
        }
        out.push(b'}');
    }
    out.push(b']');
    String::from_utf8(out).map_err(|_| internal())
}

//! NONE data sources on existing GraphQL APIs. No resolver or role processing.
use super::*;
use store::Row;

pub(crate) const HOOKS: &[Attachment] = &[
    ("appsync.CreateDataSource", Hook::Handle(source)),
    ("appsync.GetDataSource", Hook::Handle(source)),
    ("appsync.ListDataSources", Hook::Handle(source)),
    ("appsync.UpdateDataSource", Hook::Handle(source)),
    ("appsync.DeleteDataSource", Hook::Handle(source)),
    (
        "appsync.UpdateDataSource.checkUpdate",
        Hook::Update(|q, tx, old, _| unused(q, tx, old)),
    ),
    (
        "appsync.DeleteDataSource.checkDelete",
        Hook::Stored(|q, tx, row| unused(q, tx, row)),
    ),
];

fn unsupported() -> crate::references::Error {
    attach::fault(
        "unimplemented",
        "",
        "Only local NONE data source definitions without resolver dependencies are supported.",
    )
    .into()
}

fn definition(fields: &Fields) -> bool {
    text(fields, "type") == "NONE"
        && fields.keys().all(|k| {
            matches!(
                k.as_str(),
                "apiId" | "name" | "dataSourceArn" | "type" | "description" | "metricsConfig"
            )
        })
}

pub(crate) fn preflight(q: &Lookup) -> Result<()> {
    if matches!(q.call.name, "CreateDataSource" | "UpdateDataSource") {
        if !definition(q.input) {
            return Err(unsupported());
        }
        for (key, value) in q.input {
            if matches!(value,Raw::String(s) if s.contains('\0')) {
                return Err(attach::refuse(
                    "BadRequestException",
                    format!("{key} must not contain the character U+0000."),
                )
                .into());
            }
        }
    }
    Ok(())
}

pub(crate) fn local(q: &Lookup, row: &Row) -> Result<()> {
    let api = attach::arn(q, "graphqlApi", &row.parent)?;
    if !definition(&row.document) || row.arn != format!("{api}/datasources/{}", row.name) {
        return Err(unsupported());
    }
    Ok(())
}

fn unused(q: &Lookup, tx: &rusqlite::Transaction, row: &Row) -> Result<()> {
    local(q, row)?;
    let api = attach::arn(q, "graphqlApi", &row.parent)?;
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_appsync_resolvers WHERE api=? AND data_source=?",
        [&api, &row.name],
        |r| r.get(0),
    )?;
    if count > 0 {
        if q.call.name == "DeleteDataSource" {
            return Err(attach::refuse(
                "BadRequestException",
                format!(
                    "Data source {} is used by {count} resolver(s). Delete or change them first.",
                    row.name
                ),
            )
            .into());
        }
        return Err(unsupported());
    }
    Ok(())
}

fn source(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let res = attach::resource(q, "dataSource")?;
    let parent = q.parent_row(res)?.ok_or_else(unsupported)?;
    if parent.arn != attach::arn(q, "graphqlApi", &parent.id)? {
        return Err(unsupported());
    }
    q.owner = Some(parent);
    if q.call.name == "GetDataSource" {
        crate::members::reject_unconsumed(
            q.call.service,
            q.call.spec,
            q.input,
            &Default::default(),
        )
        .map_err(Failure::from)?;
        let (row, _) = q.lookup(res)?;
        local(q, &row)?;
        return Ok(out.output(&row)?);
    }
    attach::generic(q, input, out)
}

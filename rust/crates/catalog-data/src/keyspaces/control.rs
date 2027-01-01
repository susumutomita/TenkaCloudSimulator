//! The operations that the declaration leaves to functions: reading and
//! changing a table, reading a type with its users, and tags.
use super::{
    SERVICE, checks::objects, invalid, missing, names::lower, system_table, table_arn, uses,
};
use tenka_sim_aws_catalog::{
    attach::{Input, generic, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{
        self, Row,
        page::{page_after, page_token},
        read, write,
    },
    value::{Canonical, project, stamp},
};

type Call<'a, 'c, 'e, 'p> = Lookup<'a, 'c, 'e, 'p>;

const CHANGED: &str = "lastUpdateToPayPerRequestTimestamp";

/// The members of an answer that the official output has.
fn answer(q: &Call<'_, '_, '_, '_>, value: Fields) -> Result<Fields> {
    let model = q.call.service.model();
    let shape = model
        .operations
        .get(q.call.name)
        .and_then(|operation| operation.output.as_deref())
        .ok_or_else(internal)?;
    match project(model, shape, &Raw::Object(value), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}

/// None when no row has this name.
fn found(result: store::Result<Row>) -> Result<Option<Row>> {
    match result {
        Ok(row) => Ok(Some(row)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(error) => Err(error.into()),
    }
}

fn named(
    q: &Call<'_, '_, '_, '_>,
    db: &rusqlite::Connection,
    kind: &str,
    keyspace: &str,
    name: &str,
) -> Result<Row> {
    let region = &q.call.region;
    found(read::find_by(
        db, SERVICE, region, kind, keyspace, name, "name",
    ))?
    .ok_or_else(|| missing(format!("The {kind} {keyspace}.{name}")).into())
}

pub fn get_table(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (keyspace, name) = (text(q.input, "keyspaceName"), text(q.input, "tableName"));
    q.auth.authorize(&system_table(q.env, "tables"))?;
    q.auth.authorize(&table_arn(q.env, keyspace, name))?;
    let mut row = named(q, q.db, "table", keyspace, name)?;
    complete(&mut row.document);
    Ok(out.output(&row)?)
}

/// The members that the service reports for a table that was created without
/// them. They are not stored, so the rows of every release read alike.
fn complete(document: &mut Fields) {
    document
        .entry("comment".into())
        .or_insert_with(|| Raw::Object([("message".into(), Raw::String(String::new()))].into()));
    document
        .entry("defaultTimeToLive".into())
        .or_insert_with(|| Raw::Number("0".into()));
    if let Some(Raw::Object(schema)) = document.get_mut("schemaDefinition") {
        schema
            .entry("staticColumns".into())
            .or_insert_with(|| Raw::Array(Vec::new()));
    }
    let created = document.get("creationTimestamp").cloned();
    if let (Some(Raw::Object(capacity)), Some(created)) =
        (document.get_mut("capacitySpecification"), created)
        && text(capacity, "throughputMode") == "PAY_PER_REQUEST"
    {
        capacity.entry(CHANGED.into()).or_insert(created);
    }
}

pub fn get_type(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (keyspace, name) = (text(q.input, "keyspaceName"), text(q.input, "typeName"));
    q.auth.authorize(&system_table(q.env, "types"))?;
    let tx = q.db.unchecked_transaction().map_err(store::Error::from)?;
    let mut document = named(q, &tx, "type", keyspace, name)?.document;
    let (tables, parents) = uses::users(&tx, &q.call.region, keyspace, name)?;
    let list = |names: Vec<String>| Raw::Array(names.into_iter().map(Raw::String).collect());
    document.insert("directReferringTables".into(), list(tables));
    document.insert("directParentTypes".into(), list(parents));
    document.remove("maxNestingDepth");
    answer(q, document)
}

/// Change the one setting of the request.
fn change(document: &mut Fields, input: &Fields, now: String) {
    for member in [
        "encryptionSpecification",
        "pointInTimeRecovery",
        "ttl",
        "defaultTimeToLive",
        "clientSideTimestamps",
    ] {
        if let Some(value) = input.get(member) {
            document.insert(member.into(), value.clone());
        }
    }
    let Some(Raw::Object(capacity)) = input.get("capacitySpecification") else {
        return;
    };
    let mut next = capacity.clone();
    if let Some(Raw::Object(previous)) = document.get("capacitySpecification") {
        if let Some(last) = previous.get(CHANGED) {
            next.insert(CHANGED.into(), last.clone());
        }
        if text(&next, "throughputMode") == "PAY_PER_REQUEST"
            && text(previous, "throughputMode") == "PROVISIONED"
        {
            next.insert(CHANGED.into(), Raw::String(now));
        }
    }
    document.insert("capacitySpecification".into(), Raw::Object(next));
}

fn add_columns(document: &mut Fields, added: &[Raw]) -> Result<()> {
    let Some(Raw::Object(schema)) = document.get_mut("schemaDefinition") else {
        return Err(store::Error::Invalid("stored table without a schema definition").into());
    };
    let mut columns = match schema.remove("allColumns") {
        Some(Raw::Array(columns)) => columns,
        _ => Vec::new(),
    };
    let existing = columns.len();
    for column in added {
        let Raw::Object(fields) = column else {
            return Err(internal().into());
        };
        let name = text(fields, "name");
        if columns[..existing]
            .iter()
            .any(|column| matches!(column, Raw::Object(c) if lower(text(c, "name")) == lower(name)))
        {
            return Err(invalid(format!("The column {name} already exists in the table.")).into());
        }
        columns.push(column.clone());
    }
    schema.insert("allColumns".into(), Raw::Array(columns));
    Ok(())
}

pub fn update_table(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (keyspace, name) = (text(q.input, "keyspaceName"), text(q.input, "tableName"));
    q.auth.authorize(&table_arn(q.env, keyspace, name))?;
    let mut row = named(q, q.db, "table", keyspace, name)?;
    change(&mut row.document, q.input, stamp::format(q.env.now));
    let added = match q.input.get("addColumns") {
        Some(Raw::Array(added)) => added.as_slice(),
        _ => &[],
    };
    if !added.is_empty() {
        add_columns(&mut row.document, added)?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    write::update_row(&tx, &row)?;
    if !added.is_empty() {
        uses::table(&tx, &row)?;
    }
    mutation::commit(q.call.request, tx)?;
    answer(q, [("resourceArn".into(), Raw::String(row.arn))].into())
}

/// The keyspace or table that the request names, after every action on it.
fn tagged(q: &mut Call<'_, '_, '_, '_>, actions: &[&str]) -> Result<Row> {
    let arn = text(q.input, "resourceArn");
    for action in actions {
        q.auth.action(&format!("cassandra:{action}"), arn)?;
    }
    found(read::find_arn(q.db, SERVICE, arn))?
        .filter(|row| row.region == q.call.region)
        .ok_or_else(|| missing(format!("The resource {arn}")).into())
}

/// TagResource also needs the right to alter the resource.
pub fn tag(
    q: &mut Call<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth
        .action("cassandra:Alter", text(q.input, "resourceArn"))?;
    generic(q, input, out)
}

pub fn untag(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut row = tagged(q, &["Alter", "UntagResource"])?;
    for tag in objects(q.input.get("tags")) {
        let key = text(tag, "key");
        if row.tags.get(key).map(String::as_str) != Some(text(tag, "value")) {
            return Err(invalid(format!(
                "The resource has no tag {key} with the given value."
            ))
            .into());
        }
    }
    for tag in objects(q.input.get("tags")) {
        row.tags.remove(text(tag, "key"));
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    write::update_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

pub fn list_tags(
    q: &mut Call<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth
        .action("cassandra:Select", &system_table(q.env, "tags"))?;
    let row = tagged(q, &["Select"])?;
    let (name, region) = (q.call.name, &q.call.region);
    let start = match q.input.get("nextToken") {
        Some(Raw::String(token)) => page_after(token, name, region, &row.arn)
            .and_then(|after| usize::try_from(after).ok())
            .filter(|after| *after <= row.tags.len())
            .ok_or_else(|| invalid("Invalid pagination token for this request."))?,
        _ => 0,
    };
    let limit = match input.get("maxResults") {
        Some(Canonical::Integer(limit)) => usize::try_from(*limit).unwrap_or_default(),
        _ => row.tags.len(),
    };
    let tags = row.tags.iter().skip(start).take(limit);
    let tags = tags
        .map(|(key, value)| {
            Raw::Object(
                [
                    ("key".into(), Raw::String(key.clone())),
                    ("value".into(), Raw::String(value.clone())),
                ]
                .into(),
            )
        })
        .collect::<Vec<_>>();
    let end = start + tags.len();
    let mut out = Fields::from([("tags".into(), Raw::Array(tags))]);
    if end < row.tags.len() {
        let token = page_token(name, region, &row.arn, end as i64);
        out.insert("nextToken".into(), Raw::String(token));
    }
    answer(q, out)
}

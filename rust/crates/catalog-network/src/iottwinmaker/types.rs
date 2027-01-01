//! Operations on component types.
use super::{
    Checked, Fields, Lookup, MODEL, Page, Raw, Result, Row, authorize, canonical, components, copy,
    entities, internal, invalid, items, missing, now, object, plain_members, quota,
    schema::{self, MAX_TYPES, Properties, Types},
    state, string, tags, text, type_arn, unsupported, word, workspace, workspace_arn,
};
use rusqlite::Connection;
use tenka_sim_aws_catalog::{
    attach::{self, Input},
    mutation,
    project::Projection,
    references::Error,
    store::{read, write},
};

fn served(input: &Fields) -> Checked {
    let members = ["functions", "compositeComponentTypes", "propertyGroups"];
    unsupported(input, &members, "")
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = (
        text(q.input, "workspaceId"),
        text(q.input, "componentTypeId"),
    );
    let arns = [workspace_arn(q, ws)];
    authorize(q, &arns)?;
    served(q.input)?;
    let definitions = schema::check_definitions(q.input)?;
    let parents = schema::check_parents(q.input)?;
    plain_members(q.input, &["description", "componentTypeName"])?;
    let (now, arn) = (now(q), type_arn(q, ws, id));
    let mut document = Fields::from([
        ("workspaceId".into(), string(ws)),
        ("componentTypeId".into(), string(id)),
        ("arn".into(), string(&arn)),
        ("propertyDefinitions".into(), definitions),
        ("extendsFrom".into(), parents),
        (
            "isSingleton".into(),
            Raw::Bool(super::flag(q.input, "isSingleton")),
        ),
        ("creationDateTime".into(), now.clone()),
        ("updateDateTime".into(), now.clone()),
    ]);
    copy(
        q.input,
        &["description", "componentTypeName"],
        &mut document,
    );
    let tags = tags(q.input)?;
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    workspace(&tx, region, ws)?;
    let mut types = Types::load(&tx, region, ws)?;
    if types.rows().count() >= MAX_TYPES {
        let message = format!("A workspace may have at most {MAX_TYPES} component types.");
        return Err(quota(message).into());
    }
    let mut row = Row {
        service: MODEL.into(),
        region: region.clone(),
        kind: "componentType".into(),
        parent: ws.into(),
        id: id.into(),
        name: id.into(),
        arn: arn.clone(),
        document,
        tags,
        seq: 0,
        generation: 0,
    };
    types.put(row.clone());
    types.effective(id)?;
    row.seq = write::next_seq(&tx)?;
    write::insert_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(
        q,
        Fields::from([
            ("arn".into(), Raw::String(arn)),
            ("creationDateTime".into(), now),
            ("state".into(), string("CREATING")),
        ]),
    )
}

/// The workspace and the type that the request names, once it may use both.
fn target<'a>(q: &mut Lookup<'a, '_, '_, '_>) -> Result<(&'a str, &'a str)> {
    let input = q.input;
    let (ws, id) = (text(input, "workspaceId"), text(input, "componentTypeId"));
    let arns = [workspace_arn(q, ws), type_arn(q, ws, id)];
    authorize(q, &arns)?;
    Ok((ws, id))
}

fn stored<'a>(types: &'a Types, id: &str) -> Result<&'a Row> {
    let row = types.get(id);
    Ok(row.ok_or_else(|| missing(format!("The component type {id}")))?)
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = target(q)?;
    workspace(q.db, &q.call.region, ws)?;
    let mut types = Types::load(q.db, &q.call.region, ws)?;
    stored(&types, id)?;
    let properties = types.effective(id)?;
    let shown = properties
        .iter()
        .map(|(name, property)| (name.clone(), property.shown()));
    let mut out = Fields::from([
        ("status".into(), state("ACTIVE")),
        (
            "isAbstract".into(),
            Raw::Bool(schema::is_abstract(&properties)),
        ),
        ("isSchemaInitialized".into(), Raw::Bool(false)),
        ("propertyDefinitions".into(), Raw::Object(shown.collect())),
    ]);
    let members = [
        "workspaceId",
        "componentTypeId",
        "arn",
        "description",
        "componentTypeName",
        "isSingleton",
        "extendsFrom",
        "creationDateTime",
        "updateDateTime",
    ];
    copy(&stored(&types, id)?.document, &members, &mut out);
    attach::output(q, out)
}

/// Check every type and every entity of a workspace with changed types.
fn revalidate(db: &Connection, region: &str, ws: &str, types: &mut Types) -> Result<()> {
    for id in types.ids() {
        types.effective(&id)?;
    }
    for entity in read::list(db, MODEL, region, "entity", ws)? {
        let place = entities::Place { db, region, ws };
        match place.check(&entity.id, &entity.document, types) {
            Err(Error::Modeled(failure)) if failure.fault.kind != "internal" => {
                return Err(invalid(format!(
                    "Entity {} would no longer be valid: {}",
                    entity.id, failure.fault.message
                ))
                .into());
            }
            checked => checked?,
        }
    }
    Ok(())
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = target(q)?;
    served(q.input)?;
    plain_members(q.input, &["description", "componentTypeName"])?;
    let mut changes = Fields::new();
    if q.input.contains_key("propertyDefinitions") {
        let definitions = schema::check_definitions(q.input)?;
        changes.insert("propertyDefinitions".into(), definitions);
    }
    if q.input.contains_key("extendsFrom") {
        changes.insert("extendsFrom".into(), schema::check_parents(q.input)?);
    }
    let members = ["description", "componentTypeName", "isSingleton"];
    copy(q.input, &members, &mut changes);
    changes.insert("updateDateTime".into(), now(q));
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    workspace(&tx, region, ws)?;
    let mut types = Types::load(&tx, region, ws)?;
    let mut row = stored(&types, id)?.clone();
    row.document.extend(changes);
    types.put(row.clone());
    revalidate(&tx, region, ws, &mut types)?;
    write::update_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(
        q,
        Fields::from([
            ("workspaceId".into(), string(ws)),
            ("arn".into(), Raw::String(row.arn)),
            ("componentTypeId".into(), string(id)),
            ("state".into(), string("UPDATING")),
        ]),
    )
}

pub(super) fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = target(q)?;
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    workspace(&tx, region, ws)?;
    let types = Types::load(&tx, region, ws)?;
    let row = stored(&types, id)?;
    let extends = |other: &&Row| {
        let mut parents = items(&other.document, "extendsFrom").iter();
        parents.any(|parent| word(parent) == id)
    };
    if let Some(other) = types.rows().find(extends) {
        return Err(invalid(format!(
            "Component type {} extends {id}; delete or change it first.",
            other.id
        ))
        .into());
    }
    for entity in read::list(&tx, MODEL, region, "entity", ws)? {
        for (name, component) in components::of(&entity.document) {
            if text(object(component)?, "componentTypeId") == id {
                return Err(invalid(format!(
                    "Component {name} of entity {} uses {id}; remove it first.",
                    entity.id
                ))
                .into());
            }
        }
    }
    write::delete_row(&tx, row)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(q, Fields::from([("state".into(), string("DELETING"))]))
}

/// A filter on direct parents, on the ID before its last period, or on
/// whether the type is abstract.
fn matches(row: &Row, properties: &Properties, filter: &Fields) -> bool {
    if let Some(parent) = filter.get("extendsFrom") {
        return items(&row.document, "extendsFrom").contains(parent);
    }
    if let Some(namespace) = filter.get("namespace") {
        let id = row.id.rsplit_once('.');
        return id.is_some_and(|(of, _)| !of.is_empty() && of == word(namespace));
    }
    if let Some(wanted) = filter.get("isAbstract") {
        return Raw::Bool(schema::is_abstract(properties)) == *wanted;
    }
    true
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let ws = text(q.input, "workspaceId");
    let arns = [workspace_arn(q, ws)];
    authorize(q, &arns)?;
    let filters = items(q.input, "filters");
    if filters.len() > 1 {
        return Err(invalid("ListComponentTypes accepts one filter.").into());
    }
    let none = Fields::new();
    let filter = match filters.first() {
        None => &none,
        Some(Raw::Object(filter)) if filter.len() == 1 => filter,
        Some(_) => {
            return Err(invalid("A component type filter sets exactly one member.").into());
        }
    };
    let page = Page::read(q, &format!("{ws}\0{}", canonical(filters.first())?))?;
    workspace(q.db, &q.call.region, ws)?;
    let mut types = Types::load(q.db, &q.call.region, ws)?;
    let (mut summaries, mut next, mut last) = (Vec::new(), None, String::new());
    for id in types.ids() {
        if id.as_bytes() <= page.after.as_slice() {
            continue;
        }
        let properties = types.effective(&id)?;
        let row = types.get(&id).ok_or_else(internal)?;
        if !matches(row, &properties, filter) {
            continue;
        }
        if summaries.len() == page.size {
            next = Some(page.token(&last));
            break;
        }
        let mut summary = Fields::from([("status".into(), state("ACTIVE"))]);
        let members = [
            "arn",
            "componentTypeId",
            "creationDateTime",
            "updateDateTime",
            "description",
            "componentTypeName",
        ];
        copy(&row.document, &members, &mut summary);
        summaries.push(Raw::Object(summary));
        last = id;
    }
    let mut out = Fields::from([
        ("workspaceId".into(), string(ws)),
        ("componentTypeSummaries".into(), Raw::Array(summaries)),
    ]);
    copy(q.input, &["maxResults"], &mut out);
    if let Some(next) = next {
        out.insert("nextToken".into(), next);
    }
    attach::output(q, out)
}

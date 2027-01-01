//! Operations on entities.
use super::{
    Checked, Fields, Lookup, MODEL, Page, Raw, Result, Row, authorize, canonical, components, copy,
    entity, entity_arn, fields, find, flag, foreign, invalid, items, missing, now, object,
    plain_members, properties, quota,
    schema::{self, Properties, Types},
    state, string, tags, text, values, word, workspace, workspace_arn,
};
use rusqlite::Connection;
use std::{
    collections::{BTreeMap, BTreeSet},
    rc::Rc,
};
use tenka_sim_aws_catalog::{
    attach::{self, Input, fault},
    mutation,
    project::Projection,
    store::{self, read, write},
};

const MAX_ENTITIES: i64 = 50_000;
const MAX_COMPONENTS: usize = 30;
const MAX_DEPTH: usize = 30;
/// The parent of an entity that has none.
const ROOT: &str = "$ROOT";

/// The workspace that an entity is in.
pub(super) struct Place<'a> {
    pub db: &'a Connection,
    pub region: &'a str,
    pub ws: &'a str,
}
impl Place<'_> {
    /// Check the components of an entity and the targets of its relationships
    /// against the types and the entities of the workspace.
    pub(super) fn check(&self, id: &str, document: &Fields, types: &mut Types) -> Result<()> {
        for target in check_components(document, types)? {
            let (at, name) = (&target.at, &target.entity);
            let other = if name == id {
                None
            } else {
                let other = find(self.db, self.region, "entity", self.ws, name)?;
                Some(other.ok_or_else(|| {
                    invalid(format!(
                        "{at} names entity {name}, which does not exist in the workspace."
                    ))
                })?)
            };
            let document = other.as_ref().map_or(document, |other| &other.document);
            let component = &target.component;
            if !component.is_empty() && !components::of(document).any(|(name, _)| name == component)
            {
                return Err(invalid(format!(
                    "{at} names component {component}, which entity {name} does not have."
                ))
                .into());
            }
        }
        Ok(())
    }

    /// The parent exists, is not the entity itself or below it, and leaves
    /// room for the entity in the hierarchy.
    fn check_parent(&self, id: &str, parent: &str) -> Result<()> {
        let mut current = parent.to_owned();
        let mut depth = 1;
        while current != ROOT {
            if current == id {
                return Err(invalid(format!("Entity {id} cannot be its own ancestor.")).into());
            }
            if depth >= MAX_DEPTH {
                let message = format!("The entity hierarchy may be at most {MAX_DEPTH} deep.");
                return Err(quota(message).into());
            }
            let above = find(self.db, self.region, "entity", self.ws, &current)?;
            let above = above.ok_or_else(|| {
                invalid(format!(
                    "The parent entity {current} does not exist in the workspace."
                ))
            })?;
            current = text(&above.document, "parentEntityId").into();
            depth += 1;
        }
        Ok(())
    }
}

/// The targets of the relationships of valid components.
fn check_components(
    document: &Fields,
    types: &mut Types,
) -> std::result::Result<Vec<values::Target>, super::Failure> {
    if components::of(document).count() > MAX_COMPONENTS {
        return Err(quota(format!(
            "An entity may have at most {MAX_COMPONENTS} components."
        )));
    }
    let mut singletons = BTreeMap::new();
    let mut targets = Vec::new();
    for (name, component) in components::of(document) {
        let component = object(component)?;
        let id = text(component, "componentTypeId");
        let Some(row) = types.get(id) else {
            return Err(invalid(format!(
                "Component {name} names component type {id}, which does not exist in the workspace."
            )));
        };
        let single = flag(&row.document, "isSingleton");
        let properties = types.effective(id)?;
        if schema::is_abstract(&properties) {
            return Err(invalid(format!(
                "Component {name} names the abstract component type {id}."
            )));
        }
        if single && let Some(other) = singletons.insert(id, name) {
            return Err(invalid(format!(
                "Components {other} and {name} both use the singleton component type {id}."
            )));
        }
        check_values(name, component, &properties, &mut targets)?;
    }
    Ok(targets)
}

fn check_values(
    name: &str,
    component: &Fields,
    properties: &Properties,
    targets: &mut Vec<values::Target>,
) -> Checked {
    let none = Fields::new();
    let held = fields(component, "properties").unwrap_or(&none);
    for (key, value) in held {
        let Some(property) = properties.get(key) else {
            return Err(invalid(format!(
                "Component {name} sets property {key}, which component type {} does not define.",
                text(component, "componentTypeId")
            )));
        };
        let at = format!("components.{name}.properties.{key}");
        values::Type::of(property.data_type()?).check(value, &at, targets)?;
    }
    for (key, property) in properties {
        if flag(&property.definition, "isRequiredInEntity")
            && !held.contains_key(key)
            && !property.definition.contains_key("defaultValue")
        {
            return Err(invalid(format!(
                "Component {name} must set the required property {key}."
            )));
        }
    }
    Ok(())
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let ws = text(q.input, "workspaceId");
    let arns = [workspace_arn(q, ws)];
    authorize(q, &arns)?;
    if q.input.contains_key("compositeComponents") {
        let message = "compositeComponents are not supported by the simulator.";
        return Err(invalid(message).into());
    }
    plain_members(q.input, &["entityName", "description"])?;
    let id = match text(q.input, "entityId") {
        "" => attach::issue(q, "uuid")?,
        id => id.into(),
    };
    let parent = match text(q.input, "parentEntityId") {
        "" => ROOT,
        parent => parent,
    };
    let mut components = Fields::new();
    for (name, raw) in fields(q.input, "components").into_iter().flatten() {
        let component = components::input(name, object(raw)?)?;
        components.insert(name.clone(), Raw::Object(component));
    }
    let tags = tags(q.input)?;
    let (now, arn) = (now(q), entity_arn(q, ws, &id));
    let mut document = Fields::from([
        ("workspaceId".into(), string(ws)),
        ("entityId".into(), string(&id)),
        ("arn".into(), string(&arn)),
        ("parentEntityId".into(), string(parent)),
        ("components".into(), Raw::Object(components)),
        ("creationDateTime".into(), now.clone()),
        ("updateDateTime".into(), now.clone()),
    ]);
    copy(q.input, &["entityName", "description"], &mut document);
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    workspace(&tx, region, ws)?;
    if find(&tx, region, "entity", ws, &id)?.is_some() {
        let message = format!("The entity {id} already exists.");
        return Err(fault("conflict", "ConflictException", message).into());
    }
    if read::count_kind(&tx, MODEL, region, "entity", ws)? >= MAX_ENTITIES {
        let message = format!("A workspace may have at most {MAX_ENTITIES} entities.");
        return Err(quota(message).into());
    }
    let place = Place {
        db: &tx,
        region,
        ws,
    };
    place.check_parent(&id, parent)?;
    let mut types = Types::load(&tx, region, ws)?;
    place.check(&id, &document, &mut types)?;
    let row = Row {
        service: MODEL.into(),
        region: region.clone(),
        kind: "entity".into(),
        parent: ws.into(),
        id: id.clone(),
        name: id.clone(),
        arn: arn.clone(),
        document,
        tags,
        seq: write::next_seq(&tx)?,
        generation: 0,
    };
    write::insert_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(
        q,
        Fields::from([
            ("entityId".into(), Raw::String(id)),
            ("arn".into(), Raw::String(arn)),
            ("creationDateTime".into(), now),
            ("state".into(), string("CREATING")),
        ]),
    )
}

/// The workspace and the entity that the request names, once it may use both.
pub(super) fn target<'a>(q: &mut Lookup<'a, '_, '_, '_>) -> Result<(&'a str, &'a str)> {
    let input = q.input;
    let (ws, id) = (text(input, "workspaceId"), text(input, "entityId"));
    let arns = [workspace_arn(q, ws), entity_arn(q, ws, id)];
    authorize(q, &arns)?;
    Ok((ws, id))
}

/// An entity with the types of its workspace.
pub(super) struct View {
    pub entity: Row,
    types: Types,
}
impl View {
    pub(super) fn load(db: &Connection, region: &str, ws: &str, id: &str) -> Result<Self> {
        workspace(db, region, ws)?;
        Ok(Self {
            entity: entity(db, region, ws, id)?,
            types: Types::load(db, region, ws)?,
        })
    }

    /// A component with the properties of its type.
    pub(super) fn component(&mut self, name: &str) -> Result<(Fields, Rc<Properties>)> {
        let mut components = components::of(&self.entity.document);
        let Some((_, component)) = components.find(|(known, _)| *known == name) else {
            let what = format!("The component {name} of entity {}", self.entity.id);
            return Err(missing(what).into());
        };
        let component = object(component)?.clone();
        let properties = self.types.effective(text(&component, "componentTypeId"))?;
        Ok((component, properties))
    }
}

fn has_children(db: &Connection, region: &str, ws: &str, id: &str) -> store::Result<bool> {
    Ok(db.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service=? AND region=?
         AND kind='entity' AND parent=? AND json_extract(document,'$.parentEntityId')=?)",
        [MODEL, region, ws, id],
        |row| row.get(0),
    )?)
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = target(q)?;
    let region = &q.call.region;
    let mut view = View::load(q.db, region, ws, id)?;
    let children = has_children(q.db, region, ws, id)?;
    let names = components::of(&view.entity.document).map(|(name, _)| name.clone());
    let mut shown = Fields::new();
    for name in names.collect::<Vec<_>>() {
        let (component, held) = view.component(&name)?;
        let component = properties::component(&name, &component, &held);
        shown.insert(name, component);
    }
    let mut out = Fields::from([
        ("status".into(), state("ACTIVE")),
        ("hasChildEntities".into(), Raw::Bool(children)),
        ("components".into(), Raw::Object(shown)),
        ("areAllComponentsReturned".into(), Raw::Bool(true)),
    ]);
    copy(&view.entity.document, &SHOWN, &mut out);
    copy(&view.entity.document, &["workspaceId"], &mut out);
    attach::output(q, out)
}
const SHOWN: [&str; 7] = [
    "entityId",
    "entityName",
    "arn",
    "parentEntityId",
    "description",
    "creationDateTime",
    "updateDateTime",
];

/// The parent that a request gives to an entity.
fn moved(update: &Fields) -> std::result::Result<&str, super::Failure> {
    let parent = text(update, "parentEntityId");
    match (text(update, "updateType"), parent) {
        ("UPDATE", "") => Err(invalid("parentEntityUpdate UPDATE needs a parentEntityId.")),
        ("UPDATE", parent) => Ok(parent),
        _ if update.contains_key("parentEntityId") => Err(invalid(
            "parentEntityUpdate DELETE takes no parentEntityId.",
        )),
        _ => Ok(ROOT),
    }
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = target(q)?;
    if q.input.contains_key("compositeComponentUpdates") {
        let message = "compositeComponentUpdates are not supported by the simulator.";
        return Err(invalid(message).into());
    }
    plain_members(q.input, &["entityName", "description"])?;
    let (now, region) = (now(q), &q.call.region);
    let tx = mutation::begin(q.call.request, q.db)?;
    workspace(&tx, region, ws)?;
    let mut row = entity(&tx, region, ws, id)?;
    let document = &mut row.document;
    copy(q.input, &["entityName", "description"], document);
    let mut components = fields(document, "components").cloned().unwrap_or_default();
    for (name, raw) in fields(q.input, "componentUpdates").into_iter().flatten() {
        components::update(name, object(raw)?, &mut components)?;
    }
    document.insert("components".into(), Raw::Object(components));
    let place = Place {
        db: &tx,
        region,
        ws,
    };
    if let Some(update) = fields(q.input, "parentEntityUpdate") {
        let parent = moved(update)?;
        place.check_parent(id, parent)?;
        document.insert("parentEntityId".into(), string(parent));
    }
    let mut types = Types::load(&tx, region, ws)?;
    place.check(id, document, &mut types)?;
    document.insert("updateDateTime".into(), now.clone());
    write::update_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(
        q,
        Fields::from([
            ("updateDateTime".into(), now),
            ("state".into(), string("UPDATING")),
        ]),
    )
}

/// The entity and all entities below it. Each comes after its parent.
fn below(target: Row, entities: Vec<Row>) -> Vec<Row> {
    let mut children = BTreeMap::<String, Vec<Row>>::new();
    for entity in entities {
        let parent = text(&entity.document, "parentEntityId").to_owned();
        children.entry(parent).or_default().push(entity);
    }
    let mut found = vec![target];
    let mut next = 0;
    while let Some(entity) = found.get(next) {
        let below = children.remove(&entity.id).unwrap_or_default();
        found.extend(below);
        next += 1;
    }
    found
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
    let row = entity(&tx, region, ws, id)?;
    let doomed = below(row, read::list(&tx, MODEL, region, "entity", ws)?);
    if doomed.len() > 1 && !flag(q.input, "isRecursive") {
        return Err(invalid(format!(
            "Entity {id} has child entities; delete them first or set isRecursive."
        ))
        .into());
    }
    for row in doomed.iter().rev() {
        write::delete_row(&tx, row)?;
    }
    mutation::commit(q.call.request, tx)?;
    attach::output(q, Fields::from([("state".into(), string("DELETING"))]))
}

/// Whether an entity passes all filters.
fn matches(entity: &Row, types: &mut Types, filters: &[Raw]) -> Result<bool> {
    for filter in filters {
        let filter = match filter {
            Raw::Object(filter) if filter.len() == 1 => filter,
            _ => return Err(invalid("An entity filter sets exactly one member.").into()),
        };
        let passes = if let Some(parent) = filter.get("parentEntityId") {
            entity.document.get("parentEntityId") == Some(parent)
        } else if let Some(id) = filter.get("componentTypeId") {
            let mut components = components::of(&entity.document);
            components.any(|(_, component)| match component {
                Raw::Object(component) => component.get("componentTypeId") == Some(id),
                _ => false,
            })
        } else {
            has_external_id(entity, types, text(filter, "externalId"))?
        };
        if !passes {
            return Ok(false);
        }
    }
    Ok(true)
}

fn has_external_id(entity: &Row, types: &mut Types, id: &str) -> Result<bool> {
    let mut found = false;
    for (_, component) in components::of(&entity.document) {
        let component = object(component)?;
        let properties = types.effective(text(component, "componentTypeId"))?;
        for (name, value) in fields(component, "properties").into_iter().flatten() {
            let external = properties
                .get(name)
                .is_some_and(|property| flag(&property.definition, "isExternalId"));
            found |= external
                && object(value)?
                    .get("stringValue")
                    .is_some_and(|value| word(value) == id);
        }
    }
    Ok(found)
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let ws = text(q.input, "workspaceId");
    let arns = [workspace_arn(q, ws)];
    authorize(q, &arns)?;
    let scope = canonical(q.input.get("filters"))?;
    let page = Page::read(q, &format!("{ws}\0{scope}"))?;
    let after = match page.after.as_slice() {
        [] => 0,
        after => std::str::from_utf8(after)
            .ok()
            .and_then(|after| after.parse::<i64>().ok())
            .ok_or_else(foreign)?,
    };
    workspace(q.db, &q.call.region, ws)?;
    let mut types = Types::load(q.db, &q.call.region, ws)?;
    let entities = read::list(q.db, MODEL, &q.call.region, "entity", ws)?;
    let parents = entities
        .iter()
        .map(|entity| text(&entity.document, "parentEntityId"))
        .collect::<BTreeSet<_>>();
    let mut out = Fields::new();
    let (mut summaries, mut last) = (Vec::new(), 0);
    for entity in &entities {
        if entity.seq <= after || !matches(entity, &mut types, items(q.input, "filters"))? {
            continue;
        }
        if summaries.len() == page.size {
            out.insert("nextToken".into(), page.token(&last.to_string()));
            break;
        }
        let children = parents.contains(entity.id.as_str());
        let mut summary = Fields::from([
            ("status".into(), state("ACTIVE")),
            ("hasChildEntities".into(), Raw::Bool(children)),
        ]);
        copy(&entity.document, &SHOWN, &mut summary);
        summaries.push(Raw::Object(summary));
        last = entity.seq;
    }
    out.insert("entitySummaries".into(), Raw::Array(summaries));
    attach::output(q, out)
}

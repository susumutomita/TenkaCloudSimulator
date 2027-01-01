//! What the components of an entity hold: their properties and the latest
//! values of static ones.
use super::{
    Checked, Fields, Lookup, Page, Raw, Result, authorize, components as stored, copy,
    entities::{View, target},
    entity_arn, fields, invalid, items, object,
    schema::Properties,
    state, string, text, type_arn, unsupported, word, workspace_arn,
};
use tenka_sim_aws_catalog::{
    attach::{self, Input},
    project::Projection,
};

fn simple(input: &Fields, members: &[&str]) -> Checked {
    let why = ", which serves no composite components or property groups";
    unsupported(input, members, why)
}

/// A component as the official output shows it.
pub(super) fn component(name: &str, component: &Fields, properties: &Properties) -> Raw {
    let values = fields(component, "properties");
    let shown = properties.iter().map(|(name, property)| {
        let mut shown = Fields::from([
            ("definition".into(), property.shown()),
            ("areAllPropertyValuesReturned".into(), Raw::Bool(true)),
        ]);
        if let Some(value) = values.and_then(|values| values.get(name)) {
            shown.insert("value".into(), value.clone());
        }
        (name.clone(), Raw::Object(shown))
    });
    let mut out = Fields::from([
        ("componentName".into(), string(name)),
        ("status".into(), state("ACTIVE")),
        ("properties".into(), Raw::Object(shown.collect())),
        ("areAllPropertiesReturned".into(), Raw::Bool(true)),
    ]);
    copy(component, &["componentTypeId", "description"], &mut out);
    Raw::Object(out)
}

fn summaries(member: &str, items: Vec<Raw>, next: Option<Raw>) -> Fields {
    let mut out = Fields::from([(member.into(), Raw::Array(items))]);
    if let Some(next) = next {
        out.insert("nextToken".into(), next);
    }
    out
}

/// ListComponents.
pub(super) fn components(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = target(q)?;
    simple(q.input, &["componentPath"])?;
    let view = View::load(q.db, &q.call.region, ws, id)?;
    let names = stored::of(&view.entity.document).map(|(name, _)| name.as_str());
    let page = Page::read(q, &format!("{ws}\0{id}"))?;
    let (names, next) = page.names(&names.collect::<Vec<_>>());
    let mut items = Vec::new();
    for (name, component) in stored::of(&view.entity.document) {
        if !names.contains(&name.as_str()) {
            continue;
        }
        let mut summary = Fields::from([
            ("componentName".into(), string(name)),
            ("status".into(), state("ACTIVE")),
        ]);
        let members = ["componentTypeId", "description"];
        copy(object(component)?, &members, &mut summary);
        items.push(Raw::Object(summary));
    }
    attach::output(q, summaries("componentSummaries", items, next))
}

/// ListProperties.
pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (ws, id) = target(q)?;
    simple(q.input, &["componentPath"])?;
    let name = text(q.input, "componentName");
    if name.is_empty() {
        return Err(invalid(
            "The simulator lists the properties of one component: specify componentName.",
        )
        .into());
    }
    let (component, properties) = View::load(q.db, &q.call.region, ws, id)?.component(name)?;
    let names = properties.keys().map(String::as_str).collect::<Vec<_>>();
    let (names, next) = Page::read(q, &format!("{ws}\0{id}\0{name}"))?.names(&names);
    let values = fields(&component, "properties");
    let items = names.into_iter().filter_map(|name| {
        let mut summary = Fields::from([
            ("propertyName".into(), string(name)),
            ("definition".into(), properties.get(name)?.shown()),
            ("areAllPropertyValuesReturned".into(), Raw::Bool(true)),
        ]);
        if let Some(value) = values.and_then(|values| values.get(name)) {
            summary.insert("value".into(), value.clone());
        }
        Some(Raw::Object(summary))
    });
    attach::output(q, summaries("propertySummaries", items.collect(), next))
}

/// GetPropertyValue: the stored value of static properties of one component,
/// or else the default of their definition.
pub(super) fn value(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    simple(
        q.input,
        &[
            "componentPath",
            "propertyGroupName",
            "tabularConditions",
            "maxResults",
            "nextToken",
        ],
    )?;
    let (ws, id) = (text(q.input, "workspaceId"), text(q.input, "entityId"));
    let name = text(q.input, "componentName");
    if id.is_empty() || name.is_empty() {
        return Err(invalid(
            "The simulator answers entity-specific queries only: specify entityId and componentName.",
        )
        .into());
    }
    let arns = [workspace_arn(q, ws), entity_arn(q, ws, id)];
    authorize(q, &arns)?;
    let (component, properties) = View::load(q.db, &q.call.region, ws, id)?.component(name)?;
    let of = text(&component, "componentTypeId");
    if let Some(Raw::String(asked)) = q.input.get("componentTypeId")
        && asked != of
    {
        return Err(invalid(format!(
            "Component {name} has component type {of}, not {asked}."
        ))
        .into());
    }
    // The type is known only now. It is authorized before any value leaves.
    let arns = [type_arn(q, ws, of)];
    authorize(q, &arns)?;
    let values = fields(&component, "properties");
    let mut out = Fields::new();
    for selected in items(q.input, "selectedProperties").iter().map(word) {
        let Some(property) = properties.get(selected) else {
            return Err(invalid(format!("Component {name} has no property {selected}.")).into());
        };
        let reference = Fields::from([
            ("entityId".into(), string(id)),
            ("componentName".into(), string(name)),
            ("propertyName".into(), string(selected)),
        ]);
        let mut latest = Fields::from([("propertyReference".into(), Raw::Object(reference))]);
        let value = values.and_then(|values| values.get(selected));
        if let Some(value) = value.or_else(|| property.definition.get("defaultValue")) {
            latest.insert("propertyValue".into(), value.clone());
        }
        out.insert(selected.into(), Raw::Object(latest));
    }
    attach::output(
        q,
        Fields::from([("propertyValues".into(), Raw::Object(out))]),
    )
}

//! The components of an entity, as its document holds them, and the changes
//! that a request makes to them.
use super::{
    Checked, Fields, Raw, fields, internal, invalid, missing, object, plain, string, text,
};
use tenka_sim_aws_catalog::value::Failure;

type Result<T> = std::result::Result<T, Failure>;

pub(super) fn of(document: &Fields) -> impl Iterator<Item = (&String, &Raw)> {
    fields(document, "components").into_iter().flatten()
}

/// A component of a request in its stored form.
pub(super) fn input(name: &str, raw: &Fields) -> Result<Fields> {
    if raw.contains_key("propertyGroups") {
        return Err(invalid(format!(
            "Component {name}: propertyGroups are not supported by the simulator."
        )));
    }
    create(name, raw, "properties")
}

fn create(name: &str, raw: &Fields, requests: &str) -> Result<Fields> {
    let id = text(raw, "componentTypeId");
    if id.is_empty() {
        return Err(invalid(format!(
            "Component {name} needs a componentTypeId."
        )));
    }
    let mut component = Fields::from([("componentTypeId".into(), string(id))]);
    describe(raw, &mut component)?;
    let mut values = Fields::new();
    for (property, request) in fields(raw, requests).into_iter().flatten() {
        apply(name, property, object(request)?, &mut values, true)?;
    }
    component.insert("properties".into(), Raw::Object(values));
    Ok(component)
}

fn describe(raw: &Fields, component: &mut Fields) -> Checked {
    plain(text(raw, "description"), "description")?;
    super::copy(raw, &["description"], component);
    Ok(())
}

/// Apply the request for one property. Without its stored value a property
/// has the default of its definition.
fn apply(
    component: &str,
    property: &str,
    request: &Fields,
    values: &mut Fields,
    creating: bool,
) -> Checked {
    let refuse = |why: &str| {
        Err(invalid(format!(
            "Component {component} property {property}{why}"
        )))
    };
    if request.contains_key("definition") {
        return refuse(
            ": property definitions on a component are not supported by the simulator; define them on the component type.",
        );
    }
    let kind = text(request, "updateType");
    if matches!(kind, "DELETE" | "RESET_VALUE") {
        if creating {
            return refuse(&format!(
                ": updateType {kind} applies to an existing component."
            ));
        }
        if request.contains_key("value") {
            return refuse(&format!(": updateType {kind} takes no value."));
        }
        values.remove(property);
        return Ok(());
    }
    let Some(value) = request.get("value") else {
        return refuse(" needs a value.");
    };
    values.insert(property.into(), value.clone());
    Ok(())
}

/// Apply the request for one component of an entity. It updates the component
/// unless it says otherwise.
pub(super) fn update(name: &str, raw: &Fields, components: &mut Fields) -> Checked {
    if raw.contains_key("propertyGroupUpdates") {
        return Err(invalid(format!(
            "Component {name}: propertyGroupUpdates are not supported by the simulator."
        )));
    }
    let absent = || missing(format!("The component {name}"));
    let kind = text(raw, "updateType");
    if kind == "CREATE" {
        if components.contains_key(name) {
            return Err(invalid(format!("Component {name} already exists.")));
        }
        let component = create(name, raw, "propertyUpdates")?;
        components.insert(name.into(), Raw::Object(component));
        return Ok(());
    }
    if kind == "DELETE" {
        return components.remove(name).map(|_| ()).ok_or_else(absent);
    }
    let mut component = object(components.get(name).ok_or_else(absent)?)?.clone();
    if raw.contains_key("componentTypeId")
        && raw.get("componentTypeId") != component.get("componentTypeId")
    {
        return Err(invalid(format!(
            "Component {name} cannot change its component type; delete it and create it again."
        )));
    }
    describe(raw, &mut component)?;
    let Some(Raw::Object(values)) = component.get_mut("properties") else {
        return Err(internal());
    };
    for (property, request) in fields(raw, "propertyUpdates").into_iter().flatten() {
        apply(name, property, object(request)?, values, false)?;
    }
    components.insert(name.into(), Raw::Object(component));
    Ok(())
}

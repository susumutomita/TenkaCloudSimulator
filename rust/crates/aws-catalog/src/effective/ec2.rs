//! Go gives request shapes shared with XML responses distinct Parameter
//! identities. Preserve the official response graph and its wire names.
use crate::model::{Model, Shape};
use anyhow::{Result, ensure};
use std::collections::{BTreeMap, BTreeSet};

fn reach(
    shapes: &BTreeMap<String, Shape>,
    mut pending: Vec<String>,
    output: bool,
) -> BTreeSet<String> {
    let mut seen = BTreeSet::new();
    while let Some(name) = pending.pop() {
        if name.is_empty() || !seen.insert(name.clone()) {
            continue;
        }
        let s = &shapes[&name];
        pending.extend(s.members.values().map(|m| m.shape.clone()));
        if output || s.kind == "list" {
            pending.extend(s.member.iter().map(|m| m.shape.clone()));
        }
        if output {
            pending.extend(s.key.iter().chain(&s.value).map(|m| m.shape.clone()));
        }
    }
    seen
}

pub(super) fn bind(model: &mut Model) -> Result<()> {
    let output = reach(
        &model.shapes,
        model
            .operations
            .values()
            .filter_map(|o| o.output.clone())
            .collect(),
        true,
    );
    let inputs = reach(
        &model.shapes,
        model
            .operations
            .values()
            .filter_map(|o| o.input.clone())
            .collect(),
        false,
    );
    let rename = |name: &str| {
        if output.contains(name) {
            format!("{name}Parameter")
        } else {
            name.to_owned()
        }
    };
    let mut changes = BTreeMap::new();
    for name in inputs {
        let own = rename(&name);
        ensure!(
            own == name || !model.shapes.contains_key(&own),
            "EC2 input alias collision {own}"
        );
        let mut shape = model.shapes[&name].clone();
        shape.location_name = None;
        if shape.kind == "list" {
            shape.flattened = true;
            if let Some(m) = shape.member.as_mut() {
                *m = serde_json::from_value(serde_json::json!({"shape":rename(&m.shape)}))?;
            }
        }
        for (field, m) in &mut shape.members {
            // Keep explicit queryName so the shared serializer does not capitalize it again.
            let wire = crate::query::wire_name(model, field, m);
            if m.query_name.is_some()
                || m.location_name.is_some()
                || model.shapes[&m.shape].location_name.is_some()
            {
                m.location_name = Some(wire);
            }
            m.idempotency_token |= field == "ClientToken";
            m.shape = rename(&m.shape);
        }
        changes.insert(own, shape);
    }
    model.shapes.extend(changes);
    for op in model.operations.values_mut() {
        if let Some(name) = &mut op.input {
            *name = rename(name);
        }
    }
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-ec2")))]
#[test]
fn shared_tags_have_independent_request_and_response_shapes() {
    let mut s = crate::load("ec2").unwrap();
    let count = s.model().shapes.len();
    s.effective().unwrap();
    let m = s.model();
    assert_eq!(m.shapes.len(), count + 70);
    assert_eq!(
        crate::tags::tag_like(m, "TagSpecificationList"),
        ("specifications", "TagListParameter", "")
    );
    assert_eq!(
        m.shapes["TagListParameter"].member.as_ref().unwrap().shape,
        "TagParameter"
    );
    assert_eq!(m.shapes["TagList"].member.as_ref().unwrap().shape, "Tag");
}

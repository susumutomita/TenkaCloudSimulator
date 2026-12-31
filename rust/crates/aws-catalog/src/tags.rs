//! Common catalog tag bindings. Operate on logical member names after
//! validation and before projection, even when EC2 uses wire aliases.
use crate::{
    model::Model,
    raw::{Fault, Raw},
    spec::Service,
    store::write::MAX_TAGS_PER_RESOURCE,
};
use std::collections::BTreeMap;
#[cfg(test)]
mod tests;

type Tags = BTreeMap<String, String>;
const NONE: (&str, &str, &str) = ("", "", "");
const PAIRS: [(&str, &str); 4] = [
    ("Key", "Value"),
    ("key", "value"),
    ("TagKey", "TagValue"),
    ("tagKey", "tagValue"),
];

/// Returns (kind, key member, value member). For specifications the second
/// item names the nested Tags shape instead.
pub fn tag_like<'m>(model: &'m Model, shape: &str) -> (&'static str, &'m str, &'m str) {
    let Some(shape) = model.shapes.get(shape) else {
        return NONE;
    };
    if shape.kind == "map"
        && [&shape.key, &shape.value].into_iter().all(|m| {
            m.as_ref()
                .and_then(|m| model.shapes.get(&m.shape))
                .is_some_and(|s| s.kind == "string")
        })
    {
        return ("map", "", "");
    }
    if shape.kind != "list" {
        return NONE;
    }
    let Some(element) = shape
        .member
        .as_ref()
        .and_then(|m| model.shapes.get(&m.shape))
    else {
        return NONE;
    };
    if element.kind != "structure" || element.members.len() != 2 {
        return NONE;
    }
    let members = &element.members;
    if let Some(tags) = members.get("Tags")
        && members
            .get("ResourceType")
            .is_some_and(|m| !m.shape.is_empty())
    {
        return ("specifications", &tags.shape, "");
    }
    for (k, v) in PAIRS {
        if members.contains_key(k) && members.contains_key(v) {
            return ("list", k, v);
        }
    }
    NONE
}
pub fn is_tag_shape(model: &Model, shape: &str) -> bool {
    !tag_like(model, shape).0.is_empty()
}
pub fn tag_member<'m>(model: &'m Model, shape: &str) -> &'m str {
    let Some(shape) = model.shapes.get(shape) else {
        return "";
    };
    for name in ["Tags", "tags", "TagList", "tagList", "Tag"] {
        if shape
            .members
            .get(name)
            .is_some_and(|m| is_tag_shape(model, &m.shape))
        {
            return name;
        }
    }
    shape
        .members
        .iter()
        .find(|(name, m)| {
            name.to_ascii_lowercase().contains("tag") && is_tag_shape(model, &m.shape)
        })
        .map_or("", |(name, _)| name.as_str())
}

fn text(value: Option<&Raw>) -> String {
    match value {
        Some(Raw::String(s)) => s.clone(),
        _ => String::new(),
    }
}

/// List pairs allow omitted values. Later occurrences overwrite earlier
/// ones, including occurrences from another EC2 resource specification.
pub fn tags_from(model: &Model, shape: &str, value: &Raw) -> Tags {
    let (kind, key, val) = tag_like(model, shape);
    let mut tags = Tags::new();
    match (kind, value) {
        ("map", Raw::Object(fields)) => {
            for (k, v) in fields {
                if let Raw::String(s) = v {
                    tags.insert(k.clone(), s.clone());
                }
            }
        }
        ("list", Raw::Array(items)) => {
            for item in items {
                if let Raw::Object(pair) = item {
                    tags.insert(text(pair.get(key)), text(pair.get(val)));
                }
            }
        }
        ("specifications", Raw::Array(items)) => {
            for item in items {
                if let Raw::Object(spec) = item
                    && let Some(nested) = spec.get("Tags")
                {
                    tags.extend(tags_from(model, key, nested));
                }
            }
        }
        _ => {}
    }
    tags
}

pub fn render_tags(model: &Model, shape: &str, tags: &Tags) -> Raw {
    let (kind, key, val) = tag_like(model, shape);
    if kind == "map" {
        return Raw::Object(
            tags.iter()
                .map(|(k, v)| (k.clone(), Raw::String(v.clone())))
                .collect(),
        );
    }
    Raw::Array(
        tags.iter()
            .map(|(k, v)| {
                Raw::Object(
                    [
                        (key.to_owned(), Raw::String(k.clone())),
                        (val.to_owned(), Raw::String(v.clone())),
                    ]
                    .into(),
                )
            })
            .collect(),
    )
}
pub fn tag_limit(service: &Service) -> usize {
    match service.definition().model.as_str() {
        "cleanrooms" | "controltower" | "network-security-manager" => 200,
        _ => MAX_TAGS_PER_RESOURCE,
    }
}
pub fn check_limit(service: &Service, tags: &Tags) -> Result<(), Fault> {
    let max = tag_limit(service);
    if tags.len() > max {
        return Err(Fault {
            kind: "tags".into(),
            message: format!("At most {max} tags are supported per resource."),
        });
    }
    Ok(())
}

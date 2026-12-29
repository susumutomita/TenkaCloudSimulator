//! OpenAPI from the same normalized operations and official SDK shapes as the catalog.
use serde_json::{Value, json};
mod extended;
mod json_protocol;
mod query;
mod rest;
mod shape;
include!(concat!(env!("OUT_DIR"), "/aws.rs"));

struct Catalog {
    model: Value,
    spec: Value,
    schemas: Value,
}

fn text(v: &Value) -> &str {
    v.as_str().unwrap_or_default()
}

pub(super) fn document(file: &str) -> Option<Value> {
    if file == "index.json" {
        return Some(
            serde_json::from_slice(include_bytes!(concat!(env!("OUT_DIR"), "/aws_index.json")))
                .unwrap(),
        );
    }
    let (spec, model) = data(file)?;
    let mut catalog = Catalog {
        model: serde_json::from_slice(model).unwrap(),
        spec: serde_json::from_slice(spec).unwrap(),
        schemas: json!({}),
    };
    let mut ops = catalog.spec["Ops"].take();
    let ops = ops.as_array_mut().unwrap();
    ops.sort_by(|a, b| text(&a["Name"]).cmp(text(&b["Name"])));
    let paths = match text(&catalog.model["metadata"]["protocol"]) {
        "json" => catalog.json_paths(ops),
        "query" | "ec2" => catalog.query_paths(ops),
        "rest-json" => catalog.rest_paths(ops),
        _ => return None,
    };
    let meta = &catalog.model["metadata"];
    let tag = text(&catalog.spec["Title"]);
    let bounds = catalog.spec["Bounds"]
        .as_array()
        .into_iter()
        .flatten()
        .map(text)
        .collect::<Vec<_>>()
        .join(" ");
    let description = format!(
        "Bounded simulator subset of the official {} API ({}). Every other official operation returns HTTP 501 UnknownOperationException. {bounds}",
        text(&meta["serviceFullName"]),
        text(&meta["apiVersion"])
    );
    Some(json!({
        "openapi":"3.1.0",
        "info":{"title":format!("{tag} (simulator catalog)"),"version":meta["apiVersion"],"description":description},
        "servers":[{"url":"/","description":"This simulator only"}],
        "tags":[{"name":tag,"description":description}],
        "paths":paths, "components":{"schemas":catalog.schemas},
        "x-simulator-source":catalog.model["source"]
    }))
}

mod descriptors;
pub(crate) use descriptors::descriptors;

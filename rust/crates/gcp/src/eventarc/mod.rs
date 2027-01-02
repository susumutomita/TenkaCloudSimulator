//! Read-only Eventarc catalog. No trigger state or workers.
use crate::front::{self, Service, missing, unserved};
use crate::regional::{PAGING, locations, resource};
use http::{Request, Response};

use serde_json::{Value, json};
use tenka_sim_rules::gcp::{eventarc as rules, rest::quoted};

/// Includes the two multi-regions supported by the storage catalog.
const LOCATIONS: &[&str] = &[
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
    "us",
    "eu",
];
const SERVICE: Service = Service {
    name: "Eventarc",
    prefix: "/eventarc/v1/",
    locations: LOCATIONS,
    methods: &[
        (
            "GET locations",
            "projects.locations.list",
            "eventarc.locations.list",
            PAGING,
            0,
        ),
        (
            "GET locations/*",
            "projects.locations.get",
            "eventarc.locations.get",
            &[],
            0,
        ),
        (
            "GET locations/*/providers",
            "projects.locations.providers.list",
            "eventarc.providers.list",
            PAGING,
            0,
        ),
        (
            "GET locations/*/providers/*",
            "projects.locations.providers.get",
            "eventarc.providers.get",
            &[],
            0,
        ),
    ],
    unserved: &[],
    valid_id: |collection, id| collection == "providers" && id.len() <= 100,
};
fn provider(location: &str) -> Value {
    let types = rules::TYPES.map(|(name, description)| {
        json!({
            "type": name, "description": description,
            "eventSchemaUri": "https://github.com/googleapis/google-cloudevents/blob/master/proto/google/events/cloud/storage/v1/events.proto",
            "filteringAttributes": [
                {"attribute": "type", "required": true, "description": "The type of the event."},
                {"attribute": "bucket", "required": true, "description": "The bucket with the object."},
            ],
        })
    });
    json!({
        "name": resource(location, "providers", rules::PROVIDER),
        "displayName": "Cloud Storage", "eventTypes": types,
    })
}

pub fn handles(request: &Request<Vec<u8>>) -> bool {
    request.uri().path().starts_with(SERVICE.prefix)
}

pub fn capabilities() -> Value {
    json!({
        "console": false, "project": crate::PROJECT, "locations": SERVICE.locations,
        "endpoint": "/_simulator/providers/gcp/eventarc/v1",
        "methods": SERVICE.ids(),
        "bounds": ["Read-only catalog. No deployment, execution or delivery."]
    })
}

pub fn handle(subject: &str, request: &Request<Vec<u8>>) -> Response<Vec<u8>> {
    SERVICE.serve(subject, request, |call| {
        if let Some(reply) = locations(SERVICE.locations, call)? {
            return Ok(reply);
        }
        let location = &call.ids[0];
        let id = call.ids.get(1).map_or("", String::as_str);
        match call.key() {
            "GET locations/*/providers" => {
                let key = |_: &()| resource(location, "providers", rules::PROVIDER);
                let shown = |_: &()| provider(location);
                front::list(&call.query, "providers", 100, vec![()], key, shown)
            }
            "GET locations/*/providers/*" if id == rules::PROVIDER => Ok(provider(location)),
            "GET locations/*/providers/*" => Err(missing(format!(
                "The simulator has no provider {}. The catalog lists {}.",
                quoted(id, 100),
                rules::PROVIDER
            ))),
            _ => Err(unserved("Only catalog reads are available.")),
        }
    })
}

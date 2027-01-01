//! Eventarc v1: the triggers of Eventarc Standard. They deliver the changes of
//! the local Cloud Storage to workflows and functions.
use crate::front::{self, Result, Service, fault, missing, wrong};
use crate::jobs::{Bell, Worker};
use crate::message::{self, Fields, Kind};
use crate::regional::{Change, PAGING, Regional, is_operation, resource};
use crate::{PROJECT, cloudfunctions, regional_methods, rest::Checked, retention::History};
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Map, Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::eventarc::{self as rules, Filter, Watched};
use tenka_sim_rules::gcp::rest::quoted;

mod destinations;
mod event;
#[cfg(test)]
mod tests;
mod triggers;
mod worker;

pub use event::{Event, Outcome};
pub use triggers::{Binding, bind, unbind, unwatch};
use triggers::{Destination, Trigger, WORKFLOWS};

static WORKFLOWS_BELL: Bell = Bell::new();
pub static TO_WORKFLOWS: Worker = Worker {
    name: "Eventarc",
    bell: &WORKFLOWS_BELL,
    step: |work| worker::to_workflow(work, destinations::start),
};

static FUNCTIONS_BELL: Bell = Bell::new();
/// Another worker, because a slow function must not hold up the workflows.
pub static TO_FUNCTIONS: Worker = Worker {
    name: "Eventarc",
    bell: &FUNCTIONS_BELL,
    step: |work| worker::to_function(work, cloudfunctions::receive),
};

/// Those of the buckets, which can be multi-regions.
const LOCATIONS: &[&str] = &[
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
    "us",
    "eu",
];
const MOST_BODY: usize = 32 << 10;

const REGION: Regional = Regional {
    name: "eventarc",
    metadata: "google.cloud.eventarc.v1.OperationMetadata",
    locations: LOCATIONS,
    history: History::Eventarc,
};

const NO_KEYS: &str = "The simulator has no channels and no customer-managed keys for them.";
const NO_CHANNELS: &str =
    "The simulator has no channels, because no events come from outside of it.";
const NO_ADVANCED: &str =
    "The simulator has the triggers of Eventarc Standard and not Eventarc Advanced.";

const SERVICE: Service = Service {
    name: "Eventarc",
    prefix: "/eventarc/v1/",
    locations: LOCATIONS,
    methods: regional_methods!(
        "eventarc",
        [
            (
                "GET locations/*/providers",
                "projects.locations.providers.list",
                "eventarc.providers.list",
                PAGING,
                0
            ),
            (
                "GET locations/*/providers/*",
                "projects.locations.providers.get",
                "eventarc.providers.get",
                &[],
                0
            ),
            (
                "GET locations/*/triggers",
                "projects.locations.triggers.list",
                "eventarc.triggers.list",
                PAGING,
                0
            ),
            (
                "GET locations/*/triggers/*",
                "projects.locations.triggers.get",
                "eventarc.triggers.get",
                &[],
                0
            ),
            (
                "POST locations/*/triggers",
                "projects.locations.triggers.create",
                "eventarc.triggers.create",
                &["triggerId"],
                MOST_BODY
            ),
            (
                "PATCH locations/*/triggers/*",
                "projects.locations.triggers.patch",
                "eventarc.triggers.update",
                &["updateMask"],
                MOST_BODY
            ),
            (
                "DELETE locations/*/triggers/*",
                "projects.locations.triggers.delete",
                "eventarc.triggers.delete",
                &["etag"],
                0
            ),
        ]
    ),
    unserved: &[
        ("GET locations/*/googleChannelConfig", NO_KEYS),
        ("PATCH locations/*/googleChannelConfig", NO_KEYS),
        ("GET locations/*/channels", NO_CHANNELS),
        ("POST locations/*/channels", NO_CHANNELS),
        ("GET locations/*/channelConnections", NO_CHANNELS),
        ("POST locations/*/channelConnections", NO_CHANNELS),
        ("GET locations/*/messageBuses", NO_ADVANCED),
        ("POST locations/*/messageBuses", NO_ADVANCED),
        ("GET locations/*/enrollments", NO_ADVANCED),
        ("POST locations/*/enrollments", NO_ADVANCED),
        ("GET locations/*/pipelines", NO_ADVANCED),
        ("POST locations/*/pipelines", NO_ADVANCED),
        ("GET locations/*/googleApiSources", NO_ADVANCED),
        ("POST locations/*/googleApiSources", NO_ADVANCED),
    ],
    valid_id: |collection, id| match collection {
        "triggers" => rules::is_trigger_id(id, 70),
        "providers" => id.len() <= 100,
        "operations" => is_operation(id),
        _ => false,
    },
};

const TRIGGER: Fields = &[
    ("name", Kind::Text),
    ("uid", Kind::Text),
    ("createTime", Kind::Text),
    ("updateTime", Kind::Text),
    (
        "eventFilters",
        Kind::List(&Kind::Object(&[
            ("attribute", Kind::Text),
            ("value", Kind::Text),
            ("operator", Kind::Text),
        ])),
    ),
    (
        "destination",
        Kind::Object(&[("workflow", Kind::Text), ("cloudFunction", Kind::Text)]),
    ),
    ("labels", Kind::Labels),
    ("conditions", Kind::Any),
    ("eventDataContentType", Kind::Text),
    ("retryPolicy", Kind::Object(&[("maxAttempts", Kind::Int64)])),
    ("etag", Kind::Text),
];
const CHANGEABLE: &[&str] = &[
    "destination",
    "eventFilters",
    "labels",
    "retryPolicy",
    "eventDataContentType",
];

pub fn owns(path: &str) -> bool {
    path.starts_with(SERVICE.prefix)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "project": PROJECT, "locations": LOCATIONS,
        "reference": "/_simulator/docs/gcp-eventarc.html",
        "endpoint": "/_simulator/providers/gcp/eventarc/v1",
        "methods": SERVICE.ids(), "eventTypes": rules::TYPES.map(|(name, _)| name),
    })))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    SERVICE.serve(subject, request, |call| {
        let tx = db.transaction()?;
        let reply = answer(&tx, host, call)?;
        tx.commit()?;
        Ok(reply)
    })
}

fn answer(tx: &Transaction<'_>, host: &dyn Host, call: &Checked<'_>) -> Result<Value> {
    if let Some(reply) = REGION.answer(tx, call)? {
        return Ok(reply);
    }
    let location = call.ids[0].as_str();
    let id = call.ids.get(1).map_or("", String::as_str);
    let report = |verb, trigger: &Trigger| {
        let change = Change {
            verb,
            target: &trigger.name(),
            kind: "google.cloud.eventarc.v1.Trigger",
            response: trigger.show().into(),
            more: Map::from_iter([("apiVersion".into(), "v1".into())]),
        };
        REGION.done(tx, host, location, change)
    };
    match call.key() {
        "GET locations/*/providers" => {
            let key = |_: &()| resource(location, "providers", rules::PROVIDER);
            let shown = |_: &()| provider(location);
            front::list(&call.query, "providers", 100, vec![()], key, shown)
        }
        "GET locations/*/providers/*" if id == rules::PROVIDER => Ok(provider(location)),
        "GET locations/*/providers/*" => Err(missing(format!(
            "The simulator has no provider {}. It delivers the events of {}.",
            quoted(id, 100),
            rules::PROVIDER
        ))),
        "GET locations/*/triggers" => {
            let all = triggers::all(tx, location)?;
            let key = |t: &Trigger| t.id.clone();
            front::list(&call.query, "triggers", 100, all, key, |t| t.show().into())
        }
        "GET locations/*/triggers/*" => Ok(triggers::find(tx, location, id)?.show().into()),
        "POST locations/*/triggers" => {
            let id = front::parameter(&call.query, "triggerId");
            create(tx, host, location, id, call.body)?;
            report("create", &triggers::find(tx, location, id)?)
        }
        "PATCH locations/*/triggers/*" => {
            let mask = front::parameter(&call.query, "updateMask");
            patch(tx, host, (location, id), mask, call.body)?;
            report("update", &triggers::find(tx, location, id)?)
        }
        "DELETE locations/*/triggers/*" => {
            let trigger = own(tx, location, id)?;
            let etag = front::parameter(&call.query, "etag");
            if !etag.is_empty() && etag != trigger.etag() {
                return Err(fault(
                    409,
                    "ABORTED",
                    "The trigger changed. Its etag is another one now.",
                ));
            }
            triggers::delete(tx, trigger.seq)?;
            report("delete", &trigger)
        }
        _ => Err("an eventarc method has no handler".into()),
    }
}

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

/// A trigger that a request can change.
fn own(tx: &Transaction<'_>, location: &str, id: &str) -> Result<Trigger> {
    let trigger = triggers::find(tx, location, id)?;
    rules::own(&trigger.function())?;
    Ok(trigger)
}

/// The trigger in a body, without the members that are empty.
fn decode(body: &[u8]) -> Result<Map<String, Value>> {
    let why = "The simulator delivers the events of Cloud Storage to workflows. It has no service accounts, channels, transports, Cloud Run services, GKE services and HTTP endpoints for a trigger.";
    let mut given = message::decode(body, "Trigger", why, TRIGGER)?;
    check_conditions(given.get("conditions"))?;
    for name in ["destination", "retryPolicy"] {
        if let Some(Value::Object(fields)) = given.get_mut(name) {
            fields.retain(|_, value| *value != "" && *value != 0);
        }
    }
    given.retain(|name, value| match value {
        Value::Object(fields) => !fields.is_empty() || name == "retryPolicy",
        Value::Array(items) => !items.is_empty(),
        other => *other != "",
    });
    Ok(given)
}

/// The conditions come from the service. They are not read, but their form is.
fn check_conditions(given: Option<&Value>) -> Result<()> {
    let wrong_type =
        |path: &str| wrong(format!("Trigger.conditions{path} has the wrong JSON type."));
    let Some(given) = given else {
        return Ok(());
    };
    for condition in given.as_object().ok_or_else(|| wrong_type(""))?.values() {
        let fields = match condition {
            Value::Null => continue,
            Value::Object(fields) => fields,
            _ => return Err(wrong_type("")),
        };
        for (name, value) in fields {
            let name = name.to_ascii_lowercase();
            if matches!(name.as_str(), "code" | "message") && !value.is_string() && !value.is_null()
            {
                return Err(wrong_type(&format!(".{name}")));
            }
        }
    }
    Ok(())
}

/// What a trigger watches and where it delivers.
fn check<'a>(
    tx: &Transaction<'_>,
    trigger: &'a Map<String, Value>,
) -> Result<(Watched<'a>, Destination)> {
    fn text<'v>(value: &'v Value, name: &str) -> &'v str {
        value[name].as_str().unwrap_or_default()
    }
    let member = |name: &str| trigger.get(name).unwrap_or(&Value::Null);
    let filters = member("eventFilters").as_array().into_iter().flatten();
    let watched = rules::watched(filters.map(|filter| Filter {
        attribute: text(filter, "attribute"),
        value: text(filter, "value"),
        operator: text(filter, "operator"),
    }))?;
    let to = member("destination");
    let (at, id) = rules::workflow(
        &PROJECT,
        rules::Delivery {
            content_type: member("eventDataContentType").as_str().unwrap_or_default(),
            has_retry_policy: trigger.contains_key("retryPolicy"),
            cloud_function: text(to, "cloudFunction"),
            workflow: text(to, "workflow"),
        },
    )?;
    if !destinations::exists(tx, at, id)? {
        let name = resource(at, WORKFLOWS, id);
        return Err(wrong(format!("The workflow {name} does not exist.")));
    }
    Ok((watched, Destination::new(WORKFLOWS, at, id)))
}

fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    location: &str,
    id: &str,
    body: &[u8],
) -> Result<()> {
    rules::new_id(id)?;
    let given = decode(body)?;
    if given
        .get("name")
        .is_some_and(|name| *name != resource(location, "triggers", id))
    {
        return Err(wrong(
            "The name of the trigger does not match its parent and triggerId.",
        ));
    }
    let (watched, to) = check(tx, &given)?;
    let new = triggers::New {
        location,
        id,
        to: &to,
        watched,
        once: false,
        labels: given.get("labels"),
    };
    triggers::insert(tx, host, &new)?;
    TO_WORKFLOWS.bell.ring();
    Ok(())
}

fn patch(
    tx: &Transaction<'_>,
    host: &dyn Host,
    (location, id): (&str, &str),
    mask: &str,
    body: &[u8],
) -> Result<()> {
    let given = decode(body)?;
    let mask = match mask {
        "*" => CHANGEABLE.join(","),
        "" => named(body)?,
        mask => mask.to_owned(),
    };
    let before = own(tx, location, id)?;
    let after = message::merge(&mask, CHANGEABLE, TRIGGER, &before.show(), &given)?;
    let inside = |path: &&str| {
        let path = path.trim();
        path.starts_with("eventFilters.") || path.starts_with("event_filters.")
    };
    if let Some(path) = mask.split(',').find(inside) {
        // A mask cannot reach into the elements of a list.
        return Err(wrong(format!(
            "updateMask: {path:.64} does not name a field."
        )));
    }
    let (watched, to) = check(tx, &after)?;
    rules::same_type(&before.kind, watched.kind)?;
    triggers::update(tx, host, &before, watched.bucket, &to, after.get("labels"))
}

/// The mask of a request without one: the fields in its body, also null ones.
fn named(body: &[u8]) -> Result<String> {
    let given: Option<Map<String, Value>> = match body {
        b"" => None,
        body => serde_json::from_slice(body)?,
    };
    let given = given.unwrap_or_default();
    let names: Vec<&str> = given
        .keys()
        .map(String::as_str)
        .filter(|name| CHANGEABLE.contains(name))
        .collect();
    if names.is_empty() {
        return Err(wrong(format!(
            "The request changes nothing. The fields that can change are {}.",
            CHANGEABLE.join(", ")
        )));
    }
    Ok(names.join(","))
}

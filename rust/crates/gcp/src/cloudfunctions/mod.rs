//! The Cloud Run functions of the local project through the Cloud Functions API
//! v2. A deployed function runs in the contained interpreter, for the owner of
//! the project and for the events of Eventarc.
use crate::front::{self, Method, Result, Service, wrong};
use crate::message::{self, Fields, Kind, decode, quoted};
use crate::regional::{Change, PAGING, Regional, is_operation};
use crate::{PROJECT, eventarc, jobs, moment, rest::Checked, retention::History};
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Map, Value, json};
use tenka_sim_core::id::random_hex;
use tenka_sim_rules::gcp::cloudfunctions::{Function, MOST_FUNCTIONS, REGIONS, RUNTIME, valid_id};

#[cfg(feature = "python")]
#[path = "run.rs"]
mod interpreter;
#[cfg(not(feature = "python"))]
#[path = "without.rs"]
mod interpreter;
mod serve;
#[cfg(feature = "python")]
mod source;
mod store;

use interpreter::{check, fetch};
pub use serve::receive;
use store::Record;

/// The API, and where a deployed function is: below it with its URL without
/// https://.
const PREFIX: &str = "/cloudfunctions/v2/";
const SERVED: &str = "/cloudfunctions/";
const MOST_BODY: usize = 64 << 10;

// The API only lists its locations, so there is no method for one of them.
const METHODS: &[Method] = &[
    (
        "GET locations",
        "projects.locations.list",
        "cloudfunctions.locations.list",
        PAGING,
        0,
    ),
    (
        "GET locations/*/operations",
        "projects.locations.operations.list",
        "cloudfunctions.operations.list",
        PAGING,
        0,
    ),
    (
        "GET locations/*/operations/*",
        "projects.locations.operations.get",
        "cloudfunctions.operations.get",
        &[],
        0,
    ),
    (
        "POST locations/*/functions",
        "projects.locations.functions.create",
        "cloudfunctions.functions.create",
        &["functionId"],
        MOST_BODY,
    ),
    (
        "GET locations/*/functions",
        "projects.locations.functions.list",
        "cloudfunctions.functions.list",
        PAGING,
        0,
    ),
    (
        "GET locations/*/functions/*",
        "projects.locations.functions.get",
        "cloudfunctions.functions.get",
        &[],
        0,
    ),
    (
        "PATCH locations/*/functions/*",
        "projects.locations.functions.patch",
        "cloudfunctions.functions.update",
        &["updateMask"],
        MOST_BODY,
    ),
    (
        "DELETE locations/*/functions/*",
        "projects.locations.functions.delete",
        "cloudfunctions.functions.delete",
        &[],
        0,
    ),
    (
        "GET locations/*/runtimes",
        "projects.locations.runtimes.list",
        "iam.permissions.none",
        &[],
        0,
    ),
];

const NO_UPGRADE: &str = "The simulator has no 1st gen functions to upgrade.";
const SERVICE: Service = Service {
    name: "Cloud Functions",
    prefix: PREFIX,
    locations: &REGIONS,
    methods: METHODS,
    unserved: &[
        (
            "POST locations/*/functions:generateUploadUrl",
            "The simulator signs no upload URLs. Put the source into a bucket with the Cloud Storage API.",
        ),
        (
            "POST locations/*/functions/*:generateDownloadUrl",
            "The simulator signs no download URLs. The source is in the bucket from which it was deployed.",
        ),
        (
            "POST locations/*/functions/*:setupFunctionUpgradeConfig",
            NO_UPGRADE,
        ),
        (
            "POST locations/*/functions/*:redirectFunctionUpgradeTraffic",
            NO_UPGRADE,
        ),
        (
            "POST locations/*/functions/*:rollbackFunctionUpgradeTraffic",
            NO_UPGRADE,
        ),
        (
            "POST locations/*/functions/*:commitFunctionUpgrade",
            NO_UPGRADE,
        ),
        (
            "POST locations/*/functions/*:commitFunctionUpgradeAsGen2",
            NO_UPGRADE,
        ),
        (
            "POST locations/*/functions/*:abortFunctionUpgrade",
            NO_UPGRADE,
        ),
        (
            "POST locations/*/functions/*:detachFunction",
            "The simulator has no Cloud Run service to which a function could be detached.",
        ),
    ],
    valid_id: |collection, id| match collection {
        "functions" => valid_id(id),
        "operations" => is_operation(id),
        _ => false,
    },
};
const REGIONAL: Regional = Regional {
    name: "cloudfunctions",
    metadata: "google.cloud.functions.v2.OperationMetadata",
    locations: &REGIONS,
    history: History::CloudFunctions,
};

const SOURCE: Fields = &[
    ("bucket", Kind::Text),
    ("object", Kind::Text),
    ("generation", Kind::Text),
];
const FUNCTION: Fields = &[
    ("name", Kind::Text),
    ("description", Kind::Text),
    (
        "buildConfig",
        Kind::Object(&[
            ("runtime", Kind::Text),
            ("entryPoint", Kind::Text),
            (
                "source",
                Kind::Object(&[("storageSource", Kind::Object(SOURCE))]),
            ),
            (
                "sourceProvenance",
                Kind::Object(&[("resolvedStorageSource", Kind::Object(SOURCE))]),
            ),
        ]),
    ),
    (
        "serviceConfig",
        Kind::Object(&[
            ("timeoutSeconds", Kind::Int64),
            ("availableMemory", Kind::Text),
            ("environmentVariables", Kind::Texts),
            ("maxInstanceCount", Kind::Int64),
            ("maxInstanceRequestConcurrency", Kind::Int64),
            (
                "ingressSettings",
                Kind::Enum(
                    "ingressSettings",
                    &[
                        "INGRESS_SETTINGS_UNSPECIFIED",
                        "ALLOW_ALL",
                        "ALLOW_INTERNAL_ONLY",
                        "ALLOW_INTERNAL_AND_GCLB",
                    ],
                ),
            ),
            ("allTrafficOnLatestRevision", Kind::Flag),
            ("revision", Kind::Text),
            ("uri", Kind::Text),
        ]),
    ),
    (
        "eventTrigger",
        Kind::Object(&[
            ("trigger", Kind::Text),
            ("triggerRegion", Kind::Text),
            ("eventType", Kind::Text),
            (
                "eventFilters",
                Kind::List(&Kind::Object(&[
                    ("attribute", Kind::Text),
                    ("value", Kind::Text),
                    ("operator", Kind::Text),
                ])),
            ),
            (
                "retryPolicy",
                Kind::Enum(
                    "retryPolicy",
                    &[
                        "RETRY_POLICY_UNSPECIFIED",
                        "RETRY_POLICY_DO_NOT_RETRY",
                        "RETRY_POLICY_RETRY",
                    ],
                ),
            ),
        ]),
    ),
    (
        "state",
        Kind::Enum(
            "state",
            &[
                "STATE_UNSPECIFIED",
                "ACTIVE",
                "FAILED",
                "DEPLOYING",
                "DELETING",
                "UNKNOWN",
                "DETACHING",
                "DETACH_FAILED",
            ],
        ),
    ),
    (
        "environment",
        Kind::Enum(
            "environment",
            &["ENVIRONMENT_UNSPECIFIED", "GEN_1", "GEN_2"],
        ),
    ),
    ("labels", Kind::Labels),
    ("createTime", Kind::Text),
    ("updateTime", Kind::Text),
    ("url", Kind::Text),
];
/// What a patch can change.
const CHANGEABLE: &[&str] = &[
    "description",
    "labels",
    "buildConfig",
    "serviceConfig",
    "eventTrigger",
];

pub fn owns(path: &str) -> bool {
    path.starts_with(SERVED)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "project": PROJECT, "locations": REGIONS, "reference": "/_simulator/docs/gcp-functions.html",
        "endpoint": "/_simulator/providers/gcp/cloudfunctions/v2", "methods": SERVICE.ids(),
        "servePath": format!("/_simulator/providers/gcp{SERVED}"), "runtimes": [RUNTIME],
    })))
}

pub fn handle(
    call: &jobs::Call<'_>,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    if !request.uri().path().starts_with(PREFIX) {
        return serve::serve(call, subject, request);
    }
    let now = moment::stamp(call.host.unix_nanos());
    SERVICE.serve(subject, request, |q| match q.key() {
        "POST locations/*/functions" => create(call, q, now),
        "PATCH locations/*/functions/*" => patch(call, q, now),
        _ => jobs::transact(call.db, |tx| stored(tx, call, q)),
    })
}

/// The answers that need the state alone.
fn stored(tx: &Transaction<'_>, call: &jobs::Call<'_>, q: &Checked<'_>) -> Result<Value> {
    if let Some(reply) = REGIONAL.answer(tx, q)? {
        return Ok(reply);
    }
    match q.key() {
        "GET locations/*/functions" => {
            let all = store::list(tx, &q.ids[0])?;
            let all = all
                .into_iter()
                .map(|f| Ok((f.name.clone(), serde_json::to_value(f)?)))
                .collect::<Result<Vec<(String, Value)>>>()?;
            let name = |row: &(String, Value)| row.0.clone();
            front::list(&q.query, "functions", MOST_FUNCTIONS, all, name, |row| {
                row.1.clone()
            })
        }
        "GET locations/*/functions/*" => {
            let r = store::get(tx, &q.ids[0], &q.ids[1])?;
            Ok(serde_json::to_value(r.function)?)
        }
        "DELETE locations/*/functions/*" => {
            let r = store::get(tx, &q.ids[0], &q.ids[1])?;
            store::delete(tx, &r.location, &r.id)?;
            eventarc::unbind(tx, &r.location, &r.id)?;
            let change = Change {
                verb: "delete",
                target: &r.function.name,
                kind: "google.protobuf.Empty",
                response: json!({}),
                more: about("DELETE_FUNCTION"),
            };
            REGIONAL.done(tx, call.host, &r.location, change)
        }
        _ => {
            let date = |year, month, day| json!({"year": year, "month": month, "day": day});
            Ok(json!({"runtimes": [{
                "name": RUNTIME, "displayName": "Python 3.12", "stage": "GA", "environment": "GEN_2",
                "deprecationDate": date(2028, 10, 2), "decommissionDate": date(2029, 4, 2),
            }]}))
        }
    }
}

/// The metadata of an operation that only this service has.
fn about(kind: &str) -> Map<String, Value> {
    [("apiVersion", "v2"), ("operationType", kind)]
        .map(|(name, value)| (name.to_owned(), value.into()))
        .into_iter()
        .collect()
}

/// Records the operation that reports the function as it is now.
fn report(
    tx: &Transaction<'_>,
    call: &jobs::Call<'_>,
    verb: &str,
    kind: &str,
    r: &Record,
) -> Result<Value> {
    let change = Change {
        verb,
        target: &r.function.name,
        kind: "google.cloud.functions.v2.Function",
        response: serde_json::to_value(&r.function)?,
        more: about(kind),
    };
    REGIONAL.done(tx, call.host, &r.location, change)
}

fn given(q: &Checked<'_>) -> Result<Function> {
    let why = "The simulator runs the function in its own interpreter. It has no build, service account, secret, network or tuning settings for it.";
    let members = decode(q.body, "Function", why, FUNCTION)?;
    Ok(serde_json::from_value(Value::Object(members))?)
}

fn members(function: &Function) -> Result<Map<String, Value>> {
    match serde_json::to_value(function)? {
        Value::Object(members) => Ok(members),
        _ => Err("a function is not an object".into()),
    }
}

fn settle(function: &mut Function) -> Result<()> {
    let shown = quoted(&function.build_config.runtime, 64);
    Ok(function.settle(&shown)?)
}

fn create(call: &jobs::Call<'_>, q: &Checked<'_>, now: String) -> Result<Value> {
    let (location, id) = (&q.ids[0], front::parameter(&q.query, "functionId"));
    if !valid_id(id) {
        return Err(wrong(
            "functionId must have 4 to 63 lowercase letters, digits and hyphens. It begins with a letter and does not end with a hyphen.",
        ));
    }
    let given = given(q)?;
    let name = store::name(location, id);
    if !given.name.is_empty() && given.name != name {
        return Err(wrong(
            "The name of the function does not match its parent and functionId.",
        ));
    }
    let url = format!("https://{}/{id}", serve::host(location));
    let mut r = Record {
        function: Function {
            name,
            environment: given.environment.clone(),
            url: url.clone(),
            ..Function::default()
        },
        location: location.clone(),
        id: id.into(),
        code: Vec::new(),
        kind: String::new(),
        entry: String::new(),
        revision: 0,
    };
    r.function.configure(given);
    settle(&mut r.function)?;
    r.function.service_config.uri = url;
    // What needs no interpreter comes first. The insert looks again.
    if jobs::transact(call.db, |tx| store::find(tx, location, id))?.is_some() {
        return Err(store::is_taken(location, id));
    }
    deploy(call, &mut r, true)?;
    r.function.create_time.clone_from(&now);
    r.function.update_time = now;
    jobs::transact(call.db, |tx| {
        bind(tx, call, &mut r)?;
        store::insert(tx, &r)?;
        report(tx, call, "create", "CREATE_FUNCTION", &r)
    })
}

fn patch(call: &jobs::Call<'_>, q: &Checked<'_>, now: String) -> Result<Value> {
    let (location, id) = (&q.ids[0], &q.ids[1]);
    let given = given(q)?;
    let before = jobs::transact(call.db, |tx| store::get(tx, location, id))?;
    let every = CHANGEABLE.join(",");
    let mask = match front::parameter(&q.query, "updateMask") {
        "" => &every,
        mask => mask,
    };
    let merged = message::merge(
        mask,
        CHANGEABLE,
        FUNCTION,
        &members(&before.function)?,
        &members(&given)?,
    )?;
    let mut r = before.clone();
    r.function
        .configure(serde_json::from_value(Value::Object(merged))?);
    settle(&mut r.function)?;
    let (was, trigger) = (
        &before.function.event_trigger,
        &mut r.function.event_trigger,
    );
    if trigger.receives() {
        trigger.trigger.clone_from(&was.trigger);
        if trigger.trigger_region.is_empty() {
            trigger.trigger_region.clone_from(location);
        }
    }
    // The same trigger stays, with the events that wait.
    let (build, events) = (mask.contains("build"), trigger != was);
    if build || events || mask.contains("service") {
        // A source without a generation is the object as it is now.
        deploy(call, &mut r, build)?;
    }
    r.function.update_time = now;
    jobs::transact(call.db, |tx| {
        if events {
            bind(tx, call, &mut r)?;
        }
        store::replace(tx, &r, &before)?;
        report(tx, call, "update", "UPDATE_FUNCTION", &r)
    })
}

/// Makes a revision of r: it reads the source when fresh says so, and lets the
/// interpreter load the function. Nothing is stored yet.
fn deploy(call: &jobs::Call<'_>, r: &mut Record, fresh: bool) -> Result<()> {
    let build = &mut r.function.build_config;
    if fresh {
        (r.code, build.source_provenance.resolved_storage_source) =
            fetch(call, &build.source.storage_source)?;
    }
    r.revision += 1;
    let random = random_hex::<2>(call.host)?;
    r.function.service_config.revision = format!("{}-{:05}-{}", r.id, r.revision, &random[..3]);
    r.entry.clear();
    // What main.py says of the function goes before this.
    r.kind = if r.function.event_trigger.receives() {
        "cloudevent"
    } else {
        "http"
    }
    .into();
    check(call, r)
}

/// Gives the function the trigger that its eventTrigger describes, in place of
/// the one that it had.
fn bind(tx: &Transaction<'_>, call: &jobs::Call<'_>, r: &mut Record) -> Result<()> {
    eventarc::unbind(tx, &r.location, &r.id)?;
    let t = &mut r.function.event_trigger;
    t.trigger.clear();
    if !t.receives() {
        return Ok(());
    }
    if t.trigger_region.is_empty() {
        t.trigger_region.clone_from(&r.location);
    }
    t.trigger = eventarc::bind(
        tx,
        call.host,
        &eventarc::Binding {
            location: &t.trigger_region,
            bucket: t.event_filters.first().map_or("", |f| &f.value),
            kind: &t.event_type,
            at: &r.location,
            function: &r.id,
            once: t.once(),
        },
    )?;
    Ok(())
}

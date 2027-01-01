//! A bounded native subset of the Earth Engine REST API v1. An image asset
//! holds the pixels of a GeoTIFF object of the Cloud Storage, and expressions
//! are really evaluated over those pixels. There is no public catalogue, no
//! reprojection, no image pyramid and no rendering: what would need one is
//! refused.
use crate::front::{Fault, Result, Values, fault, first, parameters, unserved, wrong};
use crate::{OWNER, PROJECT, moment, rest};
use base64::{
    Engine,
    engine::{GeneralPurpose, general_purpose::NO_PAD},
};
use http::{HeaderValue, Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Map, Value as Json, json};
use std::sync::Mutex;
use tenka_sim_core::Host;

mod algorithms;
mod assets;
mod compute;
mod document;
mod expression;
mod geotiff;
mod image;
mod imports;
mod manifest;
mod pattern;
mod pixels;
mod select;
mod value;

const PREFIX: &str = "/earthengine/";
const ENDPOINT: &str = "/_simulator/providers/gcp/earthengine";
const SMALL: usize = 64 << 10;
const EXPRESSION: usize = 256 << 10;

pub fn owns(path: &str) -> bool {
    path.starts_with(PREFIX)
}

pub fn capabilities() -> Json {
    json!({
        "console": true, "project": PROJECT,
        "endpoint": format!("{ENDPOINT}/v1"),
        "reference": "/_simulator/docs/gcp-earth-engine.html",
        "methods": METHODS.iter().map(|method| method.id).collect::<Vec<_>>(),
    })
}

enum Answer {
    Json(Json),
    /// JSON that is already text.
    Written(String),
    /// An array in the NPY format.
    Array(Vec<u8>),
}

/// An authorized request to a served method.
struct Call<'a> {
    state: &'a Mutex<Connection>,
    host: &'a dyn Host,
    request: &'a Request<Vec<u8>>,
    /// The name in the collection of the method.
    path: String,
    query: Values,
    body: &'a [u8],
}

/// A served method, as the discovery document of Google has it. Its path is
/// v1/, the parameter and the suffix.
struct Method {
    id: &'static str,
    verb: &'static str,
    parameter: &'static str,
    /// Of the resource that the parameter names, empty for the project.
    collection: &'static str,
    suffix: &'static str,
    permission: &'static str,
    query: &'static [&'static str],
    /// The most bytes of a body, 0 for none.
    body: usize,
    serve: fn(&Call<'_>) -> Result<Answer>,
}

const fn method(
    id: &'static str,
    (verb, parameter, collection, suffix): (&'static str, &'static str, &'static str, &'static str),
    permission: &'static str,
    query: &'static [&'static str],
    body: usize,
    serve: fn(&Call<'_>) -> Result<Answer>,
) -> Method {
    Method {
        id,
        verb,
        parameter,
        collection,
        suffix,
        permission,
        query,
        body,
        serve,
    }
}

const PAGING: &[&str] = &["pageSize", "pageToken"];
const LISTING: &[&str] = &["pageSize", "pageToken", "view", "filter"];

/// In the order of the match: a custom verb before the plain name.
static METHODS: [Method; 13] = [
    method(
        "projects.assets.create",
        ("POST", "parent", "", "/assets"),
        "earthengine.assets.create",
        &["assetId", "overwrite"],
        SMALL,
        assets::create,
    ),
    method(
        "projects.listAssets",
        ("GET", "parent", "", ":listAssets"),
        "earthengine.assets.list",
        LISTING,
        0,
        assets::list,
    ),
    method(
        "projects.assets.listAssets",
        ("GET", "parent", "assets", ":listAssets"),
        "earthengine.assets.list",
        LISTING,
        0,
        assets::list,
    ),
    method(
        "projects.assets.getPixels",
        ("POST", "name", "assets", ":getPixels"),
        "earthengine.assets.get",
        &[],
        SMALL,
        compute::stored_pixels,
    ),
    method(
        "projects.assets.get",
        ("GET", "name", "assets", ""),
        "earthengine.assets.get",
        &[],
        0,
        assets::get,
    ),
    method(
        "projects.assets.patch",
        ("PATCH", "name", "assets", ""),
        "earthengine.assets.update",
        &[],
        SMALL,
        assets::patch,
    ),
    method(
        "projects.assets.delete",
        ("DELETE", "name", "assets", ""),
        "earthengine.assets.delete",
        &[],
        0,
        assets::delete,
    ),
    method(
        "projects.image.import",
        ("POST", "project", "", "/image:import"),
        "earthengine.imports.create",
        &[],
        SMALL,
        imports::import,
    ),
    method(
        "projects.image.computePixels",
        ("POST", "project", "", "/image:computePixels"),
        "earthengine.computations.create",
        &[],
        EXPRESSION,
        compute::computed_pixels,
    ),
    method(
        "projects.value.compute",
        ("POST", "project", "", "/value:compute"),
        "earthengine.computations.create",
        &[],
        EXPRESSION,
        compute::value,
    ),
    method(
        "projects.algorithms.list",
        ("GET", "parent", "", "/algorithms"),
        "earthengine.computations.create",
        &[],
        0,
        |_| Ok(Answer::Json(algorithms::list())),
    ),
    method(
        "projects.operations.get",
        ("GET", "name", "operations", ""),
        "earthengine.operations.get",
        &[],
        0,
        imports::get,
    ),
    method(
        "projects.operations.list",
        ("GET", "name", "", "/operations"),
        "earthengine.operations.list",
        PAGING,
        0,
        imports::list,
    ),
];

impl Method {
    /// The project and the name of the resource in the collection.
    fn names<'a>(&self, path: &'a str) -> Option<(&'a str, &'a str)> {
        let rest = path
            .strip_prefix("v1/projects/")?
            .strip_suffix(self.suffix)?;
        let (project, name) = if self.collection.is_empty() {
            (rest, "")
        } else {
            let (project, rest) = rest.split_once('/')?;
            let name = rest.strip_prefix(self.collection)?.strip_prefix('/')?;
            (project, name)
        };
        let named = !project.is_empty() && !project.contains('/') && !name.contains('\n');
        named.then_some((project, name))
    }
}

/// The served method of a request, its project and the name of its resource. A
/// path of no served method has a project only below projects/.
fn route<'a>(verb: &str, path: &'a str) -> (Option<&'static Method>, &'a str, &'a str) {
    for method in METHODS.iter().filter(|method| method.verb == verb) {
        if let Some((project, name)) = method.names(path) {
            return (Some(method), project, name);
        }
    }
    let project = path.strip_prefix("v1/projects/").map_or("", |rest| {
        // A custom verb can follow the project.
        let end = rest.find('/').or_else(|| rest.find(':'));
        &rest[..end.unwrap_or(rest.len())]
    });
    (None, project, "")
}

pub fn handle(
    state: &Mutex<Connection>,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let path = request.uri().path();
    let path = path.strip_prefix(PREFIX).unwrap_or(path);
    let path = percent_encoding::percent_decode_str(path).decode_utf8_lossy();
    let (method, project, name) = route(request.method().as_str(), &path);
    let answer = if subject != OWNER.get() || !project.is_empty() && project != PROJECT.get() {
        let denied = method.map_or(String::new(), |method| {
            format!("Permission {} denied on the project: ", method.permission)
        });
        let message = format!("{denied}The local project owner is required.");
        Err(fault(403, "PERMISSION_DENIED", message))
    } else if let Some(method) = method {
        read(method, state, host, name, request).and_then(|call| (method.serve)(&call))
    } else {
        other(request, &path)
    };
    let mut response = match reply(answer) {
        Ok(response) => response,
        Err(Fault::Refused(refusal)) => rest::refused(&refusal),
        Err(Fault::Internal(_)) => rest::error(
            500,
            "INTERNAL",
            "The local Earth Engine operation did not complete.",
        ),
    };
    if let Some(method) = method.filter(|_| response.status() == 403) {
        let permission = HeaderValue::from_static(method.permission);
        response
            .headers_mut()
            .insert("x-simulator-gcp-permission", permission);
    }
    response
}

fn reply(answer: Result<Answer>) -> Result<Response<Vec<u8>>> {
    let mut response = rest::reply(200, &Json::Null);
    *response.body_mut() = match answer? {
        Answer::Json(value) => rest::go_json(&value)?.into_bytes(),
        Answer::Written(text) => text.into_bytes(),
        Answer::Array(bytes) => {
            for (name, value) in [
                ("content-type", "application/octet-stream"),
                ("x-content-type-options", "nosniff"),
            ] {
                response
                    .headers_mut()
                    .insert(name, HeaderValue::from_static(value));
            }
            bytes
        }
    };
    Ok(response)
}

/// A request to no served method of the API.
fn other(request: &Request<Vec<u8>>, path: &str) -> Result<Answer> {
    const RENDERINGS: [&str; 7] = [
        "maps",
        "thumbnails",
        "filmstripThumbnails",
        "videoThumbnails",
        "featureView",
        "featureViews",
        "tables",
    ];
    if request.method() == http::Method::GET && path == "$discovery/rest" {
        return Ok(Answer::Json(discovery(request)));
    }
    if path.ends_with(":export") {
        return Err(unserved(
            "The simulator does not export. image:computePixels returns pixels and value:compute a value.",
        ));
    }
    let mut parts = path.split('/').skip(1);
    if parts.any(|part| RENDERINGS.contains(&part.split(':').next().unwrap_or_default())) {
        return Err(unserved(
            "The simulator renders no maps, tiles, thumbnails, videos or tables. image:computePixels returns the values of pixels.",
        ));
    }
    Err(unserved(
        "The simulator does not serve this Earth Engine method.",
    ))
}

/// Checks the query and the body of a call.
fn read<'a>(
    method: &Method,
    state: &'a Mutex<Connection>,
    host: &'a dyn Host,
    path: &str,
    request: &'a Request<Vec<u8>>,
) -> Result<Call<'a>> {
    let query = parameters(request.uri().query().unwrap_or_default())
        .ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, given) in &query {
        let common = name == "prettyPrint" || name == "alt" && given[0] == "json";
        if given.len() != 1 || !common && !method.query.contains(&name.as_str()) {
            return Err(wrong(format!(
                "Query parameter {} is repeated or not supported by this method of the simulator.",
                document::quote(name)
            )));
        }
    }
    let body = request.body();
    if body.len() > method.body {
        return Err(wrong(format!(
            "The request body is larger than {} bytes or could not be read.",
            method.body
        )));
    }
    if method.body > 0 && !rest::is_json(request.headers()) {
        return Err(wrong("The request body must be application/json."));
    }
    Ok(Call {
        state,
        host,
        request,
        path: path.into(),
        query,
        body,
    })
}

/// Go reads a token that has bits behind its last byte.
const TOKEN: GeneralPurpose = GeneralPurpose::new(
    &base64::alphabet::URL_SAFE,
    NO_PAD.with_decode_allow_trailing_bits(true),
);

fn page_token(list: &str, last: &str) -> String {
    TOKEN.encode(format!("{list}\n{last}"))
}

impl Call<'_> {
    fn now(&self) -> String {
        // Always six decimals.
        format!("{}Z", &moment::sortable(self.host.unix_nanos())[..26])
    }

    fn transact<T>(&self, work: impl FnOnce(&Transaction<'_>) -> Result<T>) -> Result<T> {
        let mut state = self.state.lock().map_err(|_| "the state is broken")?;
        let tx = state.transaction()?;
        let out = work(&tx)?;
        tx.commit()?;
        Ok(out)
    }

    /// The size of a page and what the page before it ended with, which is
    /// empty for the first page. A token belongs to its list. The reader is the
    /// owner, so a changed token shows nothing new.
    fn page(&self, list: &str, most: usize) -> Result<(usize, String)> {
        let mut size = most;
        let text = first(&self.query, "pageSize");
        if !text.is_empty() {
            let n = text.parse::<i64>().ok().filter(|n| *n >= 0);
            let n =
                n.ok_or_else(|| wrong("pageSize must be a whole number that is not negative."))?;
            if n > 0 {
                size = most.min(n as usize);
            }
        }
        let token = first(&self.query, "pageToken").replace(['\r', '\n'], "");
        if first(&self.query, "pageToken").is_empty() {
            return Ok((size, String::new()));
        }
        let raw = TOKEN.decode(token).unwrap_or_default();
        let last = raw
            .strip_prefix(format!("{list}\n").as_bytes())
            .filter(|last| !last.is_empty())
            .ok_or_else(|| wrong("The page token is not one of this list."))?;
        Ok((size, String::from_utf8_lossy(last).into_owned()))
    }
}

/// The object at key of parent, which is added if there is none.
fn child<'a>(parent: &'a mut Map<String, Json>, key: &str) -> &'a mut Map<String, Json> {
    let value = parent.entry(key).or_insert_with(|| json!({}));
    value.as_object_mut().expect("only objects are added")
}

/// The served methods in the form of a Google discovery document. The official
/// Python client reads it before its first call. A client sends and gets plain
/// JSON objects; only the token of a next page is declared, because the client
/// makes the calls for more pages from it.
fn discovery(request: &Request<Vec<u8>>) -> Json {
    let host = request.headers().get("host");
    let host = host.and_then(|host| host.to_str().ok()).unwrap_or_default();
    let mut resources = Map::new();
    for method in &METHODS {
        let pattern = match method.collection {
            "" => "^projects/[^/]+$".into(),
            collection => format!("^projects/[^/]+/{collection}/.*$"),
        };
        let mut parameters = json!({
            method.parameter: {
                "type": "string", "location": "path", "required": true, "pattern": pattern,
            },
        });
        for name in method.query {
            parameters[*name] = json!({"type": "string", "location": "query"});
        }
        let page = method.query.contains(&"pageToken");
        let mut description = json!({
            "id": format!("earthengine.{}", method.id), "httpMethod": method.verb,
            "path": format!("v1/{{+{}}}{}", method.parameter, method.suffix),
            "parameters": parameters, "parameterOrder": [method.parameter],
            "response": {"$ref": if page { "Page" } else { "Message" }},
        });
        if method.body > 0 {
            description["request"] = json!({"$ref": "Message"});
        }
        let mut steps: Vec<&str> = method.id.split('.').collect();
        let name = steps.pop().unwrap_or_default();
        let mut at = &mut resources;
        for (i, step) in steps.into_iter().enumerate() {
            if i > 0 {
                at = child(at, "resources");
            }
            at = child(at, step);
        }
        child(at, "methods").insert(name.into(), description);
    }
    json!({
        "kind": "discovery#restDescription", "discoveryVersion": "v1", "id": "earthengine:v1",
        "name": "earthengine", "version": "v1", "protocol": "rest",
        "title": "Earth Engine methods of the simulator",
        "description": "Written by the simulator from the methods that it serves. It is not the document of Google.",
        "rootUrl": format!("http://{host}/"),
        "servicePath": format!("{}/", ENDPOINT.trim_start_matches('/')),
        "batchPath": "batch",
        "parameters": {
            "alt": {"type": "string", "location": "query", "enum": ["json"], "default": "json"},
            "prettyPrint": {"type": "boolean", "location": "query"},
        },
        "schemas": {
            "Message": {"id": "Message", "type": "object", "additionalProperties": {"type": "any"}},
            "Page": {
                "id": "Page", "type": "object",
                "properties": {"nextPageToken": {"type": "string"}},
                "additionalProperties": {"type": "any"},
            },
        },
        "resources": resources,
    })
}

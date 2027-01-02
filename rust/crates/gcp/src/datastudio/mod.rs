//! Search and reversible trash for preconfigured synthetic Data Studio assets.
use crate::front::{Fault, Result, Values, fault, first, one, parameters, plain, wrong};
use crate::rest::go_json;
use crate::{OWNER, PROJECT};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::datastudio::{self as rules, Asset, Order, Role, Sharing};

#[derive(Deserialize)]
struct Stored {
    #[serde(flatten)]
    asset: Asset,
    #[serde(default)]
    sharing: Sharing,
}
const PREFIX: &str = "/datastudio/v1/";
const MAX_BODY: usize = 64 << 10;
/// Only reversible asset metadata methods.
const METHODS: [&str; 3] = ["assets.search", "assets.delete", "assets.undelete"];
pub fn owns(path: &str) -> bool {
    path.starts_with("/datastudio/")
}

/// The existing project fixture must name a user.
fn user(db: &Connection) -> rusqlite::Result<Option<String>> {
    db.query_row(
        "SELECT email FROM gcp_datastudio_users WHERE project=?",
        [PROJECT.get()],
        |r| r.get(0),
    )
    .optional()
}

pub fn capabilities(db: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(user(db)?.map(|_| {
        json!({
            "console": false, "endpoint": "/_simulator/providers/gcp/datastudio/v1",
            "methods": METHODS,
            "bounds": ["Only existing synthetic assets are available. No report is rendered and no data source is connected."],
        })
    }))
}

fn denied(message: &str) -> Fault {
    fault(403, "PERMISSION_DENIED", message)
}
pub fn handle(
    db: &mut Connection,
    _host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    plain(
        serve(db, subject, request),
        "The local operation could not be completed.",
    )
}

/// The method and the asset that a request names.
fn route<'a>(method: &str, path: &'a str) -> Option<(&'static str, &'a str)> {
    let path = path.strip_prefix(PREFIX)?;
    if (method, path) == ("GET", "assets:search") {
        return Some(("assets.search", ""));
    }
    let rest = path.strip_prefix("assets/")?;
    let (name, action) = rest.split_at(rest.find(['/', ':']).unwrap_or(rest.len()));
    let method = match (method, action) {
        ("DELETE", "") => "assets.delete",
        ("POST", ":undelete") => "assets.undelete",
        _ => return None,
    };
    rules::is_name(name).then_some((method, name))
}

/// Refuses every query parameter that the method does not define.
fn options(raw: &str, method: &str) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, given) in &values {
        let defined = method == "assets.search"
            && matches!(
                name.as_str(),
                "assetTypes"
                    | "title"
                    | "includeTrashed"
                    | "owner"
                    | "orderBy"
                    | "pageSize"
                    | "pageToken"
            );
        if name == "prettyPrint" || name == "alt" && *given == ["json"] {
            continue;
        }
        if !defined {
            let name: String = name.chars().take(100).collect();
            return Err(wrong(format!(
                "Unsupported query parameter or value: {name}."
            )));
        }
        if given.len() != 1 {
            return Err(wrong(format!("Give {name} exactly once.")));
        }
    }
    Ok(values)
}

fn serve(db: &mut Connection, subject: &str, request: &Request<Vec<u8>>) -> Result<Value> {
    if subject != OWNER {
        return Err(denied(
            "Only the owner of the configured project has access.",
        ));
    }
    let (method, name) = route(request.method().as_str(), request.uri().path())
        .ok_or_else(|| crate::front::unserved("This Data Studio method is not supported."))?;
    let tx = db.transaction()?;
    let user = user(&tx)?.ok_or_else(|| {
        denied("The Data Studio API is only for users of a Google Workspace or Cloud Identity organization. No synthetic user has been configured.")
    })?;
    let query = options(request.uri().query().unwrap_or_default(), method)?;
    let body = request.body().as_slice();
    if body.len() > MAX_BODY {
        return Err(wrong(format!(
            "The request body is larger than {MAX_BODY} bytes or unreadable."
        )));
    }
    let reply = match method {
        "assets.search" => {
            nothing(body)?;
            search(&tx, &user, &query)?
        }
        "assets.delete" | "assets.undelete" => act(&tx, &user, method, name, body)?,
        _ => {
            return Err(crate::front::unserved(
                "This Data Studio method is not supported.",
            ));
        }
    };
    tx.commit()?;
    Ok(reply)
}
fn nothing(body: &[u8]) -> Result<()> {
    if matches!(String::from_utf8_lossy(body).trim(), "" | "{}") {
        return Ok(());
    }
    Err(wrong("This method takes no request body."))
}

fn act(tx: &Transaction<'_>, user: &str, method: &str, name: &str, body: &[u8]) -> Result<Value> {
    let document: Vec<u8> = tx
        .query_row(
            "SELECT document FROM gcp_datastudio_assets WHERE project=? AND name=? AND document IS NOT NULL",
            [PROJECT.get(), name],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(rules::missing)?;
    let stored: Stored = serde_json::from_slice(&document)?;
    let held = rules::role_of(&stored.asset, &stored.sharing, user, true);

    rules::allow(held, Role::Editor)?;
    nothing(body)?;
    let trashed = method == "assets.delete";
    // Keep the private sharing record, revision and unknown fields intact.
    let mut raw: Value = serde_json::from_slice(&document)?;
    raw["trashed"] = json!(trashed);
    one(tx.execute(
        "UPDATE gcp_datastudio_assets SET document=? WHERE project=? AND name=? AND document IS NOT NULL",
        params![go_json(&raw)?.into_bytes(), PROJECT, name],
    )?)?;
    let mut asset = stored.asset;
    asset.trashed = trashed;
    Ok(serde_json::to_value(asset)?)
}

/// The asset next to a page, and the search that the page belongs to.
#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
struct Cursor {
    #[serde(rename = "s")]
    search: String,
    #[serde(rename = "k")]
    key: String,
    #[serde(rename = "n")]
    name: String,
    #[serde(rename = "b", skip_serializing_if = "std::ops::Not::not")]
    is_before: bool,
}

fn search(tx: &Transaction<'_>, user: &str, query: &Values) -> Result<Value> {
    let kind = first(query, "assetTypes");
    if !matches!(kind, "REPORT" | "DATA_SOURCE") {
        return Err(wrong(
            "assetTypes is required and must be REPORT or DATA_SOURCE.",
        ));
    }
    let order = Order::of(first(query, "orderBy")).ok_or_else(|| {
        wrong("orderBy must be title, last_viewed_by_me, create_time, last_accessed_time or id.")
    })?;
    let trashed = match first(query, "includeTrashed") {
        "true" => true,
        "" | "false" => false,
        _ => return Err(wrong("includeTrashed must be true or false.")),
    };
    let size = match first(query, "pageSize") {
        "" => 0,
        text => text
            .parse::<i64>()
            .ok()
            .and_then(|n| usize::try_from(n).ok())
            .ok_or_else(|| wrong("pageSize must be a number that is not negative."))?,
    };
    let size = match size {
        1..=rules::MAX_PAGE => size,
        _ => rules::MAX_PAGE,
    };
    let text = first(query, "title");
    let words = rules::words(text, user)?;
    let owner = tenka_sim_rules::policy::lower(first(query, "owner"));
    let documents: Vec<Vec<u8>> = tx
        .prepare(
            "SELECT document FROM gcp_datastudio_assets WHERE project=? AND document IS NOT NULL",
        )?
        .query_map([PROJECT.get()], |r| r.get(0))?
        .collect::<rusqlite::Result<_>>()?;
    let mut found = Vec::new();
    for document in documents {
        let Stored { asset, sharing, .. } = serde_json::from_slice(&document)?;
        if asset.asset_type == kind
            && asset.trashed == trashed
            && (owner.is_empty() || asset.owner == owner)
            && rules::role_of(&asset, &sharing, user, false) != Role::None
            && rules::matches(&asset, &words)
        {
            found.push(asset);
        }
    }
    found.sort_by(|a, b| (order.key(a), &a.name).cmp(&(order.key(b), &b.name)));

    let trash = if trashed { "true" } else { "false" };
    let parts = [user, kind, text, trash, &owner, first(query, "orderBy")];
    let search = Sha256::digest(parts.join("\0"))[..8]
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect::<String>();
    let token = |at: usize, is_before| -> Result<Value> {
        let cursor = Cursor {
            search: search.clone(),
            key: order.key(&found[at]).into(),
            name: found[at].name.clone(),
            is_before,
        };
        Ok(URL_SAFE_NO_PAD.encode(go_json(&cursor)?).into())
    };
    let (mut position, mut is_before) = (0, false);
    let given = first(query, "pageToken");
    if !given.is_empty() {
        let cursor = URL_SAFE_NO_PAD
            .decode(given)
            .ok()
            .and_then(|raw| serde_json::from_slice::<Cursor>(&raw).ok())
            .filter(|cursor| cursor.search == search)
            .ok_or_else(|| wrong("The page token belongs to another search."))?;
        let at = (cursor.key.as_str(), &cursor.name);
        position = found.partition_point(|a| (order.key(a), &a.name) < at);
        is_before = cursor.is_before;
    }
    let page = rules::page(found.len(), size, position, is_before);
    let mut reply = json!({"assets": &found[page.clone()]});
    if page.end < found.len() {
        reply["nextPageToken"] = token(page.end, false)?;
    }
    if page.start > 0 && !page.is_empty() {
        reply["previousPageToken"] = token(page.start, true)?;
    }
    Ok(reply)
}

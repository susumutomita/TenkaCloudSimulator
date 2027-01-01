//! The Data Studio API v1 over synthetic assets. The API has no method that
//! creates an asset, so assets come only from a file of the operator. Google
//! publishes no discovery document of it; the contract is its reference:
//! https://developers.google.com/data-studio/integrate/api/reference
use crate::front::{Fault, Result, Values, fault, first, missing, one, parameters, plain, wrong};
use crate::message::quoted;
use crate::rest::go_json;
use crate::{OWNER, PROJECT};
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tenka_sim_core::{Host, id::random_hex};
use tenka_sim_rules::gcp::datastudio::{
    self as rules, MAX_MEMBERS, Order, Role, Roles, Sharing, Unshared,
};
use tenka_sim_wire::{
    google_azure_json::{Protocol, Shape},
    local::valid_unicode_escapes,
};

mod assets;
use assets::Stored;
pub use assets::{AssetsFile, bind};

const PREFIX: &str = "/datastudio/v1/";
const MAX_BODY: usize = 64 << 10;
/// All methods of the reference.
const METHODS: [&str; 8] = [
    "assets.search",
    "assets.delete",
    "assets.undelete",
    "assets.purge",
    "permissions.get",
    "permissions.patch",
    "permissions.addMembers",
    "permissions.revokeAllPermissions",
];

pub fn owns(path: &str) -> bool {
    path.starts_with("/datastudio/")
}

/// The user that a file has named. Without one every method is denied.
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
            "reference": "/_simulator/docs/gcp-data-studio.html", "methods": METHODS,
            "bounds": [
                "Assets are synthetic and come only from the file of --data-studio-assets-file, because the API has no method that creates one. A file has at most 1 MiB and 1000 assets, and an asset at most 100 members besides its owner. A search takes at most 50 words.",
                "No report is rendered and no data source is connected. The simulator does not change the times of an asset.",
                "The owner of the configured project calls the API as the user that the file names. Members of groups are unknown, so a group gives that user no access.",
            ],
        })
    }))
}

fn denied(message: &str) -> Fault {
    fault(403, "PERMISSION_DENIED", message)
}

/// The refusal of a sharing, in a request and in the file.
fn described(reason: &Unshared) -> String {
    let named = |member: &str| quoted(member, 100);
    match reason {
        Unshared::Owner => "The OWNER role cannot be updated.".into(),
        Unshared::TooMany => {
            format!("An asset takes at most {MAX_MEMBERS} members besides its owner.")
        }
        Unshared::Role => "The role must be VIEWER, EDITOR, LINK_VIEWER or LINK_EDITOR. The OWNER role cannot be updated.".into(),
        Unshared::BothLinks => "An asset has a LINK_VIEWER or a LINK_EDITOR role, not both.".into(),
        Unshared::LinkMember { member, role } => {
            format!("Member {} of role {role} must be allUsers or domain:.", named(member))
        }
        Unshared::Member(member) => format!(
            "Member {} must be user:, group: or serviceAccount: with an email address, or domain:.",
            named(member)
        ),
        Unshared::Taken(member) => format!("Member {} already has another role.", named(member)),
    }
}
impl From<Unshared> for Fault {
    fn from(reason: Unshared) -> Self {
        wrong(described(&reason))
    }
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    plain(
        serve(db, host, subject, request),
        "The local operation could not be completed.",
    )
}

/// The method and the asset that a request names.
fn route<'a>(method: &str, path: &'a str) -> Option<(&'static str, &'a str)> {
    let path = path.strip_prefix(PREFIX)?;
    match (method, path) {
        ("GET", "assets:search") => return Some(("assets.search", "")),
        ("POST", "assets:purge") => return Some(("assets.purge", "")),
        _ => {}
    }
    let rest = path.strip_prefix("assets/")?;
    let (name, action) = rest.split_at(rest.find(['/', ':']).unwrap_or(rest.len()));
    let method = match (method, action) {
        ("DELETE", "") => "assets.delete",
        ("POST", ":undelete") => "assets.undelete",
        ("GET", "/permissions") => "permissions.get",
        ("PATCH", "/permissions") => "permissions.patch",
        ("POST", "/permissions:addMembers") => "permissions.addMembers",
        ("POST", "/permissions:revokeAllPermissions") => "permissions.revokeAllPermissions",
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

fn serve(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Result<Value> {
    if subject != OWNER {
        return Err(denied(
            "Only the owner of the configured project has access.",
        ));
    }
    let (method, name) = route(request.method().as_str(), request.uri().path()).ok_or_else(|| {
        missing("The Data Studio API v1 has no such method. Assets are created in Data Studio itself, not with the API.")
    })?;
    let tx = db.transaction()?;
    let user = user(&tx)?.ok_or_else(|| {
        denied("The Data Studio API is only for users of a Google Workspace or Cloud Identity organization. The operator names a user and synthetic assets with --data-studio-assets-file.")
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
        "assets.purge" => purge(&tx, host, &user, body)?,
        _ => act(&tx, &user, method, name, body)?,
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

type Fields = [(&'static str, Shape<'static>)];
const TEXTS: Shape<'static> = Shape::List(&Shape::Text);
const ROLES: Shape<'static> = Shape::Map(&Shape::Object(&[("members", TEXTS)]));

fn decoded(data: &[u8], fields: &Fields) -> std::result::Result<Value, String> {
    Protocol::Google.object(data, "", fields)
}

fn decode(body: &[u8], fields: &Fields) -> Result<Value> {
    let refused =
        || wrong("The request body must be one JSON object with the documented members only.");
    if std::str::from_utf8(body).is_err() || !valid_unicode_escapes(body) {
        return Err(refused());
    }
    decoded(body, fields).map_err(|_| refused())
}

/// The text of a member, empty when it is null or not given.
fn string(from: &Value, member: &str) -> String {
    from[member].as_str().unwrap_or_default().into()
}

fn strings(from: &Value) -> Vec<String> {
    let text = |item: &Value| item.as_str().unwrap_or_default().into();
    from.as_array().into_iter().flatten().map(text).collect()
}

fn members_of(roles: &Value) -> Roles {
    let members = |(name, set): (&String, &Value)| (name.clone(), strings(&set["members"]));
    roles
        .as_object()
        .into_iter()
        .flatten()
        .map(members)
        .collect()
}

fn save(stored: &Stored) -> serde_json::Result<Vec<u8>> {
    Ok(go_json(stored)?.into_bytes())
}

/// Stores the document of an asset, or none once it is purged. A purged asset
/// keeps its name, so that a start with the same file does not bring it back.
fn write(tx: &Transaction<'_>, name: &str, document: Option<Vec<u8>>) -> Result<()> {
    one(tx.execute(
        "UPDATE gcp_datastudio_assets SET document=? WHERE project=? AND name=? AND document IS NOT NULL",
        params![document, PROJECT, name],
    )?)
}

/// An asset that the user may handle with the role that a method needs.
fn reach(tx: &Transaction<'_>, user: &str, name: &str, needed: Role) -> Result<Stored> {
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
    rules::allow(held, needed)?;
    Ok(stored)
}

impl Stored {
    fn etag(&self) -> String {
        let text = format!("{}/{}", self.asset.name, self.revision);
        STANDARD.encode(&Sha256::digest(text)[..8])
    }
    fn permissions(&self) -> Value {
        let roles: serde_json::Map<String, Value> = self
            .sharing
            .roles(&self.asset.owner)
            .into_iter()
            .map(|(name, members)| (name, json!({"members": members})))
            .collect();
        json!({"permissions": roles, "etag": self.etag()})
    }
}

/// A method on one asset. An editor may move an asset to the trash, restore it
/// and share it; only the owner may delete it for good:
/// https://docs.cloud.google.com/data-studio/roles-and-permissions
fn act(tx: &Transaction<'_>, user: &str, method: &str, name: &str, body: &[u8]) -> Result<Value> {
    let mut stored = reach(tx, user, name, Role::Editor)?;
    match method {
        "permissions.get" => {
            nothing(body)?;
            return Ok(stored.permissions());
        }
        "assets.delete" | "assets.undelete" => {
            nothing(body)?;
            stored.asset.trashed = method == "assets.delete";
        }
        "permissions.patch" => replace(&mut stored, body)?,
        "permissions.addMembers" => {
            let given = decode(body, &[("role", Shape::Text), ("members", TEXTS)])?;
            let members = strings(&given["members"]);
            if members.is_empty() {
                return Err(wrong("Give the members to add."));
            }
            let role = string(&given, "role");
            stored.sharing.add(&stored.asset.owner, &role, &members)?;
        }
        _ => {
            let given = decode(body, &[("members", TEXTS)])?;
            stored.sharing.revoke(&strings(&given["members"]), user);
        }
    }
    let shares = method.starts_with("permissions.");
    if shares {
        stored.revision += 1;
    }
    write(tx, name, Some(save(&stored)?))?;
    if shares {
        return Ok(stored.permissions());
    }
    Ok(serde_json::to_value(stored.asset)?)
}

/// Replaces the roles of an asset, except its owner.
fn replace(stored: &mut Stored, body: &[u8]) -> Result<()> {
    let given = decode(
        body,
        &[(
            "permissions",
            Shape::Object(&[("permissions", ROLES), ("etag", Shape::Text)]),
        )],
    )?;
    let given = &given["permissions"];
    if !given["permissions"].is_object() {
        return Err(wrong("Give the updated Permissions object in permissions."));
    }
    let etag = string(given, "etag");
    if !etag.is_empty() && etag != stored.etag() {
        return Err(fault(
            409,
            "ABORTED",
            "The permissions have changed since this etag was read.",
        ));
    }
    stored.sharing = Sharing::new(&stored.asset.owner, &members_of(&given["permissions"]))?;
    Ok(())
}

fn purge(tx: &Transaction<'_>, host: &dyn Host, user: &str, body: &[u8]) -> Result<Value> {
    const TYPES: &str = "type.googleapis.com/google.analytics.datastudio.v1.PurgeAssets";
    let given = decode(body, &[("filter", Shape::Text), ("force", Shape::Boolean)])?;
    let filter = string(&given, "filter");
    let name = rules::purged(&filter).ok_or_else(|| {
        wrong("The filter must name one asset, as name = \"assets/{assetName}\".")
    })?;
    reach(tx, user, name, Role::Owner)?;
    let mut response = json!({"@type": format!("{TYPES}Response"), "purgeCount": 1});
    if given["force"] == true {
        write(tx, name, None)?;
    } else {
        response["purgeSample"] = json!([format!("assets/{name}")]);
    }
    Ok(json!({
        "name": format!("operations/{}", random_hex::<8>(host)?),
        "metadata": {"@type": format!("{TYPES}Metadata")}, "done": true, "response": response,
    }))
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

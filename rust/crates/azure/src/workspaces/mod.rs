//! Read the configured owner's persisted Log Analytics workspace metadata only.
use crate::OWNER;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use regex::Regex;
use rusqlite::{Connection, OptionalExtension, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::sync::LazyLock;
use tenka_sim_core::Host;
use tenka_sim_rules::{
    azure::{self, ENV, SUBSCRIPTION},
    policy::lower,
};

const KIND: &str = "microsoft.operationalinsights/workspaces";
const VERSION: &str = "2025-07-01";
const GET: &str = "Microsoft.OperationalInsights/Workspaces_Get";
const GROUP: &str = "Microsoft.OperationalInsights/Workspaces_ListByResourceGroup";
const ALL: &str = "Microsoft.OperationalInsights/Workspaces_List";
const PAGE: usize = 100;
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
#[derive(Debug)]
struct Error(u16, &'static str, String);
type Result<T> = std::result::Result<T, Error>;
fn internal() -> Error {
    Error(
        500,
        "InternalServerError",
        "Simulator ARM state operation failed.".into(),
    )
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
fn unsupported() -> Error {
    Error(
        501,
        "NotImplemented",
        "Only workspace metadata reads are supported.".into(),
    )
}
fn invalid() -> Error {
    Error(
        400,
        "InvalidQueryParameterValue",
        "Invalid workspace query.".into(),
    )
}

pub fn describe(catalog: &mut Value) {
    let provider = json!({
        "namespace":"Microsoft.OperationalInsights", "title":"Log Analytics",
        "apiVersion":VERSION, "operations":3,
        "types":[{"type":"Microsoft.OperationalInsights/workspaces","title":"Log Analytics workspaces"}]
    });
    crate::append_provider(catalog, provider, &[GET, GROUP, ALL]);
}

pub struct Route<'a> {
    subscription: &'a str,
    group: Option<&'a str>,
    name: Option<&'a str>,
    extra: bool,
}

// Leave other ARM providers and resource group requests to their own handlers.
pub fn route(path: &str) -> Option<Route<'_>> {
    let mut parts = path.trim_matches('/').split('/');
    if !parts.next()?.eq_ignore_ascii_case("subscriptions") {
        return None;
    }
    let subscription = parts.next()?;
    let first = parts.next()?;
    let (group, providers) = if first.eq_ignore_ascii_case("resourceGroups") {
        (Some(parts.next()?), parts.next()?)
    } else {
        (None, first)
    };
    if !providers.eq_ignore_ascii_case("providers")
        || !parts
            .next()?
            .eq_ignore_ascii_case("Microsoft.OperationalInsights")
        || !parts.next()?.eq_ignore_ascii_case("workspaces")
    {
        return None;
    }
    Some(Route {
        subscription,
        group,
        name: parts.next(),
        extra: parts.next().is_some(),
    })
}

#[derive(Serialize, Deserialize)]
struct Cursor {
    s: String,
    t: String,
    a: i64,
}
fn page_start(raw: &str, scope: &str) -> Result<i64> {
    if raw.is_empty() {
        return Ok(0);
    }
    URL_SAFE_NO_PAD
        .decode(raw)
        .ok()
        .and_then(|bytes| serde_json::from_slice::<Cursor>(&bytes).ok())
        .filter(|cursor| cursor.s == scope && cursor.t == KIND)
        .map(|cursor| cursor.a)
        .ok_or_else(|| {
            Error(
                400,
                "InvalidSkipToken",
                "The $skiptoken is invalid for this list operation.".into(),
            )
        })
}

fn document(raw: String) -> Result<Value> {
    let doc: Value = serde_json::from_str(&raw).map_err(|_| internal())?;
    if !doc["type"]
        .as_str()
        .is_some_and(|ty| ty.eq_ignore_ascii_case(KIND))
    {
        return Err(internal());
    }
    Ok(doc)
}

fn list(db: &Connection, req: &Input, parent: Option<&str>, token: &str) -> Result<Value> {
    let scope = match parent {
        Some(key) => format!("parent:{key}"),
        None => format!("subscription:{SUBSCRIPTION}"),
    };
    let after = page_start(token, &scope)?;
    let mut stmt = db.prepare(
        "SELECT document,seq FROM azure_arm_resources
         WHERE subscription=?1 AND type=?2 AND (?3 IS NULL OR parent=?3) AND seq>?4
         ORDER BY seq LIMIT ?5",
    )?;
    let mut rows = stmt.query(params![
        SUBSCRIPTION,
        KIND,
        parent,
        after,
        (PAGE + 1) as i64
    ])?;
    let mut items = Vec::new();
    let mut result = json!({});
    let mut last = after;
    while let Some(row) = rows.next()? {
        if items.len() == PAGE {
            let host = req
                .headers()
                .get("host")
                .and_then(|v| v.to_str().ok())
                .and_then(|v| v.parse::<http::uri::Authority>().ok())
                .filter(|v| {
                    !v.as_str().contains('@')
                        && matches!(v.host(), "127.0.0.1" | "localhost" | "[::1]")
                })
                .ok_or_else(invalid)?;
            // Dispatch sets the scheme from the listener. Plain HTTP origin-form
            // requests have no scheme. Keep the validated local authority above.
            let scheme = match req.uri().scheme_str() {
                Some("https") => "https",
                Some("http") | None => "http",
                _ => return Err(invalid()),
            };
            let cursor = Cursor {
                s: scope,
                t: KIND.into(),
                a: last,
            };
            let encoded =
                URL_SAFE_NO_PAD.encode(serde_json::to_vec(&cursor).map_err(|_| internal())?);
            let path = req.uri().path().trim_matches('/');
            result["nextLink"] = json!(format!(
                "{scheme}://{host}/_simulator/providers/azure-arm/{path}?%24skiptoken={encoded}&api-version={VERSION}"
            ));
            break;
        }
        items.push(document(row.get(0)?)?);
        last = row.get(1)?;
    }
    result["value"] = Value::Array(items);
    Ok(result)
}

fn decode(raw: &str, pattern: &Regex) -> Result<String> {
    let value = percent_encoding::percent_decode_str(raw)
        .decode_utf8()
        .map_err(|_| invalid())?;
    if !pattern.is_match(&value) {
        return Err(Error(
            400,
            "InvalidRequestUri",
            "Invalid ARM resource name.".into(),
        ));
    }
    Ok(value.into_owned())
}

impl Route<'_> {
    fn operation(&self) -> Option<&'static str> {
        match (self.group, self.name, self.extra) {
            (None, None, false) => Some(ALL),
            (Some(_), None, false) => Some(GROUP),
            (Some(_), Some(_), false) => Some(GET),
            _ => None,
        }
    }

    fn read(&self, db: Option<&mut Connection>, actor: &str, req: &Input) -> Result<Value> {
        let mut version = None;
        let mut token = None;
        for (key, value) in form_urlencoded::parse(req.uri().query().unwrap_or_default().as_bytes())
        {
            match key.as_ref() {
                "api-version" if version.is_none() => version = Some(value),
                k if k.eq_ignore_ascii_case("$skiptoken")
                    && self.name.is_none()
                    && token.is_none() =>
                {
                    token = Some(value)
                }
                _ => return Err(invalid()),
            }
        }
        match version.as_deref() {
            Some(VERSION) => (),
            None | Some("") => {
                return Err(Error(
                    400,
                    "MissingApiVersionParameter",
                    "The api-version query parameter (?api-version=) is required for all requests."
                        .into(),
                ));
            }
            _ => {
                return Err(Error(
                    400,
                    "InvalidApiVersionParameter",
                    format!(
                        "The supported version for Microsoft.OperationalInsights is '{VERSION}'."
                    ),
                ));
            }
        }
        let db = db.filter(|_|actor == OWNER && self.subscription == SUBSCRIPTION)
            .ok_or_else(|| {
                let scope = req.uri().path().trim_matches('/');
                let msg = format!(
                    "The client '{actor}' does not have authorization to perform action \
                     'Microsoft.OperationalInsights/workspaces/read' over scope '/{scope}' or the scope is invalid."
                );
                Error(403, "AuthorizationFailed", msg)
            })?;
        if req.body().len() > 256 << 10 {
            return Err(Error(
                413,
                "RequestEntityTooLarge",
                "Requests are limited to 256 KiB by the simulator.".into(),
            ));
        }
        if !req.body().trim_ascii().is_empty() {
            return Err(Error(
                400,
                "InvalidRequestContent",
                "This operation does not accept a request body.".into(),
            ));
        }
        let tx = db.transaction()?;
        let (sub, tenant, owner): (String, String, String) = tx.query_row(
            "SELECT subscription,tenant,owner FROM azure_arm_scopes WHERE environment=?",
            [ENV],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )?;
        azure::arm(&sub, &tenant, &owner, &OWNER).map_err(|_| internal())?;
        let cursor = token.as_deref().unwrap_or_default();
        let Some(group) = self.group else {
            return list(&tx, req, None, cursor);
        };
        static GROUP_NAME: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^[-\p{L}\p{Mn}\p{Nd}\p{Pc}._()]{0,89}[-\p{L}\p{Mn}\p{Nd}\p{Pc}()]$")
                .unwrap()
        });
        static NAME: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(r"^[A-Za-z0-9][A-Za-z0-9-]{2,61}[A-Za-z0-9]$").unwrap());
        let group = decode(group, &GROUP_NAME)?;
        let parent = format!(
            "/subscriptions/{SUBSCRIPTION}/resourcegroups/{}",
            lower(&group)
        );
        let exists: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM azure_arm_resources
             WHERE subscription=? AND key=? AND type='microsoft.resources/resourcegroups')",
            params![SUBSCRIPTION, parent],
            |row| row.get(0),
        )?;
        if !exists {
            return Err(Error(
                404,
                "ResourceGroupNotFound",
                format!("Resource group '{group}' could not be found."),
            ));
        }
        let Some(name) = self.name else {
            return list(&tx, req, Some(&parent), cursor);
        };
        let name = decode(name, &NAME)?;
        let key = format!("{parent}/providers/{KIND}/{}", lower(&name));
        let data: Option<String> = tx
            .query_row(
                "SELECT document FROM azure_arm_resources
             WHERE subscription=? AND type=? AND parent=? AND key=?",
                params![SUBSCRIPTION, KIND, parent, key],
                |row| row.get(0),
            )
            .optional()?;
        let data = data.ok_or_else(|| {
            let msg = format!(
                "The Resource 'Microsoft.OperationalInsights/workspaces/{name}' \
                 under resource group '{group}' was not found."
            );
            Error(404, "ResourceNotFound", msg)
        })?;
        document(data)
    }

    pub fn handle(
        &self,
        db: Option<&mut Connection>,
        host: &dyn Host,
        actor: &str,
        req: &Input,
    ) -> Reply {
        let op = self.operation().filter(|_| req.method() == "GET");
        let (status, body) = match op
            .ok_or_else(unsupported)
            .and_then(|_| self.read(db, actor, req))
        {
            Ok(doc) => (200, doc),
            Err(Error(status, code, message)) => {
                (status, json!({"error":{"code":code,"message":message}}))
            }
        };
        let mut response = Response::builder()
            .status(status)
            .header("content-type", "application/json; charset=utf-8");
        if let Some(op) = op {
            response = response.header("x-simulator-azure-operation", op);
        }
        let mut id = [0u8; 16];
        if host.random(&mut id).is_ok() {
            id[6] = (id[6] & 15) | 64;
            id[8] = (id[8] & 63) | 128;
            let n = u128::from_be_bytes(id);
            response = response.header(
                "x-ms-request-id",
                format!(
                    "{:08x}-{:04x}-{:04x}-{:04x}-{:012x}",
                    n >> 96,
                    (n >> 80) as u16,
                    (n >> 64) as u16,
                    (n >> 48) as u16,
                    n & 0xffffffffffff
                ),
            );
        }
        response.body(body.to_string().into_bytes()).unwrap()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn workspace_pages_keep_the_listener_and_scope() {
        let db = Connection::open_in_memory().unwrap();
        db.execute(
            "CREATE TABLE azure_arm_resources(subscription, parent, type, seq, document)",
            [],
        )
        .unwrap();
        let group = format!("/subscriptions/{SUBSCRIPTION}/resourcegroups/demo");
        for seq in 1..=101 {
            let doc = json!({"type":KIND,"name":format!("workspace-{seq}")});
            db.execute(
                "INSERT INTO azure_arm_resources VALUES(?,?,?,?,?)",
                params![SUBSCRIPTION, group, KIND, seq, doc.to_string()],
            )
            .unwrap();
        }
        let host = "127.0.0.1:8443";
        for (scheme, parent) in [("http", None), ("https", Some(group.as_str()))] {
            let base = format!("/subscriptions/{SUBSCRIPTION}");
            let path = format!(
                "{}/providers/Microsoft.OperationalInsights/workspaces",
                parent.unwrap_or(&base)
            );
            let uri = if scheme == "https" {
                format!("https://{host}{path}")
            } else {
                path.clone()
            };
            let req = Request::get(uri)
                .header("host", host)
                .body(Vec::new())
                .unwrap();
            let first = list(&db, &req, parent, "").unwrap();
            assert_eq!(first["value"].as_array().unwrap().len(), PAGE);
            let link: http::Uri = first["nextLink"].as_str().unwrap().parse().unwrap();
            assert_eq!(link.scheme_str(), Some(scheme));
            assert_eq!(link.authority().unwrap().as_str(), host);
            assert_eq!(
                link.path(),
                format!("/_simulator/providers/azure-arm{path}")
            );
            let token = form_urlencoded::parse(link.query().unwrap().as_bytes())
                .find(|(k, _)| k == "$skiptoken")
                .unwrap()
                .1;
            let last = list(&db, &req, parent, &token).unwrap();
            assert_eq!(last["value"].as_array().unwrap().len(), 1);
            assert_eq!(last["value"][0]["name"], "workspace-101");
            assert!(last.get("nextLink").is_none());
        }
    }

    #[test]
    fn lists_preserve_creation_order_and_group_scope() {
        let db = Connection::open_in_memory().unwrap();
        db.execute(
            "CREATE TABLE azure_arm_resources(subscription, parent, type, seq, document)",
            [],
        )
        .unwrap();
        for (seq, parent, name) in [
            (3, "west", "Third"),
            (1, "east", "First"),
            (2, "west", "Second"),
        ] {
            let doc = json!({"type":KIND,"name":name});
            db.execute(
                "INSERT INTO azure_arm_resources VALUES(?,?,?,?,?)",
                params![SUBSCRIPTION, parent, KIND, seq, doc.to_string()],
            )
            .unwrap();
        }
        let req = Request::get("/").body(vec![]).unwrap();
        let names = |parent| {
            let page = list(&db, &req, parent, "").unwrap();
            page["value"]
                .as_array()
                .unwrap()
                .iter()
                .map(|item| item["name"].clone())
                .collect::<Vec<_>>()
        };
        assert_eq!(names(None), ["First", "Second", "Third"]);
        assert_eq!(names(Some("west")), ["Second", "Third"]);
    }
}

#[cfg(all(test, feature = "resource-groups"))]
#[test]
fn catalog_keeps_both_providers_in_either_order() {
    for groups_first in [true, false] {
        let mut catalog = Value::Null;
        if groups_first {
            crate::resource_groups::describe(&mut catalog);
            describe(&mut catalog);
        } else {
            describe(&mut catalog);
            crate::resource_groups::describe(&mut catalog);
        }
        assert_eq!(catalog["endpoint"], "/_simulator/providers/azure-arm");
        let providers = catalog["providers"].as_array().unwrap();
        assert_eq!(providers.len(), 2);
        for (ns, count) in [
            ("Microsoft.Resources", 6),
            ("Microsoft.OperationalInsights", 3),
        ] {
            assert!(
                providers
                    .iter()
                    .any(|p| p["namespace"] == ns && p["operations"] == count)
            );
        }
        let ops = catalog["operations"].as_array().unwrap();
        assert_eq!(ops.len(), 9);
        for op in [
            GET,
            GROUP,
            ALL,
            "Microsoft.Resources/ResourceGroups_Get",
            "Microsoft.Resources/ResourceGroups_CheckExistence",
            "Microsoft.Resources/ResourceGroups_List",
            "Microsoft.Resources/ResourceGroups_CreateOrUpdate",
            "Microsoft.Resources/ResourceGroups_Update",
            "Microsoft.Resources/ResourceGroups_Delete",
        ] {
            assert!(ops.contains(&json!(op)));
        }
    }
}

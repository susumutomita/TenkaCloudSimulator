//! Opt-in, read-only Telco Automation public blueprint library.
use crate::{NUMBER, OWNER, PROJECT};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use tenka_sim_rules::gcp::telcoautomation as rules;

pub fn bind(tx: &Transaction<'_>) -> tenka_sim_core::schema::Result<()> {
    tx.execute("INSERT INTO gcp_telco_projects(project,number,owner) VALUES(?,?,?) ON CONFLICT(project) DO NOTHING", [PROJECT.get(), NUMBER.get(), OWNER.get()])?;
    let matches: bool = tx.query_row(
        "SELECT number=? AND owner=? FROM gcp_telco_projects WHERE project=?",
        [NUMBER.get(), OWNER.get(), PROJECT.get()],
        |row| row.get(0),
    )?;
    if !matches {
        return Err(
            "Telco Automation project binding does not match the stored project number and owner"
                .into(),
        );
    }
    // The stored binding survives a restart. The opt-in must not.
    tx.execute_batch("CREATE TEMP VIEW gcp_telco_enabled AS SELECT 1")?;
    Ok(())
}

pub fn enabled(db: &Connection) -> rusqlite::Result<bool> {
    db.query_row("SELECT EXISTS(SELECT 1 FROM temp.sqlite_schema WHERE type='view' AND name='gcp_telco_enabled')", [], |row| row.get(0))
}

pub fn owns(path: &str) -> bool {
    path.starts_with("/telcoautomation/")
}

pub fn capabilities(db: &Connection) -> rusqlite::Result<Option<Value>> {
    if !enabled(db)? {
        return Ok(None);
    }
    Ok(Some(
        json!({"project":PROJECT,"regions":rules::REGIONS,"source":rules::SOURCE,
        "endpoint":"/_simulator/providers/gcp/telcoautomation/v1",
        "methods":["ListPublicBlueprints","GetPublicBlueprint"],"console":false}),
    ))
}

fn item(row: rules::PublicBlueprint) -> Value {
    json!({"name":row.name,"description":row.description,"displayName":row.display_name,"sourceProvider":row.source_provider})
}

fn reply(code: u16, value: Value) -> Response<Vec<u8>> {
    Response::builder()
        .status(code)
        .header("Content-Type", "application/json; charset=UTF-8")
        .body(format!("{value}\n").into_bytes())
        .expect("fixed HTTP headers")
}
fn error(code: u16, status: &str, message: &str) -> Response<Vec<u8>> {
    reply(
        code,
        json!({"error":{"code":code,"status":status,"message":message}}),
    )
}

fn page(req: &Request<Vec<u8>>, list: bool, parent: &str) -> Result<(usize, Vec<u8>), String> {
    let mut seen = std::collections::BTreeSet::new();
    let mut size = String::new();
    let mut token = String::new();
    let raw = req.uri().query().unwrap_or_default().as_bytes();
    if raw.contains(&b';')
        || raw.iter().enumerate().any(|(i, b)| {
            *b == b'%'
                && !raw
                    .get(i + 1..i + 3)
                    .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return Err("Malformed query parameters.".into());
    }
    for (key, value) in form_urlencoded::parse(raw) {
        if !seen.insert(key.clone()) {
            return Err(format!("Query parameter {key} must appear once."));
        }
        match key.as_ref() {
            "prettyPrint" => {}
            "alt" | "$alt" if matches!(value.as_ref(), "json" | "json;enum-encoding=int") => {}
            "pageSize" if list => size = value.into_owned(),
            "pageToken" if list => token = value.into_owned(),
            _ => {
                return Err(format!(
                    "Query parameter {:?} is not supported by this method of the simulator.",
                    key.chars().take(64).collect::<String>()
                ));
            }
        }
    }
    if req.body().len() > 1 {
        return Err("The request body is larger than the limit of this method, 0 bytes, or could not be read.".into());
    }
    if !req.body().trim_ascii().is_empty() {
        return Err("The request body must be empty.".into());
    }
    let size = rules::page_size(&size)?;
    let last = if token.is_empty() {
        Vec::new()
    } else {
        let bad = "The page token is not one of this list.";
        let raw = URL_SAFE_NO_PAD.decode(token).map_err(|_| bad)?;
        raw.strip_prefix(format!("{parent}\n").as_bytes())
            .ok_or(bad)?
            .to_vec()
    };
    Ok((size, last))
}

pub fn handle(
    db: &mut Connection,
    _: &dyn tenka_sim_core::Host,
    actor: &str,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    match enabled(db) {
        Ok(enabled) => answer(enabled, actor, req),
        Err(_) => error(
            500,
            "INTERNAL",
            "The local Telco Automation operation did not complete.",
        ),
    }
}

fn answer(enabled: bool, actor: &str, req: &Request<Vec<u8>>) -> Response<Vec<u8>> {
    let path = req.uri().path();
    let parts: Vec<_> = path.split('/').collect();
    let route = match parts.as_slice() {
        [
            "",
            "telcoautomation",
            "v1",
            "projects",
            project,
            "locations",
            location,
            "publicBlueprints",
            tail @ ..,
        ] if enabled
            && req.method() == "GET"
            && !project.is_empty()
            && !location.is_empty()
            && tail.len() <= 1
            && tail.iter().all(|s| !s.is_empty() && !s.contains(':')) =>
        {
            Some((*project, *location, tail.first().copied()))
        }
        _ => None,
    };
    if actor != OWNER || route.is_some_and(|(project, _, _)| project != PROJECT) {
        let reason = "The local project owner is required.";
        if let Some((_, _, id)) = route {
            let permission = if id.is_some() {
                "telcoautomation.publicBlueprints.get"
            } else {
                "telcoautomation.publicBlueprints.list"
            };
            let mut res = error(
                403,
                "PERMISSION_DENIED",
                &format!("Permission {permission} denied on the project: {reason}"),
            );
            res.headers_mut().insert(
                "X-Simulator-GCP-Permission",
                http::HeaderValue::from_static(permission),
            );
            return res;
        }
        return error(403, "PERMISSION_DENIED", reason);
    }
    let Some((_, location, id)) = route else {
        return error(
            501,
            "UNIMPLEMENTED",
            "The simulator does not serve this Telco Automation method.",
        );
    };
    let invalid = |message: &str| error(400, "INVALID_ARGUMENT", message);
    let Ok(location) = percent_encoding::percent_decode_str(location).decode_utf8() else {
        return invalid("Invalid path.");
    };
    if !rules::REGIONS.contains(&location.as_ref()) {
        return invalid("The simulator serves Telco Automation only in us-central1, europe-west1.");
    }
    let parent = rules::public_blueprints_parent(PROJECT.get(), &location);
    if let Some(id) = id {
        let Ok(id) = percent_encoding::percent_decode_str(id).decode_utf8() else {
            return invalid("Invalid path.");
        };
        if !rules::valid_id(&id) {
            return invalid("The ID of the publicBlueprint in the path is not valid.");
        }
        if let Err(message) = page(req, false, &parent) {
            return invalid(&message);
        }
        return match rules::get_public_blueprint(&parent, &id) {
            Ok(row) => reply(200, item(row)),
            Err(message) => error(404, "NOT_FOUND", message),
        };
    }
    let (size, last) = match page(req, true, &parent) {
        Ok(page) => page,
        Err(message) => return invalid(&message),
    };
    // The library contains one item, so a positive page never needs a next token.
    let rows: Vec<_> = rules::list_public_blueprints(&parent)
        .into_iter()
        .filter(|row| row.name.as_bytes() > last.as_slice())
        .take(size)
        .map(item)
        .collect();
    reply(200, json!({"publicBlueprints":rows}))
}

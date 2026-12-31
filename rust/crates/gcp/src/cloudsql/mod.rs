//! Local Cloud SQL Admin v1 metadata. Only the ordinary instance shape is
//! accepted. Existing specifications are retained verbatim on reads.
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::Deserialize;
use serde_json::{Value, json};
use tenka_sim_core::{Host, id};
use tenka_sim_rules::gcp::{
    PROJECT,
    cloudsql::{self, Action, Change, Error, Instance, REGIONS},
};
use time::{OffsetDateTime, format_description};

mod operations;

const ROOT: &str = "https://sqladmin.googleapis.com/v1/projects/";
pub const METHODS: &[&str] = &[
    "flags.list",
    "instances.delete",
    "instances.get",
    "instances.insert",
    "instances.list",
    "instances.patch",
    "operations.get",
    "operations.list",
    "tiers.list",
];

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
struct Create {
    name: String,
    region: String,
    database_version: String,
    settings: Settings,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
struct Settings {
    #[serde(deserialize_with = "integer")]
    settings_version: i64,
    #[serde(deserialize_with = "integer")]
    data_disk_size_gb: i64,
    #[serde(deserialize_with = "integer")]
    storage_auto_resize_limit: i64,
    tier: String,
    edition: String,
    activation_policy: String,
    pricing_plan: String,
    availability_type: String,
    data_disk_type: String,
    storage_auto_resize: Option<bool>,
    deletion_protection_enabled: bool,
}

fn internal<T>(_: T) -> Error {
    Error {
        code: 500,
        reason: "internalError",
        message: "The local Cloud SQL operation did not complete.".into(),
    }
}

fn invalid(message: &str) -> Error {
    Error {
        code: 400,
        reason: "invalid",
        message: message.into(),
    }
}

fn integer<'de, D: serde::Deserializer<'de>>(d: D) -> Result<i64, D::Error> {
    match Value::deserialize(d)? {
        Value::String(s) => s.parse().map_err(serde::de::Error::custom),
        Value::Number(n) => n
            .as_i64()
            .ok_or_else(|| serde::de::Error::custom("expected int64")),
        _ => Err(serde::de::Error::custom("expected int64")),
    }
}

fn candidate(input: Create) -> Instance {
    let s = input.settings;
    Instance {
        name: input.name,
        region: input.region,
        database_version: input.database_version,
        settings_version: s.settings_version,
        disk_gb: s.data_disk_size_gb,
        resize_limit: s.storage_auto_resize_limit,
        tier: s.tier,
        edition: s.edition,
        activation_policy: s.activation_policy,
        pricing_plan: s.pricing_plan,
        availability_type: s.availability_type,
        disk_type: s.data_disk_type,
        auto_resize: s.storage_auto_resize,
        deletion_protection: s.deletion_protection_enabled,
        ..Default::default()
    }
}

fn specification(i: &Instance) -> Value {
    json!({"name":i.name,"region":i.region,"databaseVersion":i.database_version,"settings":{
        "kind":"sql#settings","settingsVersion":i.settings_version.to_string(),"tier":i.tier,
        "edition":i.edition,"activationPolicy":i.activation_policy,"availabilityType":i.availability_type,
        "pricingPlan":i.pricing_plan,"dataDiskType":i.disk_type,"dataDiskSizeGb":i.disk_gb.to_string(),
        "storageAutoResize":i.auto_resize,"storageAutoResizeLimit":i.resize_limit.to_string(),
        "deletionProtectionEnabled":i.deletion_protection,
        "backupConfiguration":{"kind":"sql#backupConfiguration","enabled":false},
        "ipConfiguration":{"ipv4Enabled":true,"sslMode":"ALLOW_UNENCRYPTED_AND_ENCRYPTED"}
    }})
}

struct Stored {
    seq: i64,
    instance: Instance,
    spec: Value,
    created: String,
}
impl Stored {
    fn read(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        let data: String = row.get(1)?;
        let spec: Value = serde_json::from_str(&data).map_err(|e| {
            rusqlite::Error::FromSqlConversionFailure(1, rusqlite::types::Type::Text, Box::new(e))
        })?;
        let instance = Instance {
            name: spec["name"]
                .as_str()
                .ok_or(rusqlite::Error::InvalidQuery)?
                .into(),
            region: spec["region"]
                .as_str()
                .ok_or(rusqlite::Error::InvalidQuery)?
                .into(),
            deletion_protection: spec["settings"]["deletionProtectionEnabled"]
                .as_bool()
                .ok_or(rusqlite::Error::InvalidQuery)?,
            ..Default::default()
        };
        Ok(Self {
            seq: row.get(0)?,
            instance,
            spec,
            created: row.get(2)?,
        })
    }
    fn show(mut self) -> Value {
        let v = self.instance.show(PROJECT, &self.created);
        self.spec["kind"] = json!(v.kind);
        self.spec["state"] = json!(v.state);
        self.spec["project"] = json!(v.project);
        self.spec["instanceType"] = json!(v.instance_type);
        self.spec["backendType"] = json!(v.backend_type);
        self.spec["connectionName"] = json!(v.connection_name);
        self.spec["createTime"] = json!(v.created);
        self.spec["selfLink"] = json!(v.self_link);
        self.spec
    }
}

fn stamp(host: &dyn Host) -> Result<String, Error> {
    let now = OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)
        .map_err(internal)?;
    let fmt = format_description::parse_borrowed::<2>(
        "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z",
    )
    .map_err(internal)?;
    now.format(&fmt).map_err(internal)
}

fn record(
    tx: &Transaction<'_>,
    host: &dyn Host,
    seq: i64,
    name: &str,
    now: &str,
    change: Change,
) -> Result<Value, Error> {
    let id = id::random_text(host).map_err(internal)?;
    let (kind, end) = change.record(now);
    tx.execute(
        "INSERT INTO gcp_sql_operations(project,id,type,target,instance,created,ended)
         VALUES(?,?,?,?,?,?,?)",
        params![PROJECT, id, kind, name, seq, now, end],
    )
    .map_err(internal)?;
    tx.execute(
        "DELETE FROM gcp_sql_operations WHERE project=?1 AND ended<>'' AND seq<=(
         SELECT seq FROM gcp_sql_operations WHERE project=?1 ORDER BY seq DESC LIMIT 1 OFFSET 1000)",
        [PROJECT],
    ).map_err(internal)?;
    Ok(operations::Operation {
        id,
        kind: kind.into(),
        target: name.into(),
        created: now.into(),
        ended: end.into(),
        failure: String::new(),
    }
    .show())
}

#[derive(Default)]
struct Query(std::collections::BTreeMap<String, String>);
impl Query {
    fn get(&self, key: &str) -> &str {
        self.0.get(key).map(String::as_str).unwrap_or("")
    }
    fn parse(action: Action<'_>, input: &str) -> Result<Self, Error> {
        let mut query = Self::default();
        for (key, value) in form_urlencoded::parse(input.as_bytes()) {
            let allowed = match key.as_ref() {
                "prettyPrint" => true,
                "alt" => value == "json",
                "databaseVersion" => matches!(action, Action::Flags),
                "instance" | "maxResults" | "pageToken" => matches!(action, Action::Operations),
                _ => false,
            };
            if !allowed || query.0.contains_key(key.as_ref()) {
                return Err(invalid(&format!(
                    "Query parameter {key:?} is repeated or not supported by this method of the simulator."
                )));
            }
            query.0.insert(key.into_owned(), value.into_owned());
        }
        Ok(query)
    }
}

fn flags(version: &str) -> Result<Value, Error> {
    use cloudsql::flags::Kind;
    let items = cloudsql::flags::list(version)?
        .map(|f| {
            let mut value = json!({
                "kind":"sql#flag","name":f.name,"type":f.kind.name(),"appliesTo":f.versions,
                "requiresRestart":f.restart,"flagScope":"SQL_FLAG_SCOPE_DATABASE"
            });
            if let Kind::Integer(min, max) = f.kind {
                value["minValue"] = json!(min.to_string());
                value["maxValue"] = json!(max.to_string());
            }
            if let Kind::Text(values) | Kind::Repeated(values) = f.kind {
                value["allowedStringValues"] = json!(values.split_whitespace().collect::<Vec<_>>());
            }
            value
        })
        .collect::<Vec<_>>();
    Ok(json!({"kind":"sql#flagsList","items":items}))
}

fn patch(tx: &Transaction<'_>, host: &dyn Host, row: Stored, body: &[u8]) -> Result<Value, Error> {
    // Remove only output fields and the two fixed defaults. Check that we
    // can reconstruct the entire original before allowing replacement.
    let mut document = row.spec.clone();
    let settings = document["settings"]
        .as_object_mut()
        .ok_or_else(|| internal(()))?;
    for key in ["kind", "ipConfiguration", "backupConfiguration"] {
        settings.remove(key);
    }
    let unsupported = || invalid("Unsupported or invalid instance configuration.");
    let before = candidate(serde_json::from_value(document.clone()).map_err(|_| unsupported())?);
    if specification(&before) != row.spec {
        return Err(unsupported());
    }
    // Validate field names and duplicates before a generic JSON map can
    // collapse them. The same shape describes the supported create and patch.
    serde_json::from_slice::<Create>(body).map_err(|_| unsupported())?;
    let change: Value = serde_json::from_slice(body).map_err(|_| unsupported())?;
    for (key, value) in change.as_object().ok_or_else(unsupported)? {
        if key == "settings" {
            let settings = document[key].as_object_mut().ok_or_else(unsupported)?;
            for (k, v) in value.as_object().ok_or_else(unsupported)? {
                if v.is_null() {
                    settings.remove(k);
                } else {
                    settings.insert(k.clone(), v.clone());
                }
            }
        } else {
            document[key] = value.clone();
        }
    }
    let next = candidate(serde_json::from_value(document).map_err(|_| unsupported())?).normalize(
        PROJECT,
        REGIONS,
        Some(&before),
    )?;
    tx.execute(
        "UPDATE gcp_sql_instances SET spec=? WHERE seq=?",
        params![specification(&next).to_string(), row.seq],
    )
    .map_err(internal)?;
    record(tx, host, row.seq, &next.name, &stamp(host)?, Change::Update)
}

fn execute(
    tx: &Transaction<'_>,
    host: &dyn Host,
    action: Action<'_>,
    query: &Query,
    body: &[u8],
) -> Result<Value, Error> {
    match action {
        Action::Flags => flags(query.get("databaseVersion")),
        Action::Operation(id) => operations::get(tx, id),
        Action::Operations => operations::list(tx, query),
        Action::Tiers => {
            let items = cloudsql::TIERS
                .iter()
                .map(|(name, ram, gb)| {
                    json!({
                        "kind":"sql#tier","tier":name,"RAM":ram.to_string(),
                        "DiskQuota":(gb<<30).to_string(),"region":REGIONS
                    })
                })
                .collect::<Vec<_>>();
            Ok(json!({"kind":"sql#tiersList","items":items}))
        }
        Action::Insert => {
            let input = serde_json::from_slice(body)
                .map_err(|_| invalid("Unsupported or invalid instance configuration."))?;
            let next = candidate(input).normalize(PROJECT, REGIONS, None)?;
            let (count,taken)=tx.query_row(
                "SELECT count(*),coalesce(sum(name=?),0) FROM gcp_sql_instances WHERE project=?",
                params![next.name,PROJECT],
                |r|Ok((r.get(0)?,r.get(1)?)),
            ).map_err(internal)?;
            cloudsql::check_insert(taken, count)?;
            let now = stamp(host)?;
            let seq=tx.query_row(
                "INSERT INTO gcp_sql_instances(project,name,spec,created) VALUES(?,?,?,?) RETURNING seq",
                params![PROJECT,next.name,specification(&next).to_string(),now],
                |r|r.get(0),
            ).map_err(internal)?;
            record(tx, host, seq, &next.name, &now, Change::Create)
        }
        Action::List => {
            // The instance quota (50) fits in one default page (100).
            let mut query = tx.prepare(
                "SELECT seq,spec,created FROM gcp_sql_instances WHERE project=? ORDER BY seq DESC",
            ).map_err(internal)?;
            let items = query
                .query_map([PROJECT], Stored::read)
                .map_err(internal)?
                .map(|v| v.map(Stored::show))
                .collect::<rusqlite::Result<Vec<_>>>()
                .map_err(internal)?;
            Ok(json!({"kind":"sql#instancesList","items":items}))
        }
        Action::Get(name) | Action::Patch(name) | Action::Delete(name) => {
            let row = tx
                .query_row(
                    "SELECT seq,spec,created FROM gcp_sql_instances WHERE project=? AND name=?",
                    [PROJECT, name],
                    Stored::read,
                )
                .optional()
                .map_err(internal)?
                .ok_or_else(|| Error {
                    code: 404,
                    reason: "instanceDoesNotExist",
                    message: "The Cloud SQL instance does not exist.".into(),
                })?;
            if matches!(action, Action::Get(_)) {
                return Ok(row.show());
            }
            if matches!(action, Action::Patch(_)) {
                return patch(tx, host, row, body);
            }
            row.instance.check_delete()?;
            let now = stamp(host)?;
            tx.execute("DELETE FROM gcp_sql_instances WHERE seq=?", [row.seq])
                .map_err(internal)?;
            tx.execute(
                "UPDATE gcp_sql_operations SET ended=?,failure=? WHERE ended='' AND instance=?",
                params![now, cloudsql::WITHDRAWN, row.seq],
            )
            .map_err(internal)?;
            record(tx, host, row.seq, name, &now, Change::Delete)
        }
    }
}

/// Dispatch a provider-relative request after transport authentication and
/// console-scope admission. The selected identity comes from the principal.
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    selected: &str,
    request: &Request<Vec<u8>>,
) -> Option<Response<Vec<u8>>> {
    let path = request.uri().path().strip_prefix("/sqladmin/v1/")?;
    let (project, action) = if path == "flags" && request.method() == "GET" {
        (PROJECT, Action::Flags)
    } else {
        let (project, rest) = path.strip_prefix("projects/")?.split_once('/')?;
        let action = match (request.method().as_str(), rest) {
            ("GET", "operations") => Action::Operations,
            ("GET", path) if path.starts_with("operations/") => {
                let id = path.strip_prefix("operations/")?;
                if id.is_empty() || id.contains('/') {
                    return None;
                }
                Action::Operation(id)
            }
            ("GET", "tiers") => Action::Tiers,
            ("GET", "instances") => Action::List,
            ("POST", "instances") => Action::Insert,
            (method, path) => {
                let name = path.strip_prefix("instances/")?;
                if name.is_empty() || name.contains('/') {
                    return None;
                }
                match method {
                    "GET" => Action::Get(name),
                    "PATCH" => Action::Patch(name),
                    "DELETE" => Action::Delete(name),
                    _ => return None,
                }
            }
        };
        (project, action)
    };
    let result = (|| {
        action.authorize(project, selected)?;
        let query = Query::parse(action, request.uri().query().unwrap_or(""))?;
        let body = request.body();
        if body.len() > 65536 {
            return Err(invalid(
                "The request body is larger than 64 KiB or could not be read.",
            ));
        }
        if !body.trim_ascii().is_empty() {
            if !matches!(action, Action::Insert | Action::Patch(_)) {
                return Err(invalid("The request body must be empty."));
            }
            if request
                .headers()
                .get("content-type")
                .and_then(|v| v.to_str().ok())
                .and_then(|s| s.split(';').next())
                .is_none_or(|s| !s.trim().eq_ignore_ascii_case("application/json"))
            {
                return Err(invalid("The request body must be application/json."));
            }
        }
        let tx = db.transaction().map_err(internal)?;
        let value = execute(&tx, host, action, &query, body)?;
        tx.commit().map_err(internal)?;
        Ok(value)
    })();
    let (code, value) = match result {
        Ok(value) => (200, value),
        Err(e) => (
            e.code,
            json!({"error":{"code":e.code,"message":e.message,"errors":[{"domain":"global","reason":e.reason,"message":e.message}]}}),
        ),
    };
    Some(
        Response::builder()
            .status(code)
            .header("content-type", "application/json; charset=utf-8")
            .header("x-simulator-gcp-permission", action.permission())
            .body(format!("{value}\n").into_bytes())
            .expect("static Cloud SQL response headers"),
    )
}

pub fn unsupported() -> Response<Vec<u8>> {
    let message = "The simulator does not serve this Cloud SQL Admin API method.";
    let value = json!({"error":{"code":501,"message":message,"errors":[{"domain":"global","reason":"notImplemented","message":message}]}});
    Response::builder()
        .status(501)
        .header("content-type", "application/json; charset=utf-8")
        .body(format!("{value}\n").into_bytes())
        .expect("static Cloud SQL response headers")
}

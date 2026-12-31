//! Local Cloud SQL Admin v1 metadata. Only the ordinary create shape is
//! accepted. Existing specifications are retained verbatim on reads.
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::Deserialize;
use serde_json::{Value, json};
use tenka_sim_core::{Host, id};
use tenka_sim_rules::gcp::{
    PROJECT,
    cloudsql::{self, Action, Error, Instance, REGIONS},
};
use time::{OffsetDateTime, format_description};

const ROOT: &str = "https://sqladmin.googleapis.com/v1/projects/";
pub const METHODS: &[&str] = &[
    "instances.delete",
    "instances.get",
    "instances.insert",
    "instances.list",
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

fn decode(body: &[u8]) -> Result<Instance, Error> {
    let input: Create = serde_json::from_slice(body)
        .map_err(|_| invalid("Unsupported or invalid instance configuration."))?;
    let s = input.settings;
    Instance {
        name: input.name,
        region: input.region,
        database_version: input.database_version,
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
    .normalize(PROJECT, REGIONS, None)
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
    create: bool,
) -> Result<Value, Error> {
    let id = id::random_text(host).map_err(internal)?;
    let (kind, status, end) = if create {
        ("CREATE", "PENDING", "")
    } else {
        ("DELETE", "DONE", now)
    };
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
    let mut op = json!({
        "kind":"sql#operation","name":id,"operationType":kind,"status":status,
        "insertTime":now,"targetId":name,"targetProject":PROJECT,
        "targetLink":format!("{ROOT}{PROJECT}/instances/{name}"),
        "selfLink":format!("{ROOT}{PROJECT}/operations/{id}")
    });
    if create {
        op["apiWarning"] =
            json!({"code":"SQL_API_WARNING_CODE_UNSPECIFIED","message":cloudsql::PENDING_WARNING});
    } else {
        op["startTime"] = json!(now);
        op["endTime"] = json!(now);
    }
    Ok(op)
}

fn execute(
    tx: &Transaction<'_>,
    host: &dyn Host,
    action: Action<'_>,
    body: &[u8],
) -> Result<Value, Error> {
    match action {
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
            let next = decode(body)?;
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
            record(tx, host, seq, &next.name, &now, true)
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
        Action::Get(name) | Action::Delete(name) => {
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
            row.instance.check_delete()?;
            let now = stamp(host)?;
            tx.execute("DELETE FROM gcp_sql_instances WHERE seq=?", [row.seq])
                .map_err(internal)?;
            tx.execute(
                "UPDATE gcp_sql_operations SET ended=?,failure=? WHERE ended='' AND instance=?",
                params![now, cloudsql::WITHDRAWN, row.seq],
            )
            .map_err(internal)?;
            record(tx, host, row.seq, name, &now, false)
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
    let path = request
        .uri()
        .path()
        .strip_prefix("/sqladmin/v1/projects/")?;
    let (project, rest) = path.split_once('/')?;
    let action = match (request.method().as_str(), rest) {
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
                "DELETE" => Action::Delete(name),
                _ => return None,
            }
        }
    };
    let result = (|| {
        action.authorize(project, selected)?;
        if request.uri().query().is_some() {
            return Err(invalid("Unsupported query parameters."));
        }
        let body = request.body();
        if body.len() > 65536 {
            return Err(invalid(
                "The request body is larger than 64 KiB or could not be read.",
            ));
        }
        if !body.trim_ascii().is_empty() {
            if !matches!(action, Action::Insert) {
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
        let value = execute(&tx, host, action, body)?;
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

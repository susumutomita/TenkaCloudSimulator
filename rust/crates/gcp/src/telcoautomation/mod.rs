//! Blueprint drafts and approved revisions of Telco Automation v1 in the local
//! workspace. There is no cluster and no deployment.
use crate::front::{self, Method, Result, Service, one, parameter};
use crate::message::{self, Kind};
use crate::rest::{Checked, go_json};
use crate::{NUMBER, OWNER, PROJECT, moment};
use http::{Request, Response, Uri};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};
use tenka_sim_core::{Host, schema::Result as Started};
use tenka_sim_rules::gcp::telcoautomation::{self as rules, State};

const PREFIX: &str = "/telcoautomation/v1/";
const PROVIDER: &str = "TenkaCloud Simulator";
const SAMPLE: &str =
    "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\ndata:\n  site: training\n";
const MAX_PAGE: usize = 100;
const MAX_BODY: usize = 128 << 10;
const MAX_ACTION: usize = 256;
const PAGING: &[&str] = crate::regional::PAGING;

const LIBRARY: &str = "GET locations/*/publicBlueprints";
const SOURCE: &str = "GET locations/*/publicBlueprints/*";
const LIST: &str = "GET locations/*/orchestrationClusters/*/blueprints";
const CREATE: &str = "POST locations/*/orchestrationClusters/*/blueprints";
const GET: &str = "GET locations/*/orchestrationClusters/*/blueprints/*";
const UPDATE: &str = "PATCH locations/*/orchestrationClusters/*/blueprints/*";
const DELETE: &str = "DELETE locations/*/orchestrationClusters/*/blueprints/*";
const PROPOSE: &str = "POST locations/*/orchestrationClusters/*/blueprints/*:propose";
const REJECT: &str = "POST locations/*/orchestrationClusters/*/blueprints/*:reject";
const APPROVE: &str = "POST locations/*/orchestrationClusters/*/blueprints/*:approve";
const HISTORY: &str = "GET locations/*/orchestrationClusters/*/blueprints/*:listRevisions";

#[rustfmt::skip]
const METHODS: &[Method] = &[
    (LIBRARY, "ListPublicBlueprints", "telcoautomation.publicBlueprints.list", PAGING, 0),
    (SOURCE, "GetPublicBlueprint", "telcoautomation.publicBlueprints.get", &[], 0),
    (LIST, "ListBlueprints", "telcoautomation.blueprints.list", &["pageSize", "pageToken", "filter"], 0),
    (CREATE, "CreateBlueprint", "telcoautomation.blueprints.create", &["blueprintId"], MAX_BODY),
    (GET, "GetBlueprint", "telcoautomation.blueprints.get", &["view"], 0),
    (UPDATE, "UpdateBlueprint", "telcoautomation.blueprints.update", &["updateMask"], MAX_BODY),
    (DELETE, "DeleteBlueprint", "telcoautomation.blueprints.delete", &[], 0),
    (PROPOSE, "ProposeBlueprint", "telcoautomation.blueprints.propose", &[], MAX_ACTION),
    (REJECT, "RejectBlueprint", "telcoautomation.blueprints.approve", &[], MAX_ACTION),
    (APPROVE, "ApproveBlueprint", "telcoautomation.blueprints.approve", &[], MAX_ACTION),
    (HISTORY, "ListBlueprintRevisions", "telcoautomation.blueprints.list", PAGING, 0),
];

/// Binds the project and turns the service on for this start.
pub fn bind(tx: &Transaction<'_>) -> Started<()> {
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

fn enabled(db: &Connection) -> rusqlite::Result<bool> {
    db.query_row("SELECT EXISTS(SELECT 1 FROM temp.sqlite_schema WHERE type='view' AND name='gcp_telco_enabled')", [], |row| row.get(0))
}

pub fn owns(path: &str) -> bool {
    path.starts_with("/telcoautomation/")
}

pub fn capabilities(db: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(enabled(db)?.then(|| {
        json!({
            "project": PROJECT, "endpoint": "/_simulator/providers/gcp/telcoautomation/v1",
            "reference": "/_simulator/docs/gcp-telco-automation.html", "regions": rules::REGIONS,
            "cluster": rules::CLUSTER, "source": rules::SOURCE,
            "methods": METHODS.iter().map(|method| method.1).collect::<Vec<_>>(), "console": false,
        })
    }))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut service = Service {
        name: "Telco Automation",
        prefix: PREFIX,
        locations: rules::REGIONS,
        methods: METHODS,
        unserved: &[],
        valid_id: rules::is_path_id,
    };
    match enabled(db) {
        Ok(true) => {}
        Ok(false) => service.methods = &[],
        Err(error) => return service.reply(Err(error.into())),
    }
    // A missing project, an empty ID and an empty verb must not look like
    // another method.
    let path = request.uri().path();
    let mut bare = Request::default();
    let request = if path
        .strip_prefix(PREFIX)
        .is_some_and(|rest| rest.starts_with("projects/"))
        && !path.contains("//")
        && !path.ends_with(':')
    {
        request
    } else {
        *bare.uri_mut() = Uri::from_static(PREFIX);
        &bare
    };
    service.serve(subject, request, |call| {
        let tx = db.transaction()?;
        let reply = answer(&tx, call, host)?;
        tx.commit()?;
        Ok(reply)
    })
}

fn answer(tx: &Transaction<'_>, call: &Checked<'_>, host: &dyn Host) -> Result<Value> {
    let place = format!("projects/{PROJECT}/locations/{}", call.ids[0]);
    if matches!(call.key(), LIBRARY | SOURCE) {
        return library(call, &format!("{place}/publicBlueprints"));
    }
    if call.ids[1] != rules::CLUSTER {
        return Err(front::missing(
            "Only the local lab workspace is configured.",
        ));
    }
    let parent = format!(
        "{place}/orchestrationClusters/{}/blueprints",
        rules::CLUSTER
    );
    let name = match call.ids.get(2) {
        Some(id) if id.contains('@') && call.key() != GET => {
            return Err(front::wrong("Only GetBlueprint accepts a revision ID."));
        }
        Some(id) => format!("{parent}/{id}"),
        None => String::new(),
    };
    match call.key() {
        LIST => {
            let filter = parameter(&call.query, "filter");
            let shown = rules::states(filter)?;
            let mut all: Vec<Blueprint> = documents(
                tx,
                "SELECT doc FROM gcp_telco_blueprints WHERE parent=? ORDER BY name",
                &parent,
            )?;
            all.retain(|b| State::of(&b.state).is_some_and(|state| shown.contains(&state)));
            page(call, &format!("{parent}?{filter}"), all, |b| b.name.clone())
        }
        HISTORY => {
            read(tx, &name)?;
            let all = documents(
                tx,
                "SELECT doc FROM gcp_telco_revisions WHERE blueprint=? ORDER BY revision",
                &name,
            )?;
            page(call, &format!("{name}?"), all, |b| {
                format!("{:0>9}", b.revision)
            })
        }
        GET => {
            let view = view(parameter(&call.query, "view"))?;
            let mut found = read(tx, &name)?;
            if view != FULL {
                found.files.clear();
            }
            Ok(serde_json::to_value(found)?)
        }
        _ => change(tx, call, &parent, &name, &moment::stamp(host.unix_nanos())),
    }
}

const FULL: &str = "BLUEPRINT_VIEW_FULL";

/// The view as its name or its number.
fn view(text: &str) -> Result<&'static str> {
    let given = match text.parse::<u64>() {
        _ if text.is_empty() => None,
        Ok(number) if !text.starts_with('+') => Some(number.into()),
        _ => Some(text.into()),
    };
    let names = ["BLUEPRINT_VIEW_UNSPECIFIED", "BLUEPRINT_VIEW_BASIC", FULL];
    Ok(message::enumeration(given.as_ref(), "view", &names)?)
}

/// A list of this API has 20 items when the caller does not say how many.
fn paged<T>(
    call: &Checked<'_>,
    member: &str,
    list: &str,
    all: Vec<T>,
    key: impl Fn(&T) -> String,
    shown: impl Fn(T) -> Result<Value>,
) -> Result<Value> {
    let mut query = call.query.clone();
    if matches!(parameter(&query, "pageSize"), "" | "0") {
        query.insert("pageSize".into(), "20".into());
    }
    let (items, next) = front::page(&query, list, MAX_PAGE, all, key)?;
    let items = items.into_iter().map(shown).collect::<Result<Vec<_>>>()?;
    let mut reply = Map::from_iter([(member.to_owned(), items.into())]);
    if let Some(next) = next {
        reply.insert("nextPageToken".into(), next.into());
    }
    Ok(reply.into())
}

fn page(
    call: &Checked<'_>,
    list: &str,
    all: Vec<Blueprint>,
    key: impl Fn(&Blueprint) -> String,
) -> Result<Value> {
    paged(call, "blueprints", list, all, key, |mut b| {
        b.files.clear();
        Ok(serde_json::to_value(b)?)
    })
}

fn library(call: &Checked<'_>, parent: &str) -> Result<Value> {
    let name = format!("{parent}/{}", rules::SOURCE);
    let item = json!({
        "name": name, "displayName": "Local example", "sourceProvider": PROVIDER,
        "description": "An editable ConfigMap for local review. No deployment target.",
    });
    match call.ids.get(1) {
        None => paged(
            call,
            "publicBlueprints",
            parent,
            vec![item],
            |_| name.clone(),
            Ok,
        ),
        Some(id) if id == rules::SOURCE => Ok(item),
        Some(_) => Err(front::missing("Public blueprint not found.")),
    }
}

/// A Blueprint message, which is also what the database keeps.
#[derive(Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
struct Blueprint {
    name: String,
    source_blueprint: String,
    source_provider: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    display_name: String,
    #[serde(skip_serializing_if = "Map::is_empty")]
    labels: Map<String, Value>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    files: Vec<File>,
    #[serde(rename = "approvalState")]
    state: String,
    #[serde(rename = "revisionId", skip_serializing_if = "String::is_empty")]
    revision: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    revision_create_time: String,
    create_time: String,
    update_time: String,
}

#[derive(Deserialize, Serialize)]
struct File {
    path: String,
    content: String,
    editable: bool,
}

fn documents(tx: &Transaction<'_>, sql: &str, of: &str) -> Result<Vec<Blueprint>> {
    let rows: Vec<Vec<u8>> = tx
        .prepare(sql)?
        .query_map([of], |r| r.get(0))?
        .collect::<rusqlite::Result<_>>()?;
    rows.iter()
        .map(|raw| Ok(serde_json::from_slice(raw)?))
        .collect()
}

/// The blueprint with this name, or its revision after an @.
fn read(tx: &Transaction<'_>, name: &str) -> Result<Blueprint> {
    let raw: Option<Vec<u8>> = match name.split_once('@') {
        Some((id, revision)) => tx.query_row(
            "SELECT doc FROM gcp_telco_revisions WHERE blueprint=? AND revision=?",
            [id, revision],
            |r| r.get(0),
        ),
        None => tx.query_row(
            "SELECT doc FROM gcp_telco_blueprints WHERE name=?",
            [name],
            |r| r.get(0),
        ),
    }
    .optional()?;
    let raw = raw.ok_or_else(|| front::missing("Blueprint or revision not found."))?;
    let found: Blueprint = serde_json::from_slice(&raw)?;
    let is_whole = found.name == name
        && matches!(found.files.as_slice(), [file] if file.path == rules::FILE && file.editable);
    if !is_whole {
        return Err("a stored blueprint is not consistent".into());
    }
    Ok(found)
}

const FIELDS: message::Fields = &[
    ("name", Kind::Text),
    ("displayName", Kind::Text),
    ("sourceBlueprint", Kind::Text),
    ("labels", Kind::Labels),
    (
        "files",
        Kind::List(&Kind::Object(&[
            ("path", Kind::Text),
            ("content", Kind::Text),
            ("editable", Kind::Flag),
        ])),
    ),
];

fn text<'a>(from: &'a Value, member: &str) -> Option<&'a str> {
    from.get(member).and_then(Value::as_str)
}

impl Blueprint {
    fn state(&self) -> Result<State> {
        State::of(&self.state).ok_or_else(|| "a stored blueprint has no known state".into())
    }

    /// Takes what the body gives and makes a draft of it. mask is None for a
    /// new blueprint.
    fn edit(&mut self, body: &[u8], mask: Option<&str>) -> Result<()> {
        let given: Value = message::decode(
            body,
            "Blueprint",
            "is not an editable blueprint field.",
            FIELDS,
        )?
        .into();
        let file = |file| rules::File {
            path: text(file, "path").unwrap_or_default(),
            content: text(file, "content"),
            is_editable: file["editable"].as_bool(),
        };
        let input = rules::Input {
            name: text(&given, "name"),
            source: text(&given, "sourceBlueprint"),
            display_name: text(&given, "displayName"),
            has_labels: given["labels"].is_object(),
            files: given["files"]
                .as_array()
                .map(|files| files.iter().map(file).collect()),
        };
        let content = match mask {
            Some(mask) => input.update(&self.name, self.state()?, mask)?,
            None => {
                let content = input.create(&self.name)?;
                self.source_blueprint = rules::SOURCE.into();
                self.source_provider = PROVIDER.into();
                Some(content.unwrap_or(SAMPLE))
            }
        };
        if let Some(content) = content {
            self.files = vec![File {
                path: rules::FILE.into(),
                content: content.into(),
                editable: true,
            }];
        }
        if let Some(name) = input.display_name {
            self.display_name = name.into();
        }
        if let Some(labels) = given["labels"].as_object() {
            self.labels = labels.clone();
        }
        self.state = State::Draft.name().into();
        self.revision.clear();
        self.revision_create_time.clear();
        Ok(())
    }
}

/// Reads, decides and stores the blueprint and its new revision as one change.
fn change(
    tx: &Transaction<'_>,
    call: &Checked<'_>,
    parent: &str,
    name: &str,
    now: &str,
) -> Result<Value> {
    if matches!(call.key(), PROPOSE | REJECT | APPROVE) {
        if call.body.first().is_some_and(|b| *b != b'{') {
            return Err(front::wrong(
                "The action body must be an empty JSON object.",
            ));
        }
        message::decode(
            call.body,
            "request",
            "this action takes only the name in the URL.",
            &[],
        )?;
    }
    let mut blueprint = if call.key() == CREATE {
        let id = parameter(&call.query, "blueprintId");
        rules::new_id(id)?;
        let mut new = Blueprint {
            name: format!("{parent}/{id}"),
            create_time: now.into(),
            ..Default::default()
        };
        new.edit(call.body, None)?;
        let (count, exists) = tx.query_row(
            "SELECT COUNT(*), EXISTS(SELECT 1 FROM gcp_telco_blueprints WHERE name=?) FROM gcp_telco_blueprints WHERE parent=?",
            [&new.name, parent],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        rules::admit(exists, count)?;
        new
    } else {
        read(tx, name)?
    };
    match call.key() {
        CREATE => {}
        UPDATE => blueprint.edit(call.body, Some(parameter(&call.query, "updateMask")))?,
        PROPOSE => blueprint.state = blueprint.state()?.propose()?.name().into(),
        REJECT => blueprint.state = blueprint.state()?.reject()?.name().into(),
        APPROVE => {
            let count = tx.query_row(
                "SELECT count(*) FROM gcp_telco_revisions WHERE blueprint=?",
                [name],
                |r| r.get(0),
            )?;
            let (state, revision) = blueprint.state()?.approve(count)?;
            blueprint.state = state.name().into();
            blueprint.revision = revision.to_string();
            blueprint.revision_create_time = now.into();
        }
        DELETE => {
            one(tx.execute("DELETE FROM gcp_telco_blueprints WHERE name=?", [name])?)?;
            return Ok(front::empty());
        }
        key => return Err(format!("no change is known for {key}").into()),
    }
    blueprint.update_time = now.into();
    let document = go_json(&blueprint)?.into_bytes();
    one(if call.key() == CREATE {
        tx.execute(
            "INSERT INTO gcp_telco_blueprints(name,parent,doc) VALUES(?,?,?)",
            params![blueprint.name, parent, document],
        )?
    } else {
        tx.execute(
            "UPDATE gcp_telco_blueprints SET doc=? WHERE name=?",
            params![document, name],
        )?
    })?;
    let reply = serde_json::to_value(&blueprint)?;
    if call.key() == APPROVE {
        blueprint.name = format!("{name}@{}", blueprint.revision);
        one(tx.execute(
            "INSERT INTO gcp_telco_revisions(blueprint,revision,doc) VALUES(?,?,?)",
            params![name, blueprint.revision, go_json(&blueprint)?.into_bytes()],
        )?)?;
    }
    Ok(reply)
}

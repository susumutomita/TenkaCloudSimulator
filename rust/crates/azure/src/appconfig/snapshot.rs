//! Snapshots: immutable copies of key-values, which end some time after they
//! are archived.
use super::{
    VERSION,
    key_value::{member, tags},
    moment::http_date,
    problem::{Result, invalid},
    request::{Answer, Call, query},
    store::{CONTENT, Snapshot, one},
};
use crate::dataplane::{Shape, encode, object};
use http::{HeaderName, StatusCode, header};
use rusqlite::params;
use serde_json::{Value, json};
use tenka_sim_rules::azure::appconfig::{
    Refusal,
    filter::Filter,
    snapshot::{Capture, Draft, MAX_COUNT, Selection, change, cost, status},
    text,
};

const FIELDS: &[&str] = &[
    "name",
    "status",
    "filters",
    "composition_type",
    "created",
    "expires",
    "retention_period",
    "size",
    "items_count",
    "tags",
    "description",
    "etag",
];

/// The service sets the first seven members; the official clients send null.
const BODY: &[(&str, Shape<'_>)] = &[
    ("name", Shape::Text),
    ("status", Shape::Text),
    ("created", Shape::Text),
    ("expires", Shape::Text),
    ("etag", Shape::Text),
    ("size", Shape::Integer),
    ("items_count", Shape::Integer),
    (
        "filters",
        Shape::List(&Shape::Object(&[
            ("key", Shape::Text),
            ("label", Shape::Text),
            ("tags", Shape::List(&Shape::Text)),
        ])),
    ),
    ("composition_type", Shape::Text),
    ("retention_period", Shape::Integer),
    ("tags", Shape::Map(&Shape::Text)),
    ("description", Shape::Text),
];

/// The query that names a snapshot.
fn address(name: &str) -> String {
    query([
        ("api-version", VERSION.as_bytes()),
        ("snapshot", name.as_bytes()),
    ])
}

impl Call<'_> {
    fn describe(&self, status: StatusCode, s: &Snapshot) -> Result<Answer> {
        let fields = self.selected(FIELDS)?;
        Ok(Answer {
            status,
            kind: "snapshot",
            body: Some(fields.of(s.wire())),
            headers: vec![
                (header::ETAG, format!("\"{}\"", s.etag)),
                (header::LAST_MODIFIED, http_date(s.modified)),
                (
                    header::LINK,
                    format!("</kv?{}>; rel=\"items\"", address(&s.name)),
                ),
            ],
        })
    }
}

pub fn list(call: &Call<'_>) -> Result<Answer> {
    let filter = |name| {
        let wanted = match call.param(name) {
            b"" => b"*",
            value => value,
        };
        Filter::parse(name, wanted, false)
    };
    let (names, states) = (filter("name")?, filter("status")?);
    let fields = call.selected(FIELDS)?;
    let [after] = call.after()?.unwrap_or_default();
    // A store has at most one page of snapshots.
    let items = call
        .snapshots("name>? ORDER BY name", &after)?
        .iter()
        .filter(|s| names.matches(&s.name) && states.matches(status(s.expires)))
        .map(|s| fields.of(s.wire()))
        .collect();
    call.page("snapshotset", "/snapshots", items, None)
}

pub fn get(call: &Call<'_>) -> Result<Answer> {
    let s = call.snapshot(&call.target.name)?;
    call.conditional(call.describe(StatusCode::OK, &s)?, &s.etag)
}

fn selection(filter: &mut Value) -> Selection {
    // A null in the place of a text is the empty text.
    let tags = match filter["tags"].take() {
        Value::Array(list) => list
            .into_iter()
            .map(|tag| tag.as_str().unwrap_or_default().to_owned())
            .collect(),
        _ => Vec::new(),
    };
    Selection {
        key: member(filter, "key").unwrap_or_default(),
        label: member(filter, "label"),
        tags,
    }
}

/// Copy the key-values at once, so that the snapshot is ready in the response,
/// and the operation that a client waits for has succeeded.
pub fn create(call: &Call<'_>) -> Result<Answer> {
    if call.target.name.is_empty() {
        return Err(Refusal::NotFound.into());
    }
    let name = text("name", &call.target.name)?;
    let mut body = object(call.http.body(), BODY).map_err(|text| invalid("entity", text))?;
    let old = call.snapshots("name=?", name)?.pop();
    call.condition(old.as_ref().map(|s| s.etag.as_str()))?;
    if old.is_some() {
        return Err(Refusal::Exists.into());
    }
    let draft = Draft {
        filters: body["filters"]
            .as_array_mut()
            .map(|list| list.iter_mut().map(selection).collect())
            .unwrap_or_default(),
        composition: member(&mut body, "composition_type"),
        retention: body["retention_period"].as_i64(),
        tags: tags(&mut body)?,
        description: member(&mut body, "description"),
    };
    let s = capture(call, name, draft)?;
    let mut answer = call.describe(StatusCode::CREATED, &s)?;
    answer.headers.push((
        HeaderName::from_static("operation-location"),
        format!("{}/operations?{}", call.target.base, address(name)),
    ));
    Ok(answer)
}

/// Store the snapshot with the key-values that its filters select.
fn capture(call: &Call<'_>, name: &str, draft: Draft) -> Result<Snapshot> {
    let (composition, retention) = draft.check(call.free)?;
    let etag = call.etag()?;
    call.room(
        "SELECT count(*) FROM azure_appconfig_snapshots WHERE store=?",
        MAX_COUNT,
    )?;
    let mut chosen = Capture::new(composition);
    for (number, filter) in draft.filters.iter().enumerate() {
        let matcher = chosen.matcher(number, filter)?;
        call.scan(call.current(), "key,label", |kv| {
            if matcher.matches(&kv) {
                chosen.add(&kv);
            }
            Ok(true)
        })?;
    }
    let (items, size) = chosen.measure()?;
    let filters = draft.filters.iter().map(|f| {
        let mut out = json!({"key": f.key, "label": f.label});
        if !f.tags.is_empty() {
            out["tags"] = json!(f.tags);
        }
        out
    });
    let mut s = Snapshot {
        seq: 0,
        name: name.into(),
        etag,
        created: call.now,
        modified: call.now,
        expires: None,
        retention,
        size,
        items,
        composition: composition.name().into(),
        filters: filters.collect(),
        tags: json!(draft.tags),
        description: draft.description,
    };
    let (filters, tags) = (encode(&s.filters), encode(&s.tags));
    let description = s.description.as_ref().map_or(0, String::len);
    let about = name.len() + filters.len() + tags.len() + description;
    one(call.tx.execute(
        "INSERT INTO azure_appconfig_snapshots(store,name,etag,created,modified,retention,size,items,cost,composition,filters,tags,description)
         VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
        params![
            call.store,
            s.name,
            s.etag,
            s.created,
            s.modified,
            s.retention,
            s.size,
            s.items,
            cost(items, size, about),
            s.composition,
            filters,
            tags,
            s.description
        ],
    )?)?;
    s.seq = call.tx.last_insert_rowid();
    call.tx.execute(
        &format!(
            "INSERT INTO azure_appconfig_snapshot_items(snapshot,{CONTENT}) SELECT ?,{CONTENT}
             FROM azure_appconfig_revisions WHERE etag IN (SELECT value FROM json_each(?))"
        ),
        params![s.seq, encode(&json!(chosen.etags()))],
    )?;
    call.within_budget()?;
    Ok(s)
}

/// Archive a snapshot, which sets its end, or take that back.
pub fn update(call: &Call<'_>) -> Result<Answer> {
    let mut s = call.snapshot(&call.target.name)?;
    call.condition(Some(&s.etag))?;
    let mut body = object(call.http.body(), &[("status", Shape::Text)])
        .map_err(|text| invalid("entity", text))?;
    let wanted = member(&mut body, "status").unwrap_or_default();
    if let Some(expires) = change(&wanted, s.expires, s.retention, call.now)? {
        (s.etag, s.modified, s.expires) = (call.etag()?, call.now, expires);
        one(call.tx.execute(
            "UPDATE azure_appconfig_snapshots SET etag=?,modified=?,expires=? WHERE seq=?",
            params![s.etag, s.modified, s.expires, s.seq],
        )?)?;
    }
    call.describe(StatusCode::OK, &s)
}

pub fn operation(call: &Call<'_>) -> Result<Answer> {
    let s = call.snapshot(call.param("snapshot"))?;
    Ok(Answer {
        status: StatusCode::OK,
        kind: "operation",
        body: Some(json!({"id": s.seq.to_string(), "status": "Succeeded", "error": null})),
        headers: Vec::new(),
    })
}

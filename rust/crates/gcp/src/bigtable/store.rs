//! Instances with their clusters, app profiles and tables are stored under
//! their names without the project. An operation is stored with its result,
//! because it ends in the transaction that starts it.
use super::Call;
use crate::front::{Result, empty, wrong};
use crate::retention::History;
use crate::{PROJECT, moment};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Serialize, de::DeserializeOwned};
use serde_json::{Map, Value, json};
use tenka_sim_core::id::random_text;
use tenka_sim_rules::gcp::bigtable::{
    admin::{AppProfile, Cluster, Instance},
    exhausted, exists, missing,
    table::Table,
};

/// The resources in a page of a list, also the default.
const MAX_PAGE: usize = 100;
/// The kept operations.
const MAX_OPERATIONS: u32 = 500;

/// The API message of one kind of resource.
pub trait Resource: Serialize + DeserializeOwned {
    const KIND: &'static str;
    /// The most of them in the project or in an instance. Bigtable allows 1,000
    /// tables and 2,000 app profiles in an instance.
    const MOST: usize;
    /// The message in a reply, with its output-only members.
    fn named(self, name: String) -> Self;
}

macro_rules! resources {
    ($($message:ident $kind:literal $most:literal;)+) => {$(
        impl Resource for $message {
            const KIND: &'static str = $kind;
            const MOST: usize = $most;
            fn named(self, name: String) -> Self {
                $message::named(self, name)
            }
        }
    )+};
}
resources! {
    Instance "instances" 20;
    Cluster "clusters" 20;
    AppProfile "appProfiles" 100;
    Table "tables" 100;
}

/// A stored message.
pub struct Stored<T> {
    pub seq: i64,
    pub name: String,
    pub spec: T,
}

/// The API name of a resource.
pub fn full(name: &str) -> String {
    format!("projects/{PROJECT}/{name}")
}

/// Reads a stored text. The rules of a table nest deeper than serde_json reads
/// without being asked to; their size bounds them.
fn read<T: DeserializeOwned>(text: &str) -> Result<T> {
    let mut reader = serde_json::Deserializer::from_str(text);
    reader.disable_recursion_limit();
    Ok(T::deserialize(&mut reader)?)
}

pub fn find<T: Resource>(tx: &Transaction<'_>, name: &str) -> Result<Stored<T>> {
    let found: Option<(i64, String)> = tx
        .query_row(
            "SELECT seq, spec FROM gcp_bigtable_resources WHERE project=? AND name=?",
            [PROJECT.get(), name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    let (seq, spec) = found.ok_or_else(|| missing(&full(name)))?;
    Ok(Stored {
        seq,
        name: name.into(),
        spec: read(&spec)?,
    })
}

/// Resources of one parent, or of every parent if that is 0, in the order of
/// their names.
pub fn list<T: Resource>(
    tx: &Transaction<'_>,
    parent: i64,
    after: &str,
    limit: usize,
) -> Result<Vec<Stored<T>>> {
    let mut rows = tx.prepare(
        "SELECT seq, name, spec FROM gcp_bigtable_resources WHERE project=?1 AND kind=?2 AND (?3=0 OR parent=?3) AND name>?4 ORDER BY name LIMIT ?5",
    )?;
    let found = rows.query_map(
        params![PROJECT, T::KIND, parent, after, limit as i64],
        |r| Ok((r.get(0)?, r.get(1)?, r.get::<_, String>(2)?)),
    )?;
    found
        .map(|row| {
            let (seq, name, spec) = row?;
            Ok(Stored {
                seq,
                name,
                spec: read(&spec)?,
            })
        })
        .collect()
}

/// All resources of one parent.
pub fn children<T: Resource>(tx: &Transaction<'_>, parent: i64) -> Result<Vec<Stored<T>>> {
    list(tx, parent, "", T::MOST)
}

/// Stores a new resource below parent, or an instance if that is 0.
pub fn insert<T: Resource>(
    tx: &Transaction<'_>,
    parent: i64,
    name: String,
    spec: T,
) -> Result<Stored<T>> {
    let (stored, taken): (usize, bool) = tx.query_row(
        "SELECT count(*), coalesce(sum(name=?1), 0) FROM gcp_bigtable_resources WHERE project=?2 AND kind=?3 AND (?4=0 OR parent=?4)",
        params![name, PROJECT, T::KIND, parent],
        |r| Ok((r.get::<_, i64>(0)?.unsigned_abs() as usize, r.get(1)?)),
    )?;
    if taken {
        return Err(exists(&full(&name)).into());
    }
    if stored >= T::MOST {
        return Err(exhausted(format!(
            "The simulator stores at most {} {} here. Delete one first.",
            T::MOST,
            T::KIND
        ))
        .into());
    }
    let seq = tx.query_row(
        "INSERT INTO gcp_bigtable_resources(project, parent, kind, name, spec) VALUES(?,nullif(?,0),?,?,?) RETURNING seq",
        params![PROJECT, parent, T::KIND, name, serde_json::to_string(&spec)?],
        |r| r.get(0),
    )?;
    Ok(Stored { seq, name, spec })
}

pub fn update<T: Resource>(tx: &Transaction<'_>, changed: &Stored<T>) -> Result<()> {
    tx.execute(
        "UPDATE gcp_bigtable_resources SET spec=? WHERE seq=?",
        params![serde_json::to_string(&changed.spec)?, changed.seq],
    )?;
    Ok(())
}

pub fn remove(tx: &Transaction<'_>, seq: i64) -> Result<Value> {
    tx.execute("DELETE FROM gcp_bigtable_resources WHERE seq=?", [seq])?;
    Ok(empty())
}

impl<T: Resource> Stored<T> {
    /// The message in a reply.
    pub fn shown(self) -> Result<Value> {
        Ok(serde_json::to_value(self.spec.named(full(&self.name)))?)
    }
}

/// A position in one list. Its token holds the last returned key; the reader is
/// the owner, so a changed token shows nothing new.
pub struct Page {
    pub size: usize,
    list: String,
    pub after: String,
}

impl Page {
    pub fn of(call: &Call<'_>, kind: &str) -> Result<Self> {
        let mut page = Self {
            size: MAX_PAGE,
            list: format!("{}/{kind}\n", call.name),
            after: String::new(),
        };
        let text = call.parameter("pageSize");
        if !text.is_empty() {
            let size = text.parse::<i32>().ok();
            let size = size
                .and_then(|n| usize::try_from(n).ok())
                .ok_or_else(|| wrong("Invalid pageSize."))?;
            if size > 0 {
                page.size = size.min(MAX_PAGE);
            }
        }
        let token = call.parameter("pageToken");
        if !token.is_empty() {
            let raw = URL_SAFE_NO_PAD.decode(token).ok();
            let text = raw.and_then(|raw| String::from_utf8(raw).ok());
            page.after = text
                .as_ref()
                .and_then(|text| text.strip_prefix(&page.list))
                .filter(|key| !key.is_empty())
                .ok_or_else(|| wrong("Invalid page token for this list."))?
                .into();
        }
        Ok(page)
    }

    /// Everything on one page, for a list that Bigtable does not divide.
    pub fn whole() -> Self {
        Self {
            size: 1 << 10,
            list: String::new(),
            after: String::new(),
        }
    }

    fn token(&self, key: &str) -> Value {
        URL_SAFE_NO_PAD.encode(format!("{}{key}", self.list)).into()
    }
}

/// The reply of a list with one page of the resources of the instance in the
/// path. The reference allows "-" for every instance in the lists of clusters
/// and app profiles.
pub fn list_page<T: Resource>(
    call: &Call<'_>,
    page: &Page,
    shown: fn(Stored<T>) -> Result<Value>,
) -> Result<Value> {
    let every = call.name.is_empty() || call.name == "instances/-" && T::KIND != Table::KIND;
    let parent = if every {
        0
    } else {
        find::<Instance>(call.tx, &call.name)?.seq
    };
    let mut found = list::<T>(call.tx, parent, &page.after, page.size + 1)?;
    let mut reply = Map::new();
    if found.len() > page.size {
        found.truncate(page.size);
        if let Some(last) = found.last() {
            reply.insert("nextPageToken".into(), page.token(&last.name));
        }
    }
    let items = found.into_iter().map(shown).collect::<Result<Vec<_>>>()?;
    reply.insert(T::KIND.into(), items.into());
    Ok(reply.into())
}

/// A message in a google.protobuf.Any.
fn typed(kind: &str, mut message: Value) -> Value {
    message["@type"] = format!("type.googleapis.com/google.bigtable.admin.v2.{kind}").into();
    message
}

pub fn stamp(call: &Call<'_>) -> String {
    let text = moment::sortable(call.host.unix_nanos());
    format!("{}Z", &text[..text.len() - "000Z".len()])
}

/// The metadata of most operations. The work is over when the request is
/// answered.
pub fn times(call: &Call<'_>, request: Value) -> Value {
    let now = stamp(call);
    json!({"originalRequest": request, "requestTime": now, "finishTime": now})
}

/// Records an operation that has changed a resource. Its kind is the name of
/// the response message.
pub fn finish<T: Resource>(
    call: &Call<'_>,
    changed: Stored<T>,
    kind: &str,
    metadata_kind: &str,
    metadata: Value,
) -> Result<Value> {
    let instance: Vec<&str> = changed.name.split('/').take(2).collect();
    let id = random_text(call.host)?.to_lowercase();
    let name = format!("operations/{}/operations/{id}", full(&instance.join("/")));
    let body = json!({
        "name": name, "done": true, "metadata": typed(metadata_kind, metadata),
        "response": typed(kind, changed.shown()?),
    });
    call.tx.execute(
        "INSERT INTO gcp_bigtable_operations(project, name, body) VALUES(?,?,?)",
        params![PROJECT, name, body.to_string()],
    )?;
    History::Bigtable.newest(call.tx, PROJECT.get(), MAX_OPERATIONS)?;
    Ok(body)
}

pub fn get_operation(call: &Call<'_>) -> Result<Value> {
    let name = format!("operations/{}", full(&call.name));
    let body: Option<String> = call
        .tx
        .query_row(
            "SELECT body FROM gcp_bigtable_operations WHERE project=? AND name=?",
            [PROJECT.get(), &name],
            |r| r.get(0),
        )
        .optional()?;
    read(&body.ok_or_else(|| missing(&name))?)
}

pub fn list_operations(call: &Call<'_>) -> Result<Value> {
    let page = Page::of(call, "operations")?;
    let mut rows = call.tx.prepare(
        "SELECT seq, body FROM gcp_bigtable_operations WHERE project=?1 AND (?2='' OR seq<?2) ORDER BY seq DESC LIMIT ?3",
    )?;
    let found = rows
        .query_map(params![PROJECT, page.after, page.size as i64 + 1], |r| {
            Ok((r.get(0)?, r.get(1)?))
        })?
        .collect::<rusqlite::Result<Vec<(i64, String)>>>()?;
    let mut reply = Map::new();
    if found.len() > page.size {
        let last = found[page.size - 1].0;
        reply.insert("nextPageToken".into(), page.token(&last.to_string()));
    }
    let bodies = found.iter().take(page.size).map(|(_, body)| read(body));
    let items: Vec<Value> = bodies.collect::<Result<_>>()?;
    reply.insert("operations".into(), items.into());
    Ok(reply.into())
}

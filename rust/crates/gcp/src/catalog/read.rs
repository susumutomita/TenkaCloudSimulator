//! Resources and their lists.
use super::{
    Map, Result,
    call::Call,
    hooks, internal, invalid, missing,
    model::Property,
    spec::{Collection, Kind},
    store::{self, Row},
};
use crate::PROJECT;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::Transaction;
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::Value;
use tenka_sim_rules::gcp::catalog as rules;

/// Every output-only field takes its official default, such as the kind
/// `compute#disk`.
pub(super) fn defaults(schema: &Property, document: &mut Map) {
    for (name, p) in schema.all() {
        if p.read_only && !p.default.is_empty() {
            document.insert(name.into(), p.default.as_str().into());
        }
    }
}

/// Leave out what only the full view shows. An operation keeps the basic view.
pub(super) fn project(call: &Call<'_>, c: &Collection, document: &mut Map) {
    if call.bound.kind == Kind::Get && call.text("view") == "FULL" {
        return;
    }
    for field in &c.full_view_fields {
        document.remove(field);
    }
}

#[derive(Serialize, Deserialize)]
struct After {
    p: String,
    k: String,
    a: i64,
}

#[derive(Serialize, Deserialize)]
struct AfterName {
    p: String,
    k: String,
    name: String,
}

fn encode(cursor: &impl Serialize) -> String {
    URL_SAFE_NO_PAD.encode(serde_json::to_vec(cursor).unwrap_or_default())
}

fn decode<T: DeserializeOwned>(token: &str) -> Result<T> {
    URL_SAFE_NO_PAD
        .decode(token)
        .ok()
        .and_then(|bytes| serde_json::from_slice(&bytes).ok())
        .ok_or_else(|| invalid("Invalid page token."))
}

pub(super) struct Page<'a> {
    parent: &'a str,
    kind: &'a str,
    pub size: i64,
    pub after: i64,
}

impl Page<'_> {
    /// Take the items of this page. The second value is the next page's token.
    pub fn take<T>(&self, size: Option<i64>, rows: Vec<(i64, T)>) -> (Vec<T>, Option<String>) {
        let size = size.map_or(rows.len(), |n| n as usize);
        let next = (rows.len() > size).then(|| {
            encode(&After {
                p: self.parent.into(),
                k: self.kind.into(),
                a: rows[size - 1].0,
            })
        });
        (rows.into_iter().take(size).map(|r| r.1).collect(), next)
    }
}

impl Call<'_> {
    /// The resource of the path in the collection of the method.
    pub fn named_target(&mut self, tx: &Transaction<'_>) -> Result<Row> {
        let row = self
            .lookup(tx, &self.path)?
            .filter(|row| row.collection == self.bound.collection)
            .ok_or_else(|| missing(format!("Resource '{}' was not found.", self.path)))?;
        self.target.clone_from(&row.name);
        Ok(row)
    }

    pub fn lookup(&self, tx: &Transaction<'_>, name: &str) -> Result<Option<Row>> {
        store::find(tx, self.service.name(), name)
    }

    fn shown(&self, tx: &Transaction<'_>, c: &Collection, mut row: Row) -> Result<Value> {
        project(self, c, &mut row.document);
        if c.hooks.derive.is_some() {
            hooks::derive(self, tx, &mut row)?;
        }
        Ok(row.document.into())
    }

    pub fn get(&mut self, tx: &Transaction<'_>) -> Result<Value> {
        let row = self.named_target(tx)?;
        self.shown(tx, self.collection()?, row)
    }

    /// The parent of a collection path has to exist.
    pub fn parent(&self, tx: &Transaction<'_>, c: &Collection, path: &str) -> Result<()> {
        let bad = || invalid(format!("Parent {path:?} is not a valid {} parent.", c.id));
        let parent = if c.implicit.is_empty() {
            path
        } else {
            self.stored_parent(c, path).ok_or_else(bad)?
        };
        if c.parent.is_empty() {
            return if parent == self.root() {
                Ok(())
            } else {
                Err(bad())
            };
        }
        let row = self
            .lookup(tx, parent)?
            .ok_or_else(|| missing(format!("Resource '{parent}' was not found.")))?;
        if row.collection != c.parent {
            return Err(missing(format!(
                "Parent '{parent}' is not a {} resource.",
                c.parent
            )));
        }
        Ok(())
    }

    /// The stored resource above a segment that is not stored.
    fn stored_parent<'p>(&self, c: &Collection, path: &'p str) -> Option<&'p str> {
        let (rest, id) = path.rsplit_once('/')?;
        let (parent, segment) = rest.rsplit_once('/')?;
        (segment == c.implicit && parent.contains('/') && c.valid_implicit(id)).then_some(parent)
    }

    pub fn unfiltered(&self, by_name: bool) -> Result<()> {
        for name in ["filter", "orderBy"] {
            let value = self.text(name);
            if !value.is_empty() && !(by_name && name == "orderBy" && value == "name") {
                return Err(invalid(format!(
                    "Parameter {name:?} is not supported by the simulator."
                )));
            }
        }
        Ok(())
    }

    /// `pageSize`, or `maxResults` at Compute Engine, and `pageToken`.
    pub fn page<'p>(&self, parent: &'p str, kind: &'p str) -> Result<Page<'p>> {
        let mut page = Page {
            parent,
            kind,
            size: rules::PAGE,
            after: 0,
        };
        for key in ["pageSize", "maxResults"] {
            match self.params.get(key).and_then(Value::as_i64) {
                Some(n) if n < 0 => {
                    return Err(invalid(format!("{key} must not be negative.")));
                }
                Some(n) if n > 0 => page.size = n.min(rules::LARGEST_PAGE),
                _ => {}
            }
        }
        let token = self.text("pageToken");
        if !token.is_empty() {
            let after: After = decode(token)?;
            if after.p != parent || after.k != kind {
                return Err(invalid("Invalid page token."));
            }
            page.after = after.a;
        }
        Ok(page)
    }

    fn name_page(
        &self,
        mut rows: Vec<Row>,
        parent: &str,
        kind: &str,
    ) -> Result<(Vec<Row>, Option<String>)> {
        let size = self
            .params
            .get("maxResults")
            .and_then(Value::as_i64)
            .unwrap_or_default();
        if !(0..=rules::NAME_PAGE).contains(&size) {
            return Err(invalid("maxResults must be between 0 and 500."));
        }
        let size = if size == 0 { rules::NAME_PAGE } else { size } as usize;
        let token = self.text("pageToken");
        rows.sort_by(|a, b| a.id.cmp(&b.id));
        if !token.is_empty() {
            let after: AfterName = decode(token)?;
            if after.p != parent || after.k != kind || !rules::resource_id(&after.name) {
                return Err(invalid("Invalid page token."));
            }
            rows.retain(|row| row.id > after.name);
        }
        let next = (rows.len() > size).then(|| {
            encode(&AfterName {
                p: parent.into(),
                k: kind.into(),
                name: rows[size - 1].id.clone(),
            })
        });
        rows.truncate(size);
        Ok((rows, next))
    }

    pub fn list(&self, tx: &Transaction<'_>) -> Result<Value> {
        let c = self.collection()?;
        let parent = self
            .path
            .strip_suffix(self.segment())
            .and_then(|p| p.strip_suffix('/'))
            .ok_or_else(|| invalid(format!("The list path must name the {} collection.", c.id)))?;
        self.unfiltered(c.name_ordered_pages)?;
        self.parent(tx, c, parent)?;
        let api = self.service.name();
        let rows = if self.location == "-" {
            // The database may hold resources of another project.
            let ours = format!("projects/{PROJECT}/");
            let mut rows = store::collection(tx, api, &c.id)?;
            rows.retain(|row| row.name.starts_with(&ours));
            rows
        } else {
            store::children(tx, api, parent, &c.id)?
        };
        let (rows, next) = if c.name_ordered_pages {
            self.name_page(rows, parent, &c.id)?
        } else {
            let page = self.page(parent, &c.id)?;
            let rows = rows
                .into_iter()
                .filter(|row| row.seq > page.after)
                .map(|row| (row.seq, row))
                .collect();
            page.take(Some(page.size), rows)
        };
        let items = rows
            .into_iter()
            .map(|row| self.shown(tx, c, row))
            .collect::<Result<Vec<_>>>()?;
        self.answer_list(&c.schema, items, next)
    }

    /// The response of a list with these items in the field for its schema.
    pub fn answer_list(
        &self,
        schema: &str,
        items: Vec<Value>,
        next: Option<String>,
    ) -> Result<Value> {
        let response = self
            .service
            .schema(&self.method.response)
            .ok_or_else(internal)?;
        let mut out = Map::new();
        defaults(response, &mut out);
        if self.flat() && response.property("selfLink").is_some() {
            out.insert("selfLink".into(), self.link(&self.path).into());
        }
        for field in response.lists(schema) {
            out.insert(field.into(), items.clone().into());
        }
        if let Some(next) = next {
            out.insert("nextPageToken".into(), next.into());
        }
        Ok(out.into())
    }
}

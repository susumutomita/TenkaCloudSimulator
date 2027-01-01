//! The rows of objects and their versions.
use super::{Call, Failure, Outcome, Result, ok};
use crate::dataplane::encode;
use rusqlite::{Params, Row, params};
use serde_json::{Value, json};
use tenka_sim_core::id::random_hex;
use tenka_sim_rules::azure::keyvault::{self as rules, Kind, Settings};

/// One version of a secret or a key, without its value or private key.
pub(super) struct Entry {
    pub object: i64,
    seq: i64,
    pub name: String,
    pub version: String,
    /// When the object was deleted, and when it is purged.
    pub deleted: Option<(i64, i64)>,
    pub settings: Settings,
    created: i64,
    updated: i64,
    /// The public part of a key as a JSON Web Key.
    pub public: Value,
}

const SELECT: &str = "SELECT o.id,v.seq,o.name,v.version,o.deleted,o.purge,v.enabled,v.nbf,v.exp,
    v.created,v.updated,v.content_type,v.operations,v.tags,v.public
    FROM azure_keyvault_objects o JOIN azure_keyvault_versions v ON v.object=o.id
    WHERE o.vault=?1 AND o.kind=?2 AND ";
/// The version with the highest number is the latest one.
const LATEST: &str = "v.seq=(SELECT max(seq) FROM azure_keyvault_versions WHERE object=o.id)";

impl Entry {
    fn read(row: &Row<'_>) -> Result<Self> {
        let deleted: Option<i64> = row.get(4)?;
        Ok(Self {
            object: row.get(0)?,
            seq: row.get(1)?,
            name: row.get(2)?,
            version: row.get(3)?,
            deleted: deleted
                .map(|at| Ok::<_, rusqlite::Error>((at, row.get(5)?)))
                .transpose()?,
            settings: Settings {
                enabled: row.get(6)?,
                nbf: row.get(7)?,
                exp: row.get(8)?,
                content_type: row.get(11)?,
                operations: serde_json::from_str(&row.get::<_, String>(12)?)?,
                tags: serde_json::from_str(&row.get::<_, String>(13)?)?,
            },
            created: row.get(9)?,
            updated: row.get(10)?,
            public: serde_json::from_str(&row.get::<_, String>(14)?)?,
        })
    }
}

fn one(rows: usize) -> Result<()> {
    if rows == 1 {
        Ok(())
    } else {
        Err(Failure::Internal)
    }
}

/// The settings as they are stored, with their part of the size.
struct Stored {
    operations: String,
    tags: String,
    size: usize,
}

impl Stored {
    fn new(settings: &Settings, public: &Value) -> Self {
        let tags = encode(&json!(settings.tags));
        let size = rules::size(
            settings.content_type.as_deref(),
            tags.len(),
            encode(public).len(),
        );
        Self {
            operations: encode(&json!(settings.operations)),
            tags,
            size,
        }
    }
}

impl Call<'_> {
    pub fn kind(&self) -> Kind {
        self.asked.target.kind
    }

    fn entries(&self, end: &str, more: impl Params) -> Result<Vec<Entry>> {
        let mut stmt = self.tx.prepare(&format!("{SELECT}{end}"))?;
        let mut rows = stmt.query(more)?;
        let mut out = Vec::new();
        while let Some(row) = rows.next()? {
            out.push(Entry::read(row)?);
        }
        Ok(out)
    }

    /// The version that the request names, or the latest one. The object must
    /// be deleted, or must not be.
    pub fn find(&self, deleted: bool) -> Result<Entry> {
        let (key, kind) = (&self.vault.key, self.kind());
        let (name, version) = (&self.asked.target.name, &self.asked.target.version);
        let object = "o.name=?3 AND (o.deleted IS NOT NULL)=?4 AND ";
        let found = if version.is_empty() {
            self.entries(
                &format!("{object}{LATEST}"),
                params![key, kind.name(), name, deleted],
            )?
        } else {
            self.entries(
                &format!("{object}v.version=?5"),
                params![key, kind.name(), name, deleted, version],
            )?
        };
        found
            .into_iter()
            .next()
            .ok_or_else(|| kind.missing(deleted).into())
    }

    /// The secret value or the private key of a version. It is not encrypted.
    pub fn material(&self, entry: &Entry) -> Result<Vec<u8>> {
        Ok(self.tx.query_row(
            "SELECT material FROM azure_keyvault_versions WHERE seq=?",
            [entry.seq],
            |row| row.get(0),
        )?)
    }

    /// Where a new version goes: the object with this name, or none for a new
    /// object.
    pub fn room(&self) -> Result<Option<i64>> {
        let (key, kind) = (&self.vault.key, self.kind());
        let found = self.entries(
            &format!("o.name=?3 AND {LATEST}"),
            params![key, kind.name(), self.asked.target.name],
        )?;
        let Some(entry) = found.first() else {
            let count = self.tx.query_row(
                "SELECT count(*) FROM azure_keyvault_objects WHERE vault=? AND kind=?",
                params![key, kind.name()],
                |row| row.get(0),
            )?;
            kind.object_fits(count)?;
            return Ok(None);
        };
        if entry.deleted.is_some() {
            return Err(rules::recoverable().into());
        }
        let count = self.tx.query_row(
            "SELECT count(*) FROM azure_keyvault_versions WHERE object=?",
            [entry.object],
            |row| row.get(0),
        )?;
        rules::version_fits(count)?;
        Ok(Some(entry.object))
    }

    /// Store a new version, which is then the latest one.
    pub fn add(
        &self,
        object: Option<i64>,
        settings: Settings,
        public: Value,
        material: &[u8],
    ) -> Result<Entry> {
        let object = match object {
            Some(object) => object,
            None => {
                one(self.tx.execute(
                    "INSERT INTO azure_keyvault_objects(vault,kind,name) VALUES(?,?,?)",
                    params![self.vault.key, self.kind().name(), self.asked.target.name],
                )?)?;
                self.tx.last_insert_rowid()
            }
        };
        let now = self.asked.now;
        let version = random_hex::<16>(self.asked.host).map_err(|_| Failure::Internal)?;
        let stored = Stored::new(&settings, &public);
        one(self.tx.execute(
            "INSERT INTO azure_keyvault_versions(object,size,version,enabled,nbf,exp,created,updated,
             content_type,operations,tags,public,material) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
            params![
                object,
                (material.len() + stored.size) as i64,
                version,
                settings.enabled,
                settings.nbf,
                settings.exp,
                now,
                now,
                settings.content_type,
                stored.operations,
                stored.tags,
                encode(&public),
                material
            ],
        )?)?;
        let seq = self.tx.last_insert_rowid();
        // The object keeps the letter case of its first name.
        let name = self.tx.query_row(
            "SELECT name FROM azure_keyvault_objects WHERE id=?",
            [object],
            |row| row.get(0),
        )?;
        self.within_budget()?;
        Ok(Entry {
            object,
            seq,
            name,
            version,
            deleted: None,
            settings,
            created: now,
            updated: now,
            public,
        })
    }

    /// Store the changed settings.
    pub fn save(&self, entry: &mut Entry) -> Result<()> {
        entry.updated = self.asked.now;
        let settings = &entry.settings;
        let stored = Stored::new(settings, &entry.public);
        one(self.tx.execute(
            "UPDATE azure_keyvault_versions SET size=length(material)+?,enabled=?,nbf=?,exp=?,
             updated=?,content_type=?,operations=?,tags=? WHERE seq=?",
            params![
                stored.size as i64,
                settings.enabled,
                settings.nbf,
                settings.exp,
                entry.updated,
                settings.content_type,
                stored.operations,
                stored.tags,
                entry.seq
            ],
        )?)?;
        self.within_budget()
    }

    /// The caller takes back a write that is over the budget.
    fn within_budget(&self) -> Result<()> {
        let (here, all) = self.tx.query_row(
            "SELECT coalesce(sum(v.size) FILTER (WHERE o.vault=?),0),coalesce(sum(v.size),0)
             FROM azure_keyvault_versions v JOIN azure_keyvault_objects o ON o.id=v.object",
            [&self.vault.key],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        Ok(rules::within_budget(here, all)?)
    }

    pub fn set_deleted(&self, entry: &Entry) -> Result<()> {
        let (at, purge) = entry.deleted.unzip();
        one(self.tx.execute(
            "UPDATE azure_keyvault_objects SET deleted=?,purge=? WHERE id=?",
            params![at, purge, entry.object],
        )?)
    }

    pub fn erase(&self, entry: &Entry) -> Result<()> {
        one(self.tx.execute(
            "DELETE FROM azure_keyvault_objects WHERE id=?",
            [entry.object],
        )?)
    }

    /// A version as the protocol shows it, without a secret value or a key.
    /// Lists of objects have identifiers without a version.
    pub fn describe(&self, entry: &Entry, versioned: bool) -> Value {
        let (kind, url) = (self.kind().name(), &self.vault.url);
        let (level, days) = self.vault.retention.level();
        let settings = &entry.settings;
        let mut attributes = json!({
            "enabled": settings.enabled, "created": entry.created, "updated": entry.updated,
            "recoveryLevel": level, "recoverableDays": days,
        });
        for (name, at) in [("nbf", settings.nbf), ("exp", settings.exp)] {
            if let Some(at) = at {
                attributes[name] = json!(at);
            }
        }
        let mut id = format!("{url}/{kind}/{}", entry.name);
        if versioned {
            id = format!("{id}/{}", entry.version);
        }
        let mut out = match self.kind() {
            Kind::Secrets => json!({"id": id}),
            Kind::Keys => {
                attributes["exportable"] = json!(false);
                json!({"kid": id})
            }
        };
        out["attributes"] = attributes;
        if !settings.tags.is_empty() {
            out["tags"] = json!(settings.tags);
        }
        if let Some(content_type) = &settings.content_type {
            out["contentType"] = json!(content_type);
        }
        if let Some((at, purge)) = entry.deleted {
            out["recoveryId"] = json!(format!("{url}/deleted{kind}/{}", entry.name));
            out["deletedDate"] = json!(at);
            out["scheduledPurgeDate"] = json!(purge);
        }
        out
    }

    /// The whole answer about one version: a key with its public part, a secret
    /// without its value.
    pub fn bundle(&self, entry: &Entry) -> Result<Outcome> {
        let mut out = self.describe(entry, true);
        if self.kind() == Kind::Keys {
            let mut key = entry.public.clone();
            key["kid"] = out["kid"].take();
            key["key_ops"] = json!(entry.settings.operations);
            out["key"] = key;
            out.as_object_mut().ok_or(Failure::Internal)?.remove("kid");
        }
        ok(out)
    }

    pub fn list(&self, deleted: bool) -> Result<Outcome> {
        let (size, after) = self.page()?;
        let found = self.entries(
            &format!("(o.deleted IS NOT NULL)=?3 AND {LATEST} AND o.id>?4 ORDER BY o.id LIMIT ?5"),
            params![
                self.vault.key,
                self.kind().name(),
                deleted,
                after,
                size as i64 + 1
            ],
        )?;
        let path = self.asked.target.operation.path;
        self.show_page(found, size, false, path, |entry| entry.object)
    }

    pub fn list_versions(&self) -> Result<Outcome> {
        let latest = self.find(false)?;
        let (size, after) = self.page()?;
        let found = self.entries(
            "o.id=?3 AND v.seq>?4 ORDER BY v.seq LIMIT ?5",
            params![
                self.vault.key,
                self.kind().name(),
                latest.object,
                after,
                size as i64 + 1
            ],
        )?;
        let path = format!("/{}/{}/versions", self.kind().name(), latest.name);
        self.show_page(found, size, true, &path, |entry| entry.seq)
    }

    fn asked_for(&self, name: &str) -> Option<&str> {
        let mut query = self.asked.query.iter();
        query
            .find(|(key, _)| key == name)
            .map(|(_, value)| value.as_str())
    }

    fn page(&self) -> Result<(usize, i64)> {
        let (size, after) = (self.asked_for("maxresults"), self.asked_for("$skiptoken"));
        Ok(rules::page(size, after)?)
    }

    /// `found` has one entry more than the page when another page follows. The
    /// link to it has the form of Azure, as every identifier has.
    fn show_page(
        &self,
        mut found: Vec<Entry>,
        size: usize,
        versioned: bool,
        path: &str,
        place: impl Fn(&Entry) -> i64,
    ) -> Result<Outcome> {
        let more = found.len() > size;
        found.truncate(size);
        let next = found.last().filter(|_| more).map(|last| {
            let version = self.asked_for("api-version").unwrap_or_default();
            format!(
                "{}{path}?%24skiptoken={}&api-version={version}&maxresults={size}",
                self.vault.url,
                place(last)
            )
        });
        let items = found
            .iter()
            .map(|entry| self.describe(entry, versioned))
            .collect::<Vec<_>>();
        ok(json!({"value": items, "nextLink": next}))
    }
}

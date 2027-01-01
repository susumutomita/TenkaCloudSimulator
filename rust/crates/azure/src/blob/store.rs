//! The rows of containers and blobs. What is stored is checked again when it
//! is read: a value that the service would not write is a storage failure.
use crate::OWNER;
use crate::storage::{INTERNAL, Result, date, one};
use base64::{Engine, engine::general_purpose::STANDARD};
use md5::{Digest, Md5};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id::random_hex};
use tenka_sim_rules::azure::{CURSOR_BYTES, ENV, blob as rules};

pub type Fields = BTreeMap<String, String>;

/// A storage account of the owner in a transaction of the caller.
#[derive(Clone, Copy)]
pub struct Account<'a> {
    pub(super) tx: &'a Transaction<'a>,
    pub(super) name: &'a str,
}

/// A container, or what a blob has in common with one.
#[derive(Clone, Debug)]
pub struct Entity {
    pub name: String,
    pub etag: String,
    /// Seconds since 1970.
    pub modified: i64,
    pub metadata: Fields,
}

pub(super) struct Blob {
    pub entity: Entity,
    pub media: String,
    pub md5: String,
    pub length: i64,
}

pub(super) fn stamp(seconds: i64) -> Result<String> {
    date::format(seconds).ok_or(INTERNAL)
}

pub(super) fn md5(bytes: &[u8]) -> String {
    STANDARD.encode(Md5::digest(bytes))
}

/// JSON text as it is stored and signed: markup and line separators of
/// JavaScript stand as escapes.
pub(super) fn json(value: &impl serde::Serialize) -> Result<String> {
    Ok(serde_json::to_string(value)
        .map_err(|_| INTERNAL)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}

impl Entity {
    /// A new revision.
    pub(super) fn new(host: &dyn Host, name: &str, fields: &Fields) -> Result<Self> {
        let metadata = rules::metadata(fields)?;
        rules::encoded_metadata(json(&metadata)?.len())?;
        Ok(Self {
            name: name.to_owned(),
            etag: format!("\"0x{}\"", random_hex::<16>(host).map_err(|_| INTERNAL)?),
            modified: host.unix_millis().div_euclid(1000),
            metadata,
        })
    }
    pub(super) fn encoded(&self) -> Result<String> {
        json(&self.metadata)
    }
    /// The columns name, etag, modified and metadata.
    fn read(row: &Row<'_>) -> rusqlite::Result<[String; 4]> {
        Ok([row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?])
    }
    fn stored([name, etag, modified, raw]: [String; 4]) -> Result<Self> {
        let metadata = serde_json::from_str(&raw).map_err(|_| INTERNAL)?;
        let out = Self {
            name,
            etag,
            modified: date::parse(&modified).ok_or(INTERNAL)?,
            metadata: rules::metadata(&metadata).map_err(|_| INTERNAL)?,
        };
        if !rules::stored_tag(&out.etag)
            || rules::encoded_metadata(raw.len()).is_err()
            || out.encoded()? != raw
        {
            return Err(INTERNAL);
        }
        Ok(out)
    }
}

type BlobRow = ([String; 4], String, String, i64);

impl Blob {
    fn read(row: &Row<'_>) -> rusqlite::Result<BlobRow> {
        Ok((Entity::read(row)?, row.get(4)?, row.get(5)?, row.get(6)?))
    }
    fn stored((entity, media, md5, length): BlobRow) -> Result<Self> {
        let entity = Entity::stored(entity)?;
        if !rules::stored_properties(&entity.name, &entity.etag, &media, length)
            || STANDARD.decode(&md5).map_or(true, |sum| sum.len() != 16)
        {
            return Err(INTERNAL);
        }
        Ok(Self {
            entity,
            media,
            md5,
            length,
        })
    }
    fn size(&self) -> Result<usize> {
        Ok(self.length as usize
            + self.entity.name.len()
            + self.media.len()
            + self.entity.encoded()?.len())
    }
}

const CONTAINERS: &str = "SELECT name,etag,modified,metadata
    FROM azure_blob_containers WHERE environment=? AND account=?";
const BLOBS: &str = "SELECT name,etag,modified,metadata,content_type,md5,length(body)
    FROM azure_blob_objects WHERE environment=? AND account=? AND container=?";
const PAGE: &str = "AND name>? AND substr(name,1,length(?))=? ORDER BY name LIMIT ?";

/// The checked rows of a page, and whether more follow.
fn page<T, R>(
    rows: impl Iterator<Item = rusqlite::Result<R>>,
    stored: fn(R) -> Result<T>,
    limit: i64,
) -> Result<(Vec<T>, bool)> {
    let mut items = rows.map(|row| stored(row?)).collect::<Result<Vec<_>>>()?;
    let limit = usize::try_from(limit).map_err(|_| INTERNAL)?;
    let more = items.len() > limit;
    items.truncate(limit);
    Ok((items, more))
}

impl<'a> Account<'a> {
    pub fn at(tx: &'a Transaction<'a>, name: &'a str) -> Self {
        Self { tx, name }
    }

    /// The key that signs listing markers, if the owner has the account.
    pub(super) fn cursor_key(&self) -> Result<Option<[u8; CURSOR_BYTES]>> {
        self.tx
            .query_row(
                "SELECT cursor_key FROM azure_blob_accounts WHERE environment=? AND account=? AND owner=?",
                [ENV, self.name, OWNER.get()],
                |r| r.get::<_, Vec<u8>>(0),
            )
            .optional()?
            .map(|key| key.try_into().map_err(|_| INTERNAL))
            .transpose()
    }

    pub(super) fn find_container(&self, name: &str) -> Result<Option<Entity>> {
        self.tx
            .query_row(
                &format!("{CONTAINERS} AND name=?"),
                [ENV, self.name, name],
                Entity::read,
            )
            .optional()?
            .map(Entity::stored)
            .transpose()
    }

    pub(super) fn parent(&self, name: &str) -> Result<Entity> {
        Ok(self.find_container(name)?.ok_or(rules::NO_CONTAINER)?)
    }

    pub(super) fn container_page(
        &self,
        prefix: &str,
        after: &str,
        limit: i64,
    ) -> Result<(Vec<Entity>, bool)> {
        page(
            self.tx
                .prepare(&format!("{CONTAINERS} {PAGE}"))?
                .query_map(
                    params![ENV, self.name, after, prefix, prefix, limit + 1],
                    Entity::read,
                )?,
            |row| {
                let entity = Entity::stored(row)?;
                if !rules::container_name(&entity.name) {
                    return Err(INTERNAL);
                }
                Ok(entity)
            },
            limit,
        )
    }

    pub(super) fn blob_page(
        &self,
        container: &str,
        prefix: &str,
        after: &str,
        limit: i64,
    ) -> Result<(Vec<Blob>, bool)> {
        page(
            self.tx.prepare(&format!("{BLOBS} {PAGE}"))?.query_map(
                params![ENV, self.name, container, after, prefix, prefix, limit + 1],
                Blob::read,
            )?,
            Blob::stored,
            limit,
        )
    }

    pub(super) fn create_container(
        &self,
        host: &dyn Host,
        name: &str,
        fields: &Fields,
    ) -> Result<Entity> {
        let new = Entity::new(host, name, fields)?;
        let (count, exists) = self.tx.query_row(
            "SELECT count(*),coalesce(sum(environment=? AND account=? AND name=?),0)>0 FROM azure_blob_containers",
            [ENV, self.name, name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        rules::create_container(count, exists)?;
        let raw = new.encoded()?;
        self.usage()?.admit(&rules::Write {
            bytes: name.len() + raw.len(),
            ..Default::default()
        })?;
        one(self.tx.execute(
            "INSERT INTO azure_blob_containers VALUES(?,?,?,?,?,?)",
            params![ENV, self.name, name, new.etag, stamp(new.modified)?, raw],
        )?)?;
        Ok(new)
    }

    pub(super) fn remove_container(&self, name: &str) -> Result<Entity> {
        let old = self.parent(name)?;
        self.tx.execute(
            "DELETE FROM azure_blob_objects WHERE environment=? AND account=? AND container=?",
            [ENV, self.name, name],
        )?;
        one(self.tx.execute(
            "DELETE FROM azure_blob_containers WHERE environment=? AND account=? AND name=?",
            [ENV, self.name, name],
        )?)?;
        Ok(old)
    }

    /// What the accounts of the state file store together.
    pub(super) fn usage(&self) -> Result<rules::Usage> {
        Ok(self.tx.query_row(
            "SELECT count(*),coalesce(sum(length(body)+length(CAST(metadata AS BLOB))
                +length(CAST(name AS BLOB))+length(CAST(content_type AS BLOB))),0)
                +(SELECT coalesce(sum(length(CAST(name AS BLOB))+length(CAST(metadata AS BLOB))),0)
                  FROM azure_blob_containers)
             FROM azure_blob_objects",
            [],
            |r| {
                Ok(rules::Usage {
                    blobs: r.get(0)?,
                    bytes: r.get(1)?,
                })
            },
        )?)
    }

    pub(super) fn blob(&self, container: &str, name: &str) -> Result<Option<Blob>> {
        self.tx
            .query_row(
                &format!("{BLOBS} AND name=?"),
                [ENV, self.name, container, name],
                Blob::read,
            )
            .optional()?
            .map(Blob::stored)
            .transpose()
    }

    /// The bytes of a blob, if they are still what was written.
    pub(super) fn body(&self, container: &str, blob: &Blob) -> Result<Vec<u8>> {
        let data = self.tx.query_row(
            "SELECT body FROM azure_blob_objects WHERE environment=? AND account=? AND container=? AND name=?",
            [ENV, self.name, container, &blob.entity.name],
            |r| r.get::<_, Vec<u8>>(0),
        )?;
        if data.len() as i64 != blob.length || md5(&data) != blob.md5 {
            return Err(INTERNAL);
        }
        Ok(data)
    }

    /// Write a blob in place of the one that the caller has loaded.
    pub(super) fn put_blob(
        &self,
        container: &str,
        new: &Blob,
        body: &[u8],
        old: Option<&Blob>,
    ) -> Result<()> {
        self.usage()?.admit(&rules::Write {
            blobs: i64::from(old.is_none()),
            bytes: new.size()?,
            freed: old.map_or(Ok(0), Blob::size)?,
        })?;
        let Entity {
            name,
            etag,
            modified,
            ..
        } = &new.entity;
        one(self.tx.execute(
            "INSERT INTO azure_blob_objects VALUES(?,?,?,?,?,?,?,?,?,?)
             ON CONFLICT(environment,account,container,name) DO UPDATE SET body=excluded.body,
             etag=excluded.etag,modified=excluded.modified,metadata=excluded.metadata,
             content_type=excluded.content_type,md5=excluded.md5",
            params![
                ENV,
                self.name,
                container,
                name,
                body,
                etag,
                stamp(*modified)?,
                new.entity.encoded()?,
                new.media,
                new.md5
            ],
        )?)
    }

    pub(super) fn remove_blob(&self, container: &str, name: &str) -> Result<()> {
        one(self.tx.execute(
            "DELETE FROM azure_blob_objects WHERE environment=? AND account=? AND container=? AND name=?",
            [ENV, self.name, container, name],
        )?)
    }
}

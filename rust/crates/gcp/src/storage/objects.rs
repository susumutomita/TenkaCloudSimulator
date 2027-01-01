//! Objects as they are stored: one live version of each name.
use super::{buckets::Page, *};
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, STANDARD_NO_PAD},
};
use md5::{Digest, Md5};
use rusqlite::OptionalExtension;
use serde::{Deserialize, Serialize};

pub type Metadata = BTreeMap<String, String>;

/// What a request says of an object. An upload in parts is stored with it.
#[derive(Default, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Wish {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub bucket: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub content_type: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub storage_class: String,
    #[serde(skip_serializing_if = "no_metadata")]
    pub metadata: Option<Metadata>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub crc32c: String,
    #[serde(rename = "md5Hash", skip_serializing_if = "String::is_empty")]
    pub md5: String,
}

fn no_metadata(metadata: &Option<Metadata>) -> bool {
    metadata.as_ref().is_none_or(Metadata::is_empty)
}

pub const DEFAULT_TYPE: &str = "application/octet-stream";

pub fn content_type(value: &str) -> Result {
    if value.len() > 256
        || value.contains(['\r', '\n'])
        || tenka_sim_wire::local::content_type(value).is_none()
    {
        return Err(invalid("Invalid media content type.").into());
    }
    Ok(())
}

pub fn check_metadata(entries: &Metadata) -> Result {
    Ok(metadata(entries.iter().map(|(k, v)| (&**k, &**v)))?)
}

impl Wish {
    pub const MEMBERS: &'static [&'static str] = &[
        "name",
        "bucket",
        "contentType",
        "storageClass",
        "metadata",
        "crc32c",
        "md5Hash",
    ];

    pub fn read(data: &[u8]) -> Result<Self> {
        strict::typed(strict::read(
            data,
            &strict::Rules {
                members: Self::MEMBERS,
                ..Default::default()
            },
        )?)
    }

    /// Checks the members and fills in the type.
    pub fn checked(mut self) -> Result<Self> {
        if !object_name(&self.name) {
            return Err(
                invalid("Use an exact 1–1024 byte UTF-8 object name without NUL/CR/LF.").into(),
            );
        }
        storage_class(&self.storage_class)?;
        if self.content_type.is_empty() {
            self.content_type = DEFAULT_TYPE.into();
        }
        content_type(&self.content_type)?;
        check_metadata(self.metadata.as_ref().unwrap_or(&Metadata::new()))?;
        Ok(self)
    }
}

/// The checksums that Cloud Storage gives of a content: CRC32C and MD5.
fn checksums(data: &[u8]) -> (String, String) {
    (
        STANDARD.encode(crate::message::crc32c(data).to_be_bytes()),
        STANDARD.encode(Md5::digest(data)),
    )
}

#[derive(Debug)]
pub struct Object {
    pub bucket: String,
    pub name: String,
    pub data: Vec<u8>,
    pub content_type: String,
    pub metadata: Metadata,
    pub version: Version,
    pub crc32c: String,
    pub md5: String,
    created: String,
    updated: String,
}

impl Object {
    /// An object that is not stored yet.
    pub fn new(bucket: &str, wish: Wish, data: Vec<u8>) -> Result<Self> {
        let (crc32c, md5) = checksums(&data);
        if !matches(&wish.crc32c, &crc32c) || !matches(&wish.md5, &md5) {
            return Err(mismatch());
        }
        Ok(Self {
            bucket: bucket.into(),
            name: wish.name,
            data,
            content_type: wish.content_type,
            metadata: wish.metadata.unwrap_or_default(),
            version: Version {
                generation: 0,
                metageneration: 1,
            },
            crc32c,
            md5,
            created: String::new(),
            updated: String::new(),
        })
    }

    /// Changes with the content and with the metadata.
    pub fn etag(&self) -> String {
        let Version {
            generation,
            metageneration,
        } = self.version;
        STANDARD_NO_PAD.encode(match metageneration {
            1 => generation.to_string(),
            _ => format!("{generation}/{metageneration}"),
        })
    }

    pub fn document(&self) -> Value {
        let generation = self.version.generation.to_string();
        json!({
            "kind": "storage#object", "id": format!("{}/{}/{generation}", self.bucket, self.name),
            "bucket": self.bucket, "name": self.name, "generation": generation,
            "metageneration": self.version.metageneration.to_string(),
            "contentType": self.content_type, "storageClass": "STANDARD",
            "size": self.data.len().to_string(), "crc32c": self.crc32c, "md5Hash": self.md5,
            "etag": self.etag(), "timeCreated": self.created, "updated": self.updated,
            "metadata": self.metadata
        })
    }

    /// What the object takes from the byte budget.
    pub fn size(&self) -> Result<i64> {
        Ok((self.data.len() + rest::go_json(&self.metadata)?.len()) as i64)
    }
}

/// Whether a checksum that a client may leave out is the one of the content.
pub fn matches(given: &str, sum: &str) -> bool {
    given.is_empty() || given == sum
}

pub fn mismatch() -> Fault {
    invalid("The content does not match the supplied checksum.").into()
}

/// The live object that a request names.
pub struct Wanted<'a> {
    pub bucket: &'a str,
    pub name: &'a str,
    pub condition: Condition,
    /// An older or a later generation is not stored.
    pub generation: Option<i64>,
}

impl Call<'_> {
    pub fn load(&self, bucket: &str, name: &str) -> Result<Option<Object>> {
        let row = self
            .tx
            .query_row(
                "SELECT data,content_type,metadata,generation,metageneration,crc32c,md5,created,updated
                 FROM gcp_storage_objects WHERE environment=? AND bucket=? AND name=?",
                [ENV, bucket, name],
                |r| {
                    let object = Object {
                        bucket: bucket.into(),
                        name: name.into(),
                        data: r.get(0)?,
                        content_type: r.get(1)?,
                        metadata: Metadata::new(),
                        version: Version {
                            generation: r.get(3)?,
                            metageneration: r.get(4)?,
                        },
                        crc32c: r.get(5)?,
                        md5: r.get(6)?,
                        created: r.get(7)?,
                        updated: r.get(8)?,
                    };
                    Ok((object, r.get::<_, String>(2)?))
                },
            )
            .optional()?;
        let Some((mut object, metadata)) = row else {
            return Ok(None);
        };
        object.metadata = serde_json::from_str(&metadata)?;
        let (crc32c, md5) = checksums(&object.data);
        if object.version.generation < 1
            || object.version.metageneration < 1
            || (&crc32c, &md5) != (&object.crc32c, &object.md5)
            || object.data.len() > OBJECT_BYTES
            || check_metadata(&object.metadata).is_err()
            || content_type(&object.content_type).is_err()
        {
            return Err("a stored object is damaged".into());
        }
        Ok(Some(object))
    }

    /// The object that a request reads, changes or deletes.
    pub fn object(&self, permission: &str, wanted: &Wanted) -> Result<Object> {
        self.bucket(permission, wanted.bucket)?;
        let object = self
            .load(wanted.bucket, wanted.name)?
            .filter(|o| wanted.generation.is_none_or(|n| n == o.version.generation))
            .ok_or_else(absent)?;
        wanted.condition.check(Some(object.version))?;
        Ok(object)
    }

    /// Checks that the byte budget has room for more bytes. The parts of open
    /// uploads share it. Gives the number of objects.
    pub fn reserve(&self, more: i64) -> Result<i64> {
        let (count, objects): (i64, i64) = self.tx.query_row(
            "SELECT count(*),COALESCE(SUM(length(data)+length(CAST(metadata AS BLOB))),0)
             FROM gcp_storage_objects WHERE environment=?",
            [ENV],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        let uploads: i64 = self.tx.query_row(
            "SELECT COALESCE(SUM(length(data)),0) FROM gcp_storage_uploads
             WHERE environment=? AND created>?",
            params![ENV, self.oldest_upload()],
            |r| r.get(0),
        )?;
        reserve(objects + uploads, more)?;
        Ok(count)
    }

    /// Stores an object as a new generation in the place of the live one.
    pub fn store(&self, mut object: Object, condition: Condition) -> Result<Object> {
        let live = self.load(&object.bucket, &object.name)?;
        condition.check(live.as_ref().map(|o| o.version))?;
        let before = live.as_ref().map_or(Ok(0), Object::size)?;
        let count = self.reserve(object.size()? - before)?;
        if object.data.len() > OBJECT_BYTES || live.is_none() && count >= OBJECTS {
            return Err(quota().into());
        }
        let last: i64 = self.tx.query_row(
            "SELECT next_generation FROM gcp_storage_sequence WHERE environment=?",
            [ENV],
            |r| r.get(0),
        )?;
        object.version.generation = last
            .checked_add(1)
            .filter(|n| *n > 0)
            .ok_or("the sequence of generations is damaged")?;
        one(self.tx.execute(
            "UPDATE gcp_storage_sequence SET next_generation=? WHERE environment=?",
            params![object.version.generation, ENV],
        ))?;
        object.created = self.now();
        object.updated.clone_from(&object.created);
        one(self.tx.execute(
            "INSERT INTO gcp_storage_objects(environment,bucket,name,data,content_type,metadata,
             generation,metageneration,crc32c,md5,created,updated) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
             ON CONFLICT(environment,bucket,name) DO UPDATE SET data=excluded.data,
             content_type=excluded.content_type,metadata=excluded.metadata,
             generation=excluded.generation,metageneration=excluded.metageneration,
             crc32c=excluded.crc32c,md5=excluded.md5,created=excluded.created,updated=excluded.updated",
            params![
                ENV,
                object.bucket,
                object.name,
                object.data,
                object.content_type,
                rest::go_json(&object.metadata)?,
                object.version.generation,
                object.version.metageneration,
                object.crc32c,
                object.md5,
                object.created,
                object.updated
            ],
        ))?;
        Ok(object)
    }

    /// Stores what a patch changed in a live object.
    pub fn update(&self, object: &mut Object) -> Result {
        object.version.metageneration += 1;
        object.updated = self.now();
        one(self.tx.execute(
            "UPDATE gcp_storage_objects SET content_type=?,metadata=?,metageneration=?,updated=?
             WHERE environment=? AND bucket=? AND name=?",
            params![
                object.content_type,
                rest::go_json(&object.metadata)?,
                object.version.metageneration,
                object.updated,
                ENV,
                object.bucket,
                object.name
            ],
        ))
    }
}

pub fn delete(call: &Call, wanted: &Wanted) -> Result {
    call.object("storage.objects.delete", wanted)?;
    one(call.tx.execute(
        "DELETE FROM gcp_storage_objects WHERE environment=? AND bucket=? AND name=?",
        [ENV, wanted.bucket, wanted.name],
    ))
}

pub fn list(call: &Call, bucket: &str, query: &Query) -> Result<Value> {
    call.bucket("storage.objects.list", bucket)?;
    let scope = format!("{PROJECT}/{bucket}");
    let page = Page::parse(query, "objects", &scope, call.actor)?;
    let mut statement = call.tx.prepare(
        "SELECT name FROM gcp_storage_objects WHERE environment=? AND bucket=? ORDER BY name",
    )?;
    let mut rows = statement.query([ENV, bucket])?;
    // In the order of the names all that one prefix covers come together.
    let mut entries: Vec<(String, bool)> = vec![];
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        let (key, prefix) = entry(&name, &page.token.prefix, &page.token.delimiter);
        if name.starts_with(&page.token.prefix)
            && *key > *page.token.cursor
            && entries.last().is_none_or(|(last, _)| last != key)
        {
            entries.push((key.into(), prefix));
        }
    }
    let (shown, next) = page.cut(entries, |(key, _)| key)?;
    let (mut items, mut prefixes) = (vec![], vec![]);
    for (key, prefix) in shown {
        if prefix {
            prefixes.push(key);
        } else {
            let object = call.load(bucket, &key)?;
            items.push(object.ok_or("a listed object is gone")?.document());
        }
    }
    let mut out = json!({"kind": "storage#objects", "items": items, "prefixes": prefixes});
    if let Some(next) = next {
        out["nextPageToken"] = next.into();
    }
    Ok(out)
}

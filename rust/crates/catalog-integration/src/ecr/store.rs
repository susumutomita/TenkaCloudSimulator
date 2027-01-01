//! The images of a repository. A layer is stored once for the whole
//! simulator, in parts, and each repository that has it links to it.
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use std::collections::{BTreeMap, HashMap};
use tenka_sim_aws_catalog::{
    attach::{fault, internal},
    ecr::{KIND, MODEL},
    references::Result,
    store::{self, Row, read},
};
use tenka_sim_rules::aws::ecr as rules;

#[derive(Clone, Default)]
pub(super) struct Image {
    pub id: i64,
    pub digest: String,
    pub media: String,
    pub artifact: String,
    /// Milliseconds since 1970.
    pub pushed: i64,
    pub tags: Vec<String>,
}

pub(super) enum Found {
    Image(Image, Vec<u8>),
    /// The tag is one of another image than the digest.
    Mismatch,
    Missing,
}

/// The repository with its tags, or none.
pub(super) fn known(db: &Connection, region: &str, name: &str) -> Result<Option<Row>> {
    match read::find(db, MODEL, region, KIND, "", name) {
        Ok(row) => Ok(Some(row)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(error) => Err(error.into()),
    }
}

pub(super) fn repository(db: &Connection, region: &str, account: &str, name: &str) -> Result<Row> {
    known(db, region, name)?.ok_or_else(|| {
        let message = rules::unknown_repository(name, account);
        fault("notfound", "RepositoryNotFoundException", message).into()
    })
}

/// One image by its digest, its tag or both.
pub(super) fn find(db: &Connection, repository: &str, digest: &str, tag: &str) -> Result<Found> {
    let mut digest = digest.to_owned();
    if !tag.is_empty() {
        let Some(tagged) = tagged(db, repository, tag)? else {
            return Ok(Found::Missing);
        };
        if !digest.is_empty() && digest != tagged {
            return Ok(Found::Mismatch);
        }
        digest = tagged;
    }
    let image = db
        .query_row(
            "SELECT id, digest, media, artifact, pushed, manifest FROM aws_ecr_images
             JOIN aws_ecr_manifests USING(digest) WHERE repository=? AND digest=?",
            [repository, &digest],
            |r| Ok((image(r)?, r.get(5)?)),
        )
        .optional()
        .map_err(store::Error::from)?;
    Ok(image.map_or(Found::Missing, |(image, manifest)| {
        Found::Image(image, manifest)
    }))
}

fn image(r: &rusqlite::Row<'_>) -> rusqlite::Result<Image> {
    Ok(Image {
        id: r.get(0)?,
        digest: r.get(1)?,
        media: r.get(2)?,
        artifact: r.get(3)?,
        pushed: r.get(4)?,
        tags: Vec::new(),
    })
}

pub(super) fn tagged(db: &Connection, repository: &str, tag: &str) -> Result<Option<String>> {
    Ok(db
        .query_row(
            "SELECT digest FROM aws_ecr_tags WHERE repository=? AND tag=?",
            [repository, tag],
            |r| r.get(0),
        )
        .optional()
        .map_err(store::Error::from)?)
}

fn rows<T>(
    db: &Connection,
    query: &str,
    args: impl rusqlite::Params,
    read: impl FnMut(&rusqlite::Row<'_>) -> rusqlite::Result<T>,
) -> Result<Vec<T>> {
    let mut statement = db.prepare(query).map_err(store::Error::from)?;
    let found = statement
        .query_map(args, read)
        .and_then(Iterator::collect)
        .map_err(store::Error::from)?;
    Ok(found)
}

pub(super) fn tags_of(db: &Connection, repository: &str, digest: &str) -> Result<Vec<String>> {
    rows(
        db,
        "SELECT tag FROM aws_ecr_tags WHERE repository=? AND digest=? ORDER BY tag",
        [repository, digest],
        |r| r.get(0),
    )
}

/// The images of a repository in the order of their arrival.
pub(super) fn list(db: &Connection, repository: &str) -> Result<Vec<Image>> {
    let mut tags = HashMap::<String, Vec<String>>::new();
    let query = "SELECT digest, tag FROM aws_ecr_tags WHERE repository=? ORDER BY tag";
    for (digest, tag) in rows(db, query, [repository], |r| Ok((r.get(0)?, r.get(1)?)))? {
        tags.entry(digest).or_default().push(tag);
    }
    let query = "SELECT id, digest, media, artifact, pushed FROM aws_ecr_images WHERE repository=? ORDER BY id";
    let mut images = rows(db, query, [repository], image)?;
    for image in &mut images {
        image.tags = tags.remove(&image.digest).unwrap_or_default();
    }
    Ok(images)
}

/// The indexes of a repository with the manifests that each one lists.
fn indexes(db: &Connection, repository: &str) -> Result<Vec<(String, rules::Manifest)>> {
    let query = "SELECT digest, manifest FROM aws_ecr_images JOIN aws_ecr_manifests USING(digest)
         WHERE repository=? AND media IN (?, ?) ORDER BY id";
    let found = rows(
        db,
        query,
        [repository, rules::DOCKER_LIST, rules::OCI_INDEX],
        |r| Ok((r.get::<_, String>(0)?, r.get::<_, Vec<u8>>(1)?)),
    )?;
    found
        .into_iter()
        .map(|(digest, body)| Ok((digest, manifest(&body).ok_or_else(internal)?)))
        .collect()
}

/// The last index of the repository that lists the image.
pub(super) fn parent(db: &Connection, repository: &str, digest: &str) -> Result<Option<String>> {
    let lists = |m: &rules::Manifest| m.children().iter().any(|child| child.digest() == digest);
    let mut found = indexes(db, repository)?;
    found.retain(|(_, manifest)| lists(manifest));
    Ok(found.pop().map(|(index, _)| index))
}

/// The bytes of the layers of each image. A manifest list reports its largest
/// child, even when only the list was requested. Children are always stored
/// before their parent.
pub(super) fn sizes(db: &Connection, repository: &str) -> Result<BTreeMap<String, i64>> {
    let query = "SELECT i.digest, SUM(b.size) FROM aws_ecr_image_layers l
         JOIN aws_ecr_blobs b ON b.id=l.blob JOIN aws_ecr_images i ON i.id=l.image
         WHERE l.repository=? GROUP BY l.image";
    let mut sizes = rows(db, query, [repository], |r| Ok((r.get(0)?, r.get(1)?)))?
        .into_iter()
        .collect::<BTreeMap<String, i64>>();
    for (index, manifest) in indexes(db, repository)? {
        for child in manifest.children() {
            let size = sizes.get(child.digest()).copied().unwrap_or_default();
            let largest = sizes.entry(index.clone()).or_default();
            *largest = size.max(*largest);
        }
    }
    Ok(sizes)
}

/// Repeated members keep their last value, as in the official clients.
pub(super) fn manifest(body: &[u8]) -> Option<rules::Manifest> {
    let value = serde_json::from_slice::<serde_json::Value>(body).ok()?;
    serde_json::from_value(value).ok()
}

/// Remove an image, and the layers that no other image of the repository has.
pub(super) fn delete(tx: &Transaction<'_>, repository: &str, image: i64) -> Result<()> {
    let query = "SELECT blob FROM aws_ecr_image_layers WHERE image=?";
    let blobs = rows(tx, query, [image], |r| r.get::<_, i64>(0))?;
    tx.execute("DELETE FROM aws_ecr_images WHERE id=?", [image])
        .map_err(store::Error::from)?;
    for blob in blobs {
        tx.execute(
            "DELETE FROM aws_ecr_layers WHERE repository=?1 AND blob=?2
             AND NOT EXISTS(SELECT 1 FROM aws_ecr_image_layers WHERE repository=?1 AND blob=?2)",
            params![repository, blob],
        )
        .map_err(store::Error::from)?;
    }
    Ok(())
}

/// Refuse `size` more bytes when the images of the simulator are full.
pub(super) fn room(tx: &Transaction<'_>, size: i64) -> Result<()> {
    let stored = tx
        .query_row(
            "SELECT (SELECT COALESCE(SUM(size), 0) FROM aws_ecr_blobs)
             + (SELECT COALESCE(SUM(length(manifest)), 0) FROM aws_ecr_manifests)",
            [],
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    let file = tx.path().is_some_and(|path| !path.is_empty());
    rules::room(stored, size, file)
        .map_err(|message| fault("limit", "LimitExceededException", message).into())
}

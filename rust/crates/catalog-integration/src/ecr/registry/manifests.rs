//! Store an image whose layers have arrived, and move its tag to it.
use super::{Answer, Body, Call, DIGEST, Result, answer, begin, blob, layer, lock, refuse, store};
use crate::ecr::store::Found;
use http::header::{CONTENT_LENGTH, CONTENT_TYPE, LOCATION};
use rusqlite::{Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{fault, text},
    raw::Raw,
    store::Row,
};
use tenka_sim_rules::aws::ecr as rules;

const INVALID: &str = "The simulator takes image manifests and indexes of Docker (schema 2) and OCI, with sha256 digests.";

/// An image on its way into the store.
struct Arrived<'a> {
    digest: String,
    media: String,
    body: &'a [u8],
    manifest: rules::Manifest,
}

fn media_type(content_type: &str) -> String {
    let media = content_type.split(';').next().unwrap_or_default();
    media.trim().to_ascii_lowercase()
}

fn read(body: &mut dyn Body) -> Option<Vec<u8>> {
    let mut all = Vec::new();
    while all.len() <= rules::MANIFEST_BYTES {
        let part = body.part(rules::PART).ok()?;
        if part.is_empty() {
            return Some(all);
        }
        all.extend_from_slice(&part);
    }
    None
}

impl Call<'_> {
    pub(super) fn put_manifest(&mut self, body: &mut dyn Body) -> Result<Answer> {
        let most = rules::MANIFEST_BYTES;
        let body = read(body).ok_or_else(|| {
            let message = format!("The manifest did not arrive, or has more than {most} bytes.");
            refuse(400, "SIZE_INVALID", message)
        })?;
        let digest = layer::digest(&body);
        let tag = if rules::tag(&self.reference) {
            self.reference.as_str()
        } else if self.reference == digest {
            ""
        } else {
            let message = format!("The manifest does not have the digest {}.", self.reference);
            return Err(refuse(400, "DIGEST_INVALID", message));
        }
        .to_owned();
        let media = self.request.headers().get(CONTENT_TYPE);
        let media = media_type(media.and_then(|v| v.to_str().ok()).unwrap_or_default());
        let manifest = store::manifest(&body)
            .filter(|manifest| manifest.is(&media))
            .ok_or_else(|| refuse(400, "MANIFEST_INVALID", INVALID))?;
        let image = Arrived {
            digest,
            media,
            body: &body,
            manifest,
        };
        {
            let mut db = lock(self.registry.state)?;
            self.allow(&db, "PutImage")?;
            let tx = begin(&mut db)?;
            let repository = self.repository(&tx)?;
            self.store_image(&tx, &repository, &image, &tag)?;
            tx.commit()?;
        }
        let digest = &image.digest;
        answer(
            201,
            &[
                (LOCATION, &format!("/v2/{}/manifests/{digest}", self.name)),
                (DIGEST, digest),
                (CONTENT_LENGTH, "0"),
            ],
        )
    }

    fn store_image(
        &self,
        tx: &Transaction<'_>,
        repository: &Row,
        image: &Arrived<'_>,
        tag: &str,
    ) -> Result<()> {
        let arn = &repository.arn;
        if !matches!(store::find(tx, arn, &image.digest, "")?, Found::Image(..)) {
            self.insert_image(tx, arn, image)?;
        }
        if tag.is_empty() {
            return Ok(());
        }
        let moved = store::tagged(tx, arn, tag)?.is_some_and(|other| other != image.digest);
        if moved && fixed(repository, tag) {
            let message = format!(
                "The image tag '{tag}' already exists in the '{}' repository and cannot be overwritten because the tag is immutable.",
                self.name
            );
            return Err(refuse(400, "TAG_INVALID", message));
        }
        tx.execute(
            "INSERT INTO aws_ecr_tags VALUES(?, ?, ?) ON CONFLICT(repository, tag) DO UPDATE SET digest=excluded.digest",
            [arn.as_str(), tag, &image.digest],
        )?;
        Ok(())
    }

    fn insert_image(&self, tx: &Transaction<'_>, arn: &str, image: &Arrived<'_>) -> Result<()> {
        let images: i64 = tx.query_row(
            "SELECT count(*) FROM aws_ecr_images WHERE repository=?",
            [arn],
            |r| r.get(0),
        )?;
        if images >= rules::IMAGES {
            let message = format!(
                "The simulator stores at most {} images in a repository.",
                rules::IMAGES
            );
            return Err(fault("limit", "", message).into());
        }
        let mut blobs = Vec::new();
        let needed = image.manifest.blobs();
        let needed = rules::needed(&needed).map_err(|digest| {
            let message = format!("Conflicting sizes for {digest}.");
            refuse(400, "MANIFEST_INVALID", message)
        })?;
        for (digest, size) in needed {
            let (blob, stored) =
                blob(tx, arn, digest)?.ok_or_else(|| self.absent("Layers", digest))?;
            same_size(digest, size, stored, "content")?;
            blobs.push(blob);
        }
        for child in image.manifest.children() {
            let digest = child.digest();
            let Found::Image(_, stored) = store::find(tx, arn, digest, "")? else {
                return Err(self.absent("Images", digest));
            };
            same_size(digest, child.size(), stored.len() as i64, "manifest")?;
        }
        let config = image.manifest.config.as_ref();
        let artifact = config.and_then(|c| c.media_type.as_deref());
        let added = tx.execute(
            "INSERT INTO aws_ecr_manifests VALUES(?, ?) ON CONFLICT(digest) DO NOTHING",
            params![image.digest, image.body],
        )?;
        if added != 0 {
            store::room(tx, 0)?;
        }
        tx.execute(
            "INSERT INTO aws_ecr_images(repository, digest, media, artifact, pushed) VALUES(?, ?, ?, ?, ?)",
            params![
                arn,
                image.digest,
                image.media,
                artifact.unwrap_or_default(),
                self.registry.process.unix_millis()
            ],
        )?;
        let id = tx.last_insert_rowid();
        for blob in blobs {
            tx.execute(
                "INSERT INTO aws_ecr_image_layers VALUES(?, ?, ?)",
                params![id, arn, blob],
            )?;
        }
        Ok(())
    }

    fn absent(&self, kind: &str, digest: &str) -> super::Stop {
        let message = format!(
            "{kind} with digests '[{digest}]' required for pushing image into repository with name '{}' in the registry with id '{}' do not exist",
            self.name, self.registry.account
        );
        refuse(400, "MANIFEST_BLOB_UNKNOWN", message)
    }
}

fn same_size(digest: &str, declared: i64, stored: i64, what: &str) -> Result<()> {
    if declared == stored {
        return Ok(());
    }
    let message = format!("The size of {digest} does not match the stored {what}.");
    Err(refuse(400, "MANIFEST_INVALID", message))
}

/// Whether the settings of the repository forbid that a tag moves.
fn fixed(repository: &Row, tag: &str) -> bool {
    let filters = match repository
        .document
        .get("imageTagMutabilityExclusionFilters")
    {
        Some(Raw::Array(filters)) => filters.as_slice(),
        _ => &[],
    };
    let filters = filters
        .iter()
        .filter_map(|filter| match filter {
            Raw::Object(filter) => Some(text(filter, "filter")),
            _ => None,
        })
        .collect::<Vec<_>>();
    let mode = text(&repository.document, "imageTagMutability");
    rules::fixed(mode, &filters, tag)
}

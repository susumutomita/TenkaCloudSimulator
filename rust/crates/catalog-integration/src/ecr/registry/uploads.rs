//! Take a layer in an upload of its own: POST, then PATCH and PUT. Each part
//! is a transaction of its own.
use super::{
    Answer, Body, Call, DIGEST, DIGEST_FORM, Layer, Result, Stop, answer, begin, empty, lock,
    refuse, store,
};
use http::header::{CONTENT_LENGTH, CONTENT_RANGE, HeaderName, LOCATION, RANGE};
use rusqlite::{Connection, OptionalExtension, params};
use tenka_sim_aws_catalog::{
    attach::fault,
    generate::Generator,
    store::{Error as StoreError, Row},
};
use tenka_sim_rules::aws::ecr as rules;

/// An upload that has not ended.
#[derive(Clone, Copy, PartialEq)]
struct Upload {
    blob: i64,
    size: i64,
}

fn unknown() -> Stop {
    let message = "The upload of the layer does not exist or has ended.";
    refuse(404, "BLOB_UPLOAD_UNKNOWN", message)
}

impl Call<'_> {
    /// A request to take a layer from another repository gets an upload too,
    /// as the specification allows.
    pub(super) fn start_upload(&mut self) -> Result<Answer> {
        if self.query("digest").is_some() {
            return Err(refuse(
                400,
                "UNSUPPORTED",
                "The simulator takes a layer in an upload of its own: POST, then PATCH and PUT.",
            ));
        }
        let process = self.registry.process;
        let id = Generator::parse("uuid")
            .and_then(|uuid| uuid.issue("", &mut |bytes: &mut [u8]| process.random(bytes)))
            .map_err(|_| StoreError::Invalid("no random bytes for an upload"))?;
        {
            let mut db = lock(self.registry.state)?;
            self.allow(&db, "InitiateLayerUpload")?;
            let tx = begin(&mut db)?;
            let repository = self.repository(&tx)?;
            let now = process.unix_millis();
            tx.execute(
                "DELETE FROM aws_ecr_blobs WHERE upload IS NOT NULL AND started<?",
                [now - rules::UPLOAD_LIFE_MS],
            )?;
            let open: i64 = tx.query_row(
                "SELECT count(*) FROM aws_ecr_blobs WHERE upload IS NOT NULL",
                [],
                |r| r.get(0),
            )?;
            if open >= rules::UPLOADS {
                let most = rules::UPLOADS;
                let message =
                    format!("The simulator holds at most {most} uploads that have not ended.");
                return Err(fault("limit", "", message).into());
            }
            tx.execute(
                "INSERT INTO aws_ecr_blobs(size, upload, repository, started) VALUES(0, ?, ?, ?)",
                params![id, repository.arn, now],
            )?;
            tx.commit()?;
        }
        self.reference = id;
        self.progress(202, 0)
    }

    fn progress(&self, status: u16, size: i64) -> Result<Answer> {
        let (name, id) = (&self.name, &self.reference);
        answer(
            status,
            &[
                (LOCATION, &format!("/v2/{name}/blobs/uploads/{id}")),
                (HeaderName::from_static("docker-upload-uuid"), id),
                (RANGE, &format!("0-{}", (size - 1).max(0))),
                (CONTENT_LENGTH, "0"),
            ],
        )
    }

    /// The upload that the path names.
    fn open(&self, db: &Connection) -> Result<(Row, Upload)> {
        let repository = self.repository(db)?;
        let upload = db
            .query_row(
                "SELECT id, size FROM aws_ecr_blobs WHERE upload=? AND repository=?",
                [&self.reference, &repository.arn],
                |r| {
                    Ok(Upload {
                        blob: r.get(0)?,
                        size: r.get(1)?,
                    })
                },
            )
            .optional()?
            .ok_or_else(unknown)?;
        Ok((repository, upload))
    }

    pub(super) fn upload_status(&mut self) -> Result<Answer> {
        let size = {
            let db = lock(self.registry.state)?;
            self.allow(&db, "UploadLayerPart")?;
            self.open(&db)?.1.size
        };
        self.progress(204, size)
    }

    pub(super) fn cancel_upload(&mut self) -> Result<Answer> {
        let mut db = lock(self.registry.state)?;
        self.allow(&db, "UploadLayerPart")?;
        let tx = begin(&mut db)?;
        let (_, upload) = self.open(&tx)?;
        tx.execute("DELETE FROM aws_ecr_blobs WHERE id=?", [upload.blob])?;
        tx.commit()?;
        Ok(empty(204))
    }

    /// Append the body to an upload. The last request names the digest, which
    /// the stored bytes must have.
    pub(super) fn upload(&mut self, body: &mut dyn Body, last: Option<&str>) -> Result<Answer> {
        if last.is_some_and(|digest| !rules::digest(digest)) {
            return Err(refuse(400, "DIGEST_INVALID", DIGEST_FORM));
        }
        let action = match last {
            Some(_) => "CompleteLayerUpload",
            None => "UploadLayerPart",
        };
        let mut upload = {
            let db = lock(self.registry.state)?;
            self.allow(&db, action)?;
            self.open(&db)?.1
        };
        let headers = self.request.headers();
        let ranges = headers
            .get_all(CONTENT_RANGE)
            .iter()
            .map(|value| value.to_str().unwrap_or_default())
            .collect::<Vec<_>>();
        if !ranges.is_empty() {
            let length = headers
                .get(CONTENT_LENGTH)
                .and_then(|v| v.to_str().ok()?.parse().ok());
            if !rules::continues(&ranges, upload.size, length) {
                return self.progress(416, upload.size);
            }
        }
        loop {
            let part = body.part(rules::PART).map_err(|_| {
                let message = "The layer did not arrive completely.";
                refuse(400, "BLOB_UPLOAD_INVALID", message)
            })?;
            if part.is_empty() {
                break;
            }
            self.append(&mut upload, &part)?;
        }
        match last {
            None => self.progress(202, upload.size),
            Some(digest) => self.finish(upload, digest),
        }
    }

    fn append(&self, upload: &mut Upload, part: &[u8]) -> Result<()> {
        let mut db = lock(self.registry.state)?;
        let tx = begin(&mut db)?;
        let size = part.len() as i64;
        store::room(&tx, size)?;
        let changed = tx.execute(
            "UPDATE aws_ecr_blobs SET size=size+? WHERE id=? AND size=? AND upload IS NOT NULL",
            params![size, upload.blob, upload.size],
        )?;
        if changed != 1 {
            return Err(unknown()); // Another request ended or continued it.
        }
        tx.execute(
            "INSERT INTO aws_ecr_parts VALUES(?, ?, ?)",
            params![upload.blob, upload.size, part],
        )?;
        tx.commit()?;
        upload.size += size;
        Ok(())
    }

    fn finish(&self, upload: Upload, digest: &str) -> Result<Answer> {
        let state = self.registry.state;
        let Upload { mut blob, size } = upload;
        let matches = Layer::new(state.clone(), blob, 0, size).digest()? == digest;
        let mut db = lock(state)?;
        let tx = begin(&mut db)?;
        let (repository, current) = self.open(&tx)?;
        if current != upload {
            return Err(unknown());
        }
        let same: Option<i64> = tx
            .query_row(
                "SELECT id FROM aws_ecr_blobs WHERE digest=?",
                [digest],
                |r| r.get(0),
            )
            .optional()?;
        if !matches || same.is_some() {
            // Wrong bytes, or bytes that are stored already.
            tx.execute("DELETE FROM aws_ecr_blobs WHERE id=?", [blob])?;
            blob = same.unwrap_or_default();
        } else {
            tx.execute(
                "UPDATE aws_ecr_blobs SET digest=?, upload=NULL, repository=NULL, started=NULL WHERE id=?",
                params![digest, blob],
            )?;
        }
        if matches {
            tx.execute(
                "INSERT OR IGNORE INTO aws_ecr_layers VALUES(?, ?)",
                params![repository.arn, blob],
            )?;
        }
        tx.commit()?;
        if !matches {
            let message = format!("The layer does not have the digest {digest}.");
            return Err(refuse(400, "DIGEST_INVALID", message));
        }
        answer(
            201,
            &[
                (LOCATION, &format!("/v2/{}/blobs/{digest}", self.name)),
                (DIGEST, digest),
                (CONTENT_LENGTH, "0"),
            ],
        )
    }
}

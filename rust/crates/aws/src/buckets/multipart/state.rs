use super::*;
pub(super) const COLUMNS: &str = "key,id,initiated,content_type,storage_class,attributes";

pub(super) fn scan(row: &rusqlite::Row<'_>) -> Result<Upload> {
    let raw: String = row.get(5).map_err(|_| internal())?;
    let (attributes, plan) = saved::load(&raw)?;
    let initiated: String = row.get(2).map_err(|_| internal())?;
    valid_date(&initiated)?;
    Ok(Upload {
        key: row.get(0).map_err(|_| internal())?,
        id: row.get(1).map_err(|_| internal())?,
        initiated,
        content_type: row.get(3).map_err(|_| internal())?,
        class: row.get(4).map_err(|_| internal())?,
        attributes,
        plan,
    })
}

impl Request<'_> {
    pub(super) fn upload(&self) -> Result<Upload> {
        let mut stmt = self
            .tx
            .prepare(&format!(
                "SELECT {COLUMNS} FROM aws_s3_uploads WHERE bucket=? AND key=? AND id=?"
            ))
            .map_err(|_| internal())?;
        let mut rows = stmt
            .query([self.bucket, self.key, self.query.get("uploadId")])
            .map_err(|_| internal())?;
        let row = rows.next().map_err(|_| internal())?.ok_or_else(|| {
            Failure::new(
                "NoSuchUpload",
                "The specified multipart upload does not exist.",
            )
        })?;
        scan(row)
    }

    pub(super) fn remove(&self, id: &str) -> Result<()> {
        written(
            self.tx
                .execute("DELETE FROM aws_s3_uploads WHERE id=?", [id])
                .map_err(|_| internal())?,
        )
    }

    pub(super) fn create(&mut self) -> Result<Reply> {
        let metadata = attributes::metadata(self.request.headers())?;
        let plan = Plan::parse(
            self.header("x-amz-checksum-algorithm"),
            self.header("x-amz-checksum-type"),
        )?;
        self.empty(Operation::Create)?;
        let content_type =
            rules::content_type(self.key, attributes::content_type(self.request.headers()))?;
        let class =
            versions::storage_class(self.tx, self.bucket, self.header("x-amz-storage-class"))?;
        rules::capacity(
            self.tx
                .query_row("SELECT count(*) FROM aws_s3_uploads", [], |r| r.get(0))
                .map_err(|_| internal())?,
        )?;
        let upload = id::random_hex::<16>(self.host).map_err(|_| internal())?;
        // Upload sorting is lexical. Pad the fractional seconds even at zero.
        let now = OffsetDateTime::from_unix_timestamp_nanos(self.host.unix_nanos())
            .map_err(|_| internal())?;
        let initiated = now
            .format(time::macros::format_description!(
                "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:9]Z"
            ))
            .map_err(|_| internal())?;
        let raw = saved::save(metadata, plan, "")?;
        let sql = "INSERT INTO aws_s3_uploads(id,bucket,key,content_type,initiated,storage_class,attributes) VALUES(?,?,?,?,?,?,?)";
        written(
            self.tx
                .execute(
                    sql,
                    params![
                        upload,
                        self.bucket,
                        self.key,
                        content_type,
                        initiated,
                        class,
                        raw
                    ],
                )
                .map_err(|_| internal())?,
        )?;
        let mut body = String::new();
        field(&mut body, "Bucket", self.bucket);
        field(&mut body, "Key", self.key);
        field(&mut body, "UploadId", &upload);
        let mut reply = result("InitiateMultipartUploadResult", body);
        if let Some(plan) = plan {
            set(
                reply.headers_mut(),
                "x-amz-checksum-algorithm",
                plan.algorithm.name(),
            )?;
            set(reply.headers_mut(), "x-amz-checksum-type", plan.kind())?;
        }
        Ok(reply)
    }

    pub(super) fn part(&mut self) -> Result<Reply> {
        let n = u32::try_from(self.query.part()?).map_err(|_| internal())?;
        let data = self.request.body();
        rules::part_size(data.len())?;
        let h = self.request.headers();
        let sent = attr::declared(|k| value(h, k))?;
        attributes::checksums(h, data)?;
        let upload = self.upload()?;
        let algorithm = match upload.plan {
            Some(plan) => Some(plan.part(sent)?),
            None => sent,
        };
        let mut reply = Response::new(Vec::new());
        let mut stored = String::new();
        if let Some(a) = algorithm {
            let sum = if sent.is_some() {
                self.header(a.header()).to_owned()
            } else {
                saved::digest(a, data)
            };
            set(reply.headers_mut(), a.header(), &sum)?;
            if upload.plan.is_some() {
                stored = sum;
            }
        }
        let etag = format!("\"{:x}\"", Md5::digest(data));
        let modified = clock::timestamp(self.host).map_err(|_| internal())?;
        // Replace before counting bytes. A refusal rolls back this deletion.
        self.tx
            .execute(
                "DELETE FROM aws_s3_parts WHERE upload=? AND number=?",
                params![upload.id, n],
            )
            .map_err(|_| internal())?;
        versions::quota(self.tx, Some(data.len()))?;
        let sql = "INSERT INTO aws_s3_parts(upload,number,etag,modified,data,checksum) VALUES(?,?,?,?,?,?)";
        written(
            self.tx
                .execute(sql, params![upload.id, n, etag, modified, data, stored])
                .map_err(|_| internal())?,
        )?;
        set(reply.headers_mut(), "etag", &etag)?;
        Ok(reply)
    }
}

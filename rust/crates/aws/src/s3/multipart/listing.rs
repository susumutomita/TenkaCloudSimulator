use super::*;

fn declaration(body: &mut String, plan: Option<Plan>) {
    if let Some(plan) = plan {
        field(body, "ChecksumAlgorithm", plan.algorithm.name());
        field(body, "ChecksumType", plan.kind());
    }
}

impl Request<'_> {
    pub(super) fn list_uploads(&self) -> Result<Reply> {
        let selection = self.query.listing(selection_utf8(
            self.request,
            &["prefix", "key-marker", "upload-id-marker"],
        ))?;
        let sql = format!(
            "SELECT {} FROM aws_s3_uploads WHERE bucket=? ORDER BY key,initiated,id",
            state::COLUMNS
        );
        let mut stmt = self.tx.prepare(&sql).map_err(|_| internal())?;
        let mut rows = stmt.query([self.bucket]).map_err(|_| internal())?;
        let mut uploads = Vec::new();
        while let Some(row) = rows.next().map_err(|_| internal())? {
            uploads.push(state::scan(row)?);
        }
        let start = selection.start(uploads.iter().map(|u| (u.key.as_str(), u.id.as_str())))?;
        let mut page = uploads[start..]
            .iter()
            .filter(|u| selection.includes(&u.key))
            .peekable();
        let items: Vec<_> = page.by_ref().take(selection.limit).collect();
        let mut body = String::new();
        field(&mut body, "Bucket", self.bucket);
        field(&mut body, "KeyMarker", selection.key);
        field(&mut body, "UploadIdMarker", selection.id);
        let truncated = !items.is_empty() && page.peek().is_some();
        if truncated && let Some(last) = items.last() {
            field(&mut body, "NextKeyMarker", &last.key);
            field(&mut body, "NextUploadIdMarker", &last.id);
        }
        field(&mut body, "Prefix", selection.prefix);
        field(&mut body, "MaxUploads", &selection.limit.to_string());
        field(&mut body, "IsTruncated", &truncated.to_string());
        for u in items {
            body.push_str("<Upload>");
            field(&mut body, "Key", &u.key);
            field(&mut body, "UploadId", &u.id);
            field(&mut body, "Initiated", &u.initiated);
            field(&mut body, "StorageClass", &u.class);
            declaration(&mut body, u.plan);
            body.push_str("</Upload>");
        }
        Ok(result("ListMultipartUploadsResult", body))
    }

    pub(super) fn list_parts(&self) -> Result<Reply> {
        let (limit, marker) = self.query.parts()?;
        let upload = self.upload()?;
        let sql = "SELECT number,etag,modified,length(data),checksum FROM aws_s3_parts WHERE upload=? ORDER BY number";
        let mut stmt = self.tx.prepare(sql).map_err(|_| internal())?;
        let marker = u32::try_from(marker).map_err(|_| internal())?;
        let rows = stmt
            .query_map([&upload.id], |r| {
                Ok((
                    r.get::<_, u32>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, u32>(3)?,
                    r.get::<_, String>(4)?,
                ))
            })
            .map_err(|_| internal())?;
        let mut items = String::new();
        let mut count = 0;
        let mut next = 0;
        for row in rows {
            let (n, etag, modified, size, sum) = row.map_err(|_| internal())?;
            valid_date(&modified)?;
            if n <= marker {
                continue;
            }
            count += 1;
            if count > limit {
                continue;
            }
            next = n;
            items.push_str("<Part>");
            field(&mut items, "PartNumber", &n.to_string());
            field(&mut items, "ETag", &etag);
            field(&mut items, "LastModified", &modified);
            field(&mut items, "Size", &size.to_string());
            if let Some(plan) = upload.plan
                && !sum.is_empty()
            {
                field(
                    &mut items,
                    &format!("Checksum{}", plan.algorithm.name()),
                    &sum,
                );
            }
            items.push_str("</Part>");
        }
        let truncated = limit > 0 && count > limit;
        let mut body = String::new();
        field(&mut body, "Bucket", self.bucket);
        field(&mut body, "Key", self.key);
        field(&mut body, "UploadId", &upload.id);
        field(&mut body, "PartNumberMarker", &marker.to_string());
        if truncated {
            field(&mut body, "NextPartNumberMarker", &next.to_string());
        }
        field(&mut body, "MaxParts", &limit.to_string());
        field(&mut body, "IsTruncated", &truncated.to_string());
        field(&mut body, "StorageClass", &upload.class);
        declaration(&mut body, upload.plan);
        body.push_str(&items);
        Ok(result("ListPartsResult", body))
    }
}

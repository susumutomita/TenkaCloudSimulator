//! Verify all selected bytes before retiring the open upload. The same
//! transaction reclaims omitted parts before accounting for the new version.
use super::*;
use std::collections::BTreeMap;

struct Part {
    number: i64,
    etag: String,
    sums: BTreeMap<String, String>,
}
impl Part {
    fn sum(&self, a: Algorithm) -> &str {
        self.sums
            .get(&format!("Checksum{}", a.name()))
            .map_or("", String::as_str)
    }
}
fn malformed() -> Failure {
    Failure::new(
        "MalformedXML",
        "Expected CompleteMultipartUpload with Part elements and their supported members only.",
    )
}
fn children<'a, 'i>(
    node: roxmltree::Node<'a, 'i>,
) -> impl Iterator<Item = roxmltree::Node<'a, 'i>> {
    node.children().filter(|n| {
        !n.is_comment() && !(n.is_text() && n.text().is_some_and(|s| s.trim().is_empty()))
    })
}
fn plain(node: roxmltree::Node<'_, '_>, source: &str) -> bool {
    node.is_element()
        && matches!(node.tag_name().namespace(), None | Some("") | Some(NS))
        && source[node.range()]
            .split_once('>')
            .is_some_and(|(open, _)| !open.contains('='))
}
fn parse(body: &[u8]) -> Result<Vec<Part>> {
    let source = std::str::from_utf8(body).map_err(|_| malformed())?;
    let body = super::super::xml::content(source).ok_or_else(malformed)?;
    let wrapped = format!("<input>{body}</input>");
    let source = wrapped.as_str();
    let doc = roxmltree::Document::parse(source).map_err(|_| malformed())?;
    let mut roots = children(doc.root_element());
    let root = roots.next().ok_or_else(malformed)?;
    if !root.is_element() || roots.next().is_some() {
        return Err(malformed());
    }
    if root.tag_name().name() != "CompleteMultipartUpload"
        || !matches!(root.tag_name().namespace(), None | Some("") | Some(NS))
        || root.attributes().len() != 0
        || root.namespaces().any(|n| n.name().is_some())
        || doc.descendants().any(|n| n.is_pi())
    {
        return Err(malformed());
    }
    let mut records = Vec::new();
    for record in children(root) {
        if records.len() >= rules::PARTS
            || !plain(record, source)
            || record.tag_name().name() != "Part"
        {
            return Err(malformed());
        }
        let mut fields = BTreeMap::new();
        for child in children(record) {
            if !plain(child, source) || child.children().any(|n| n.is_element()) {
                return Err(malformed());
            }
            let name = child.tag_name().name();
            if !matches!(name, "ETag" | "PartNumber")
                && !name
                    .strip_prefix("Checksum")
                    .is_some_and(|suffix| Algorithm::ALL.iter().any(|a| a.name() == suffix))
            {
                return Err(malformed());
            }
            let text: String = child
                .children()
                .filter(|n| n.is_text())
                .filter_map(|n| n.text())
                .collect();
            if text.len() > 64
                || fields
                    .insert(name.to_owned(), text.trim().to_owned())
                    .is_some()
            {
                return Err(malformed());
            }
        }
        records.push(fields);
    }
    records
        .into_iter()
        .map(|mut sums| {
            let missing =
                || Failure::new("MalformedXML", "Every Part needs a PartNumber and an ETag.");
            let number = sums
                .remove("PartNumber")
                .and_then(|s| s.parse().ok())
                .ok_or_else(missing)?;
            let etag = sums.remove("ETag").ok_or_else(missing)?;
            Ok(Part { number, etag, sums })
        })
        .collect()
}

fn location(bucket: &str, key: &str) -> String {
    // Go net/url.PathEscape on one path segment, including embedded slashes.
    const SEGMENT: &percent_encoding::AsciiSet = &percent_encoding::NON_ALPHANUMERIC
        .remove(b'-')
        .remove(b'_')
        .remove(b'.')
        .remove(b'~')
        .remove(b'$')
        .remove(b'&')
        .remove(b'+')
        .remove(b':')
        .remove(b'=')
        .remove(b'@');
    format!(
        "/{bucket}/{}",
        percent_encoding::utf8_percent_encode(key, SEGMENT)
    )
}

impl Request<'_> {
    pub(super) fn complete(&mut self) -> Result<Reply> {
        let document = self.request.body();
        if document.len() > rules::XML_LIMIT {
            self.close();
            return Err(Failure::new(
                "MalformedXML",
                "Completion XML exceeds 1 MiB.",
            ));
        }
        let h = self.request.headers();
        let md5 = value(h, "content-md5");
        if !md5.is_empty() {
            attr::verify("Content-MD5", md5, &STANDARD.encode(Md5::digest(document)))?;
        }
        let parts = parse(document)?;
        let sent = attr::declared(|name| value(h, name))?;
        rules::sequence(parts.iter().map(|p| (p.number, p.etag.as_str())))?;
        let upload = self.upload()?;
        let plan = Plan::completion(upload.plan, sent, self.header("x-amz-checksum-type"))?;
        if let Some(p) = plan {
            for (i, part) in parts.iter().enumerate() {
                p.member(i, part.number, !part.sum(p.algorithm).is_empty())?;
            }
        }
        let (data, etag, digests) = self.assemble(&upload.id, &parts, plan)?;
        checksum::size(self.header("x-amz-mp-object-size"), data.len())?;
        let sum = if let Some(p) = plan {
            let content = if p.composite { &digests } else { &data };
            let expected = sent.map_or("", |a| self.header(a.header()));
            p.completed(saved::digest(p.algorithm, content), expected, parts.len())?
        } else {
            String::new()
        };
        let raw = saved::save(upload.attributes, plan, &sum)?;
        self.remove(&upload.id)?;
        let version = versions::put(
            self.tx,
            self.host,
            self.bucket,
            self.key,
            versions::Write {
                content_type: upload.content_type.as_bytes(),
                etag: &etag,
                class: &upload.class,
                attributes: &raw,
                data: &data,
                ..Default::default()
            },
        )?;
        let mut body = String::new();
        field(&mut body, "Location", &location(self.bucket, self.key));
        field(&mut body, "Bucket", self.bucket);
        field(&mut body, "Key", self.key);
        field(&mut body, "ETag", &etag);
        if let Some(plan) = plan {
            field(&mut body, "ChecksumType", plan.kind());
            field(
                &mut body,
                &format!("Checksum{}", plan.algorithm.name()),
                &sum,
            );
        }
        let mut reply = result("CompleteMultipartUploadResult", body);
        if !version.id.is_empty() {
            set(reply.headers_mut(), "x-amz-version-id", &version.id)?;
        }
        Ok(reply)
    }

    fn assemble(
        &self,
        id: &str,
        parts: &[Part],
        plan: Option<Plan>,
    ) -> Result<(Vec<u8>, String, Vec<u8>)> {
        let mut data = Vec::new();
        let mut hashes = Md5::new();
        let mut digests = Vec::new();
        let mut stmt = self
            .tx
            .prepare("SELECT etag,data FROM aws_s3_parts WHERE upload=? AND number=?")
            .map_err(|_| internal())?;
        for (i, p) in parts.iter().enumerate() {
            let row: Option<(String, Vec<u8>)> = stmt
                .query_row(params![id, p.number], |r| Ok((r.get(0)?, r.get(1)?)))
                .optional()
                .map_err(|_| internal())?;
            let (tag, raw) = row.filter(|(etag, _)| *etag == p.etag).ok_or_else(|| {
                Failure::new(
                    "InvalidPart",
                    "A requested part or its ETag does not match.",
                )
            })?;
            let md5 = Md5::digest(&raw);
            if tag != format!("\"{md5:x}\"") {
                return Err(Failure::new(
                    "InternalError",
                    "Stored multipart data failed integrity validation.",
                ));
            }
            for a in Algorithm::ALL {
                let sent = p.sum(a);
                if !sent.is_empty() {
                    if sent != saved::digest(a, &raw) {
                        return Err(Failure::new(
                            "InvalidPart",
                            "A requested part or its checksum does not match.",
                        ));
                    }
                    if plan.is_some_and(|p| p.composite && p.algorithm == a) {
                        digests.extend(STANDARD.decode(sent).map_err(|_| internal())?);
                    }
                }
            }
            rules::assembled(data.len(), raw.len(), i + 1 == parts.len())?;
            hashes.update(md5);
            data.extend_from_slice(&raw);
        }
        Ok((
            data,
            format!("\"{:x}-{}\"", hashes.finalize(), parts.len()),
            digests,
        ))
    }
}

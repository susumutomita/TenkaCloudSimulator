//! Documents of an index: what a request or a data source may put into it,
//! the table that holds them, and the operations on them.
use super::attributes::{self, Attribute, canonical_text, invalid, plain_text};
use crate::qbusiness as qb;
use rusqlite::{Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{self, Input, RoleRead, fault, internal, platform, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Raw, encode},
    references::Result,
    value::{Canonical, Failure, stamp},
};
use time::OffsetDateTime;

/// Simulator limits of one index. The official quotas state neither.
pub const DOCUMENTS: usize = 1000;
const TEXT: i64 = 32 << 20;
/// How many bytes of S3 objects one request reads, a simulator limit.
pub const READ: usize = 8 << 20;
/// The page of a request without maxResults. The official pages state none.
const PAGE: i64 = 100;

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Document {
    pub id: String,
    pub title: String,
    pub content_type: String,
    pub body: String,
    pub attributes: Vec<Attribute>,
    /// The S3 key that a data source read it from.
    pub key: String,
}

/// Where the body of a document is when the request does not carry it.
struct Location {
    bucket: String,
    key: String,
}

impl Document {
    /// Check a decoded document of the official shape. The body of an S3
    /// object is taken when the object was read.
    fn parse(raw: &Canonical, at: &str) -> std::result::Result<(Self, Option<Location>), Failure> {
        let Canonical::Object(raw) = raw else {
            return Err(internal());
        };
        for member in [
            "accessConfiguration",
            "documentEnrichmentConfiguration",
            "mediaExtractionConfiguration",
        ] {
            if raw.contains_key(member) {
                return Err(invalid(format!(
                    "{at}.{member} is not supported: anonymous applications ingest documents without access control lists, and no enrichment or media extraction runs."
                )));
            }
        }
        let mut document = Self {
            id: canonical_text(raw, "id").into(),
            title: canonical_text(raw, "title").into(),
            content_type: canonical_text(raw, "contentType").into(),
            ..Self::default()
        };
        if !matches!(
            document.content_type.as_str(),
            "PLAIN_TEXT" | "MD" | "CSV" | "JSON"
        ) {
            return Err(invalid(format!(
                "{at}.contentType must be PLAIN_TEXT, MD, CSV or JSON: the simulator has no parser for other document formats."
            )));
        }
        plain_text(&document.title, &format!("{at}.title"))?;
        document.attributes =
            attributes::parse(raw.get("attributes"), &format!("{at}.attributes"))?;
        let Some(Canonical::Object(content)) = raw.get("content") else {
            return Err(invalid(format!(
                "{at}.content is required by the simulator: a document without content has nothing to index."
            )));
        };
        if let Some(Canonical::Object(object)) = content.get("s3") {
            let location = Location {
                bucket: canonical_text(object, "bucket").into(),
                key: canonical_text(object, "key").into(),
            };
            return Ok((document, Some(location)));
        }
        let blob = match content.get("blob") {
            Some(Canonical::Blob(blob)) => blob.as_slice(),
            _ => &[],
        };
        document.set_body(blob, at)?;
        Ok((document, None))
    }

    /// A document that a data source read.
    pub fn ingested(raw: &Canonical, key: &str) -> std::result::Result<Self, Failure> {
        let (mut document, _) = Self::parse(raw, key)?;
        document.key = key.into();
        Ok(document)
    }

    fn set_body(&mut self, content: &[u8], at: &str) -> attach::Checked {
        let content = content.strip_prefix(b"\xef\xbb\xbf").unwrap_or(content);
        self.body = std::str::from_utf8(content)
            .map_err(|_| invalid(format!("{at}.content must be UTF-8 text.")))?
            .into();
        plain_text(&self.body, &format!("{at}.content"))
    }

    pub fn stored_attributes(&self) -> Result<String> {
        let data = encode(&attributes::stored(&self.attributes)).map_err(Failure::from)?;
        Ok(String::from_utf8(data).map_err(|_| internal())?)
    }
}

fn batch(q: &Lookup<'_, '_, '_, '_>, member: &str) -> attach::Checked {
    if q.input.contains_key("dataSourceSyncId") {
        return Err(invalid(format!(
            "dataSourceSyncId is not supported: only S3 data sources are served, and their sync jobs {member} by themselves."
        )));
    }
    Ok(())
}

/// Index text documents at once: inline ones, and S3 objects that the role of
/// the request may read.
pub fn put(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let role = text(q.input, "roleArn");
    if role.is_empty() && q.input.contains_key("roleArn") {
        return Err(invalid("roleArn must name a role.").into());
    }
    batch(q, "ingest")?;
    let given = match input.get("documents") {
        Some(Canonical::Array(given)) => given.as_slice(),
        _ => &[],
    };
    let mut documents: Vec<(Document, Option<Location>)> = Vec::with_capacity(given.len());
    for (i, raw) in given.iter().enumerate() {
        let at = format!("documents[{i}]");
        let (document, location) = Document::parse(raw, &at)?;
        if documents
            .iter()
            .any(|(earlier, _)| earlier.id == document.id)
        {
            return Err(invalid(format!("{at} repeats a document id of the batch.")).into());
        }
        if location.is_some() && role.is_empty() {
            return Err(invalid(format!(
                "{at}.content.s3 needs roleArn, the role that reads the object."
            ))
            .into());
        }
        documents.push((document, location));
    }
    let (app, index) = (text(q.input, "applicationId"), text(q.input, "indexId"));
    let arn = qb::authorize_index(q, app, index)?;
    if !role.is_empty() {
        q.auth.action("iam:PassRole", role)?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    qb::child(&tx, &q.call.region, "index", app, index)?;
    let mut left = READ;
    for (i, (document, location)) in documents.iter_mut().enumerate() {
        let Some(location) = location else {
            continue;
        };
        let objects = platform(q).role_objects(
            &tx,
            &RoleRead {
                role,
                bucket: &location.bucket,
                key: &location.key,
                exact: true,
                objects: 1,
                bytes: left,
                ..qb::reader(q)
            },
        )?;
        let (_, data) = objects.first().ok_or_else(internal)?;
        document.set_body(data, &format!("documents[{i}]"))?;
        left = left.saturating_sub(data.len());
    }
    let documents = documents
        .into_iter()
        .map(|(document, _)| document)
        .collect::<Vec<_>>();
    write(q, &tx, &arn, "", &documents)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::from([(
        "failedDocuments".into(),
        Raw::Array(Vec::new()),
    )]))
}

/// Add or replace documents, and then hold the index to its limits. The source
/// is the ARN of the data source that they belong to, if any.
pub fn write(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    index: &str,
    source: &str,
    documents: &[Document],
) -> Result<()> {
    let now = qb::millis(q.env.now);
    let next: i64 = tx
        .query_row(
            "SELECT COALESCE(MAX(seq),0)+1 FROM aws_qbusiness_documents WHERE index_arn=?",
            [index],
            |row| row.get(0),
        )
        .map_err(qb::database)?;
    for (seq, document) in (next..).zip(documents) {
        let attributes = document.stored_attributes()?;
        tx.prepare_cached(
            "INSERT INTO aws_qbusiness_documents(index_arn,document_id,seq,title,content_type,body,bytes,attributes,status,created_ms,updated_ms,source_arn,source_key)
             VALUES(?,?,?,NULLIF(?,''),?,?,?,?,'INDEXED',?,?,NULLIF(?,''),NULLIF(?,''))
             ON CONFLICT(index_arn,document_id) DO UPDATE SET title=excluded.title, content_type=excluded.content_type, body=excluded.body,
             bytes=excluded.bytes, attributes=excluded.attributes, status='UPDATED', updated_ms=excluded.updated_ms, source_arn=excluded.source_arn, source_key=excluded.source_key",
        )
        .and_then(|mut insert| {
            insert.execute(params![
                index,
                document.id,
                seq,
                document.title,
                document.content_type,
                document.body,
                document.body.len() as i64,
                attributes,
                now,
                now,
                source,
                document.key
            ])
        })
        .map_err(qb::database)?;
    }
    let (count, size) = held(tx, index)?;
    if count > DOCUMENTS as i64 || size > TEXT {
        let mut refusal = fault(
            "limit",
            "ServiceQuotaExceededException",
            format!(
                "An index holds at most {DOCUMENTS} documents and {} MiB of text in the simulator.",
                TEXT >> 20
            ),
        );
        refusal.fields = qb::names("index", text(q.input, "indexId"));
        return Err(refusal.into());
    }
    Ok(())
}

/// How many documents and bytes of text an index holds.
fn held(db: &rusqlite::Connection, index: &str) -> Result<(i64, i64)> {
    db.query_row(
        "SELECT COUNT(*), COALESCE(SUM(bytes),0) FROM aws_qbusiness_documents WHERE index_arn=?",
        [index],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )
    .map_err(qb::database)
}

pub fn remove(tx: &Transaction<'_>, index: &str, id: &str) -> Result<bool> {
    tx.execute(
        "DELETE FROM aws_qbusiness_documents WHERE index_arn=? AND document_id=?",
        [index, id],
    )
    .map(|removed| removed > 0)
    .map_err(qb::database)
}

/// Remove documents at once. One that is not in the index is reported.
pub fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    batch(q, "delete")?;
    let (app, index) = (text(q.input, "applicationId"), text(q.input, "indexId"));
    let arn = qb::authorize_index(q, app, index)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    qb::child(&tx, &q.call.region, "index", app, index)?;
    let mut failed = Vec::new();
    if let Some(Raw::Array(documents)) = q.input.get("documents") {
        for document in documents {
            let Raw::Object(document) = document else {
                return Err(internal().into());
            };
            let id = text(document, "documentId");
            if !remove(&tx, &arn, id)? {
                let text = |text: &str| Raw::String(text.into());
                failed.push(Raw::Object(Fields::from([
                    ("id".into(), text(id)),
                    (
                        "error".into(),
                        Raw::Object(Fields::from([
                            ("errorCode".into(), text("ResourceNotFound")),
                            (
                                "errorMessage".into(),
                                text("The document is not in the index."),
                            ),
                        ])),
                    ),
                ])));
            }
        }
    }
    mutation::commit(q.call.request, tx)?;
    attach::output(
        q,
        Fields::from([("failedDocuments".into(), Raw::Array(failed))]),
    )
}

/// The documents of one index, in the order they were first added.
pub fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (app, index) = (text(q.input, "applicationId"), text(q.input, "indexId"));
    let arn = qb::index(q, app, index);
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => qb::place(token, &arn)
            .filter(|&after| after > 0)
            .ok_or_else(|| invalid("The nextToken does not belong to this document list."))?,
        _ => 0,
    };
    qb::authorize_index(q, app, index)?;
    let limit = qb::page_size(input, PAGE);
    let tx = mutation::begin(q.call.request, q.db)?;
    qb::child(&tx, &q.call.region, "index", app, index)?;
    let sources = q.input.get("dataSourceIds").unwrap_or(&Raw::Null);
    let sources = encode(sources)
        .ok()
        .and_then(|sources| String::from_utf8(sources).ok())
        .ok_or_else(internal)?;
    // Documents of BatchPutDocument belong to no data source.
    let found = tx
        .prepare(
            "SELECT document_id,status,created_ms,updated_ms,seq FROM aws_qbusiness_documents WHERE index_arn=?1 AND seq>?2
             AND (?4='null' OR source_arn IN (SELECT ?1||'/data-source/'||value FROM json_each(?4))) ORDER BY seq LIMIT ?3",
        )
        .and_then(|mut query| {
            query
                .query_map(params![arn, after, limit + 1, sources], |row| {
                    let id: String = row.get(0)?;
                    let status: String = row.get(1)?;
                    let times: [i64; 2] = [row.get(2)?, row.get(3)?];
                    Ok((id, status, times, row.get::<_, i64>(4)?))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()
        })
        .map_err(qb::database)?;
    drop(tx);
    let limit = usize::try_from(limit).unwrap_or(0);
    let mut out = Fields::new();
    if found.len() > limit {
        let last = limit.checked_sub(1).map_or(0, |last| found[last].3);
        out.insert("nextToken".into(), Raw::String(qb::token(&arn, last)));
    }
    let details = found
        .into_iter()
        .take(limit)
        .map(|(id, status, [created, updated], _)| {
            Ok(Raw::Object(Fields::from([
                ("documentId".into(), Raw::String(id)),
                ("status".into(), Raw::String(status)),
                ("createdAt".into(), time(created)?),
                ("updatedAt".into(), time(updated)?),
            ])))
        })
        .collect::<Result<_>>()?;
    out.insert("documentDetailList".into(), Raw::Array(details));
    attach::output(q, out)
}

/// Stored milliseconds as the projection reads times.
pub fn time(millis: i64) -> Result<Raw> {
    let time = OffsetDateTime::from_unix_timestamp_nanos(i128::from(millis) * 1_000_000)
        .map_err(|_| internal())?;
    Ok(Raw::String(stamp::format(time)))
}

/// The index with the statistics of the documents it holds.
pub fn get_index(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut fields = attach::generic(q, input, out)?;
    let arn = qb::index(q, text(q.input, "applicationId"), text(q.input, "indexId"));
    let (count, bytes) = held(q.db, &arn)?;
    qb::settle(&mut fields);
    let number = |number: i64| Raw::Number(number.to_string());
    let text = Fields::from([
        ("indexedTextDocumentCount".into(), number(count)),
        ("indexedTextBytes".into(), number(bytes)),
    ]);
    fields.insert(
        "indexStatistics".into(),
        Raw::Object(Fields::from([(
            "textDocumentStatistics".into(),
            Raw::Object(text),
        )])),
    );
    Ok(fields)
}

/// The application, with the status that the lists report.
pub fn get_application(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut fields = attach::generic(q, input, out)?;
    qb::settle(&mut fields);
    Ok(fields)
}

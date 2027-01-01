//! Sync jobs of S3 data sources. A whole job runs in the request that starts
//! it: the documents and the job are written in one transaction.
use super::{
    attributes::invalid,
    documents::{self, DOCUMENTS, Document, READ, remove},
    metadata,
    settings::Settings,
};
use crate::qbusiness as qb;
use rusqlite::{Transaction, params};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::{
    attach::{self, Input, RoleRead, internal, platform, text},
    dispatch::Fields,
    lookup::Lookup,
    model::Model,
    mutation,
    project::Projection,
    raw::{Raw, encode, json_object},
    references::{Error, Result},
    store::Row,
    value::{Canonical, Failure},
};

/// How many jobs a data source remembers, a simulator limit.
const JOBS: i64 = 100;
/// The page of a request without maxResults.
const PAGE: i64 = 10;
/// A later place than that of any job.
const END: i64 = 1 << 62;
/// The longest official error message, in characters.
const MESSAGE: usize = 2048;

/// Ask IAM about the three resources of a sync job operation, and return the
/// ARNs of the index and the data source.
fn authorize(q: &mut Lookup<'_, '_, '_, '_>) -> Result<(String, String)> {
    let (app, index) = (text(q.input, "applicationId"), text(q.input, "indexId"));
    let index = qb::authorize_index(q, app, index)?;
    let source = format!("{index}/data-source/{}", text(q.input, "dataSourceId"));
    q.auth.authorize(&source)?;
    Ok((index, source))
}

fn source(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>) -> Result<Row> {
    let (app, index) = (text(q.input, "applicationId"), text(q.input, "indexId"));
    qb::child(tx, &q.call.region, "index", app, index)?;
    let id = text(q.input, "dataSourceId");
    qb::child(tx, &q.call.region, "dataSource", index, id)
}

/// Run a job. One that cannot finish changes no document and is recorded with
/// its reason.
pub fn start(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (index, _) = authorize(q)?;
    let id = attach::issue(q, "uuid")?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let owner = source(q, &tx)?;
    let tx = match crawl(q, &tx, &owner, &index) {
        Ok(done) => {
            let (status, problems) = match done.problems.as_slice() {
                [] => ("SUCCEEDED", String::new()),
                problems => ("INCOMPLETE", problems[..problems.len().min(5)].join("\n")),
            };
            record(q, &tx, &owner, &id, status, &problems, done.metrics)?;
            tx
        }
        Err(Error::Modeled(refused)) if refused.fault.kind != "internal" => {
            drop(tx);
            let tx = mutation::begin(q.call.request, q.db)?;
            let reason = &refused.fault.message;
            record(q, &tx, &owner, &id, "FAILED", reason, Fields::new())?;
            tx
        }
        Err(error) => return Err(error),
    };
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::from([("executionId".into(), Raw::String(id))]))
}

fn record(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    source: &Row,
    id: &str,
    status: &str,
    message: &str,
    metrics: Fields,
) -> Result<()> {
    let now = qb::millis(q.env.now);
    let metrics = encode(&Raw::Object(metrics))
        .ok()
        .and_then(|metrics| String::from_utf8(metrics).ok())
        .ok_or_else(internal)?;
    tx.execute(
        "INSERT INTO aws_qbusiness_syncs SELECT ?1,COALESCE(MAX(seq),0)+1,?2,?3,?3,?4,?5,?6 FROM aws_qbusiness_syncs WHERE source_arn=?1",
        params![source.arn, id, now, status, message, metrics],
    )
    .and_then(|_| {
        tx.execute(
            "DELETE FROM aws_qbusiness_syncs WHERE source_arn=?1 AND seq<=(SELECT MAX(seq) FROM aws_qbusiness_syncs WHERE source_arn=?1)-?2",
            params![source.arn, JOBS],
        )
    })
    .map_err(qb::database)?;
    Ok(())
}

struct Done {
    metrics: Fields,
    /// Why each failed document was left out.
    problems: Vec<String>,
}

/// Make the documents of a data source what its bucket holds now.
fn crawl(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    source: &Row,
    index: &str,
) -> Result<Done> {
    let configuration = source.document.get("configuration").unwrap_or(&Raw::Null);
    let settings = Settings::read(configuration)?;
    let app = qb::application(q, text(q.input, "applicationId"));
    let needs = [
        ("qbusiness:BatchPutDocument", app.as_str()),
        ("qbusiness:BatchPutDocument", index),
        ("qbusiness:BatchDeleteDocument", app.as_str()),
        ("qbusiness:BatchDeleteDocument", index),
    ];
    let objects = platform(q).role_objects(
        tx,
        &RoleRead {
            role: text(&source.document, "roleArn"),
            bucket: &settings.bucket,
            select: Some(&|key, size| settings.selects(key, size)),
            objects: 2 * DOCUMENTS,
            bytes: READ,
            needs: &needs,
            ..qb::reader(q)
        },
    )?;
    let plan = plan(
        q.call.service.model(),
        &settings,
        &source.arn,
        &objects,
        &ingested(tx, index)?,
    )?;
    for id in &plan.deleted {
        remove(tx, index, id)?;
    }
    documents::write(q, tx, index, &source.arn, &plan.changed)?;
    Ok(Done {
        metrics: plan.metrics(),
        problems: plan.problems,
    })
}

/// A stored document as a job compares it.
struct Ingested {
    source: String,
    attributes: String,
    document: Document,
}
impl Ingested {
    fn same(&self, source: &str, document: &Document) -> Result<bool> {
        let stored = &self.document;
        Ok(self.source == source
            && stored.key == document.key
            && stored.title == document.title
            && stored.content_type == document.content_type
            && stored.body == document.body
            && self.attributes == document.stored_attributes()?)
    }
}

fn ingested(tx: &Transaction<'_>, index: &str) -> Result<BTreeMap<String, Ingested>> {
    tx.prepare(
        "SELECT document_id,COALESCE(title,''),content_type,body,attributes,COALESCE(source_arn,''),COALESCE(source_key,'') FROM aws_qbusiness_documents WHERE index_arn=?",
    )
    .and_then(|mut query| {
        query
            .query_map([index], |row| {
                let document = Document {
                    id: row.get(0)?,
                    title: row.get(1)?,
                    content_type: row.get(2)?,
                    body: row.get(3)?,
                    key: row.get(6)?,
                    ..Document::default()
                };
                Ok((
                    document.id.clone(),
                    Ingested {
                        attributes: row.get(4)?,
                        source: row.get(5)?,
                        document,
                    },
                ))
            })?
            .collect()
    })
    .map_err(qb::database)
}

/// What a job changes.
#[derive(Default)]
struct Plan {
    scanned: usize,
    added: usize,
    modified: usize,
    changed: Vec<Document>,
    deleted: Vec<String>,
    problems: Vec<String>,
}
impl Plan {
    fn metrics(&self) -> Fields {
        [
            ("documentsScanned", self.scanned),
            ("documentsAdded", self.added),
            ("documentsModified", self.modified),
            ("documentsDeleted", self.deleted.len()),
            ("documentsFailed", self.problems.len()),
        ]
        .into_iter()
        .map(|(name, count)| (name.into(), Raw::String(count.to_string())))
        .collect()
    }
}

fn plan(
    model: &Model,
    settings: &Settings,
    source: &str,
    objects: &[(String, Vec<u8>)],
    stored: &BTreeMap<String, Ingested>,
) -> Result<Plan> {
    let metadata = objects
        .iter()
        .filter_map(|(key, data)| Some((settings.describes(key)?, data.as_slice())))
        .collect::<BTreeMap<_, _>>();
    // The document of each key, or none when it failed.
    let mut crawled: BTreeMap<&str, Option<String>> = BTreeMap::new();
    let mut taken = BTreeSet::new();
    let mut restricted = BTreeSet::new();
    let mut plan = Plan::default();
    for (key, data) in objects {
        if settings.describes(key).is_some() {
            continue;
        }
        let file = metadata.get(key.as_str()).copied();
        let document = metadata::document(model, settings, key, data, file).and_then(|document| {
            if taken.contains(&document.id) {
                return Err(invalid(format!(
                    "{key}: another object of the bucket has the same document id."
                ))
                .into());
            }
            Ok(document)
        });
        let document = match document {
            Ok(document) => document,
            Err(refusal) if refusal.reason.kind == "internal" => {
                return Err(Failure::from(refusal.reason).into());
            }
            Err(refusal) => {
                crawled.insert(key, None);
                plan.problems.push(refusal.reason.message);
                if refusal.restricted {
                    restricted.extend(stored.iter().filter_map(|(id, previous)| {
                        (previous.document.key == *key || *id == refusal.id).then_some(id)
                    }));
                }
                continue;
            }
        };
        crawled.insert(key, Some(document.id.clone()));
        taken.insert(document.id.clone());
        match stored.get(&document.id) {
            None => plan.added += 1,
            Some(previous) if !settings.forced && previous.same(source, &document)? => continue,
            Some(_) => plan.modified += 1,
        }
        plan.changed.push(document);
    }
    plan.scanned = crawled.len();
    let mut withdrawn = Vec::new();
    for (id, previous) in stored {
        // A document whose object moved to another key is replaced, not deleted.
        if previous.source != source || taken.contains(id) {
            continue;
        }
        // An object that failed keeps the document that it gave before, unless
        // it failed for an access control list.
        let now = crawled.get(previous.document.key.as_str());
        if restricted.contains(id) {
            withdrawn.push(id.clone());
        } else if now.is_none_or(|now| now.as_ref().is_some_and(|now| now != id)) {
            plan.deleted.push(id.clone());
        }
    }
    // The documented deletion safeguard skips the delete phase as a whole.
    let deleted = plan.deleted.len();
    if 100 * deleted > settings.deletions * (plan.scanned + deleted) {
        plan.deleted.clear();
    }
    plan.deleted.append(&mut withdrawn);
    Ok(plan)
}

/// The jobs of a data source, the newest first.
pub fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (_, arn) = authorize(q)?;
    let before = match q.input.get("nextToken") {
        Some(Raw::String(token)) => qb::place(token, &arn)
            .ok_or_else(|| invalid("The nextToken does not belong to this list of sync jobs."))?,
        _ => END,
    };
    let time = |member: &str, fallback| match input.get(member) {
        Some(Canonical::Timestamp(time)) => qb::millis(*time),
        _ => fallback,
    };
    let (from, to) = (time("startTime", 0), time("endTime", END));
    let status = text(q.input, "statusFilter");
    let limit = qb::page_size(input, PAGE);
    let tx = mutation::begin(q.call.request, q.db)?;
    source(q, &tx)?;
    let found = tx
        .prepare(
            "SELECT seq,execution_id,started_ms,ended_ms,status,message,metrics FROM aws_qbusiness_syncs
             WHERE source_arn=?1 AND seq<?2 AND started_ms>=?3 AND ended_ms<=?4 AND ?5 IN ('',status) ORDER BY seq DESC LIMIT ?6",
        )
        .and_then(|mut query| {
            query
                .query_map(params![arn, before, from, to, status, limit + 1], |row| {
                    Ok(Job {
                        seq: row.get(0)?,
                        id: row.get(1)?,
                        started: row.get(2)?,
                        ended: row.get(3)?,
                        status: row.get(4)?,
                        message: row.get(5)?,
                        metrics: row.get(6)?,
                    })
                })?
                .collect::<rusqlite::Result<Vec<_>>>()
        })
        .map_err(qb::database)?;
    drop(tx);
    let limit = usize::try_from(limit).unwrap_or(0);
    let mut out = Fields::new();
    if found.len() > limit {
        let last = limit.checked_sub(1).map_or(0, |last| found[last].seq);
        out.insert("nextToken".into(), Raw::String(qb::token(&arn, last)));
    }
    let history = found
        .into_iter()
        .take(limit)
        .map(Job::shown)
        .collect::<Result<_>>()?;
    out.insert("history".into(), Raw::Array(history));
    attach::output(q, out)
}

struct Job {
    seq: i64,
    id: String,
    started: i64,
    ended: i64,
    status: String,
    message: String,
    metrics: String,
}
impl Job {
    fn shown(self) -> Result<Raw> {
        let metrics = json_object(self.metrics.as_bytes()).map_err(Failure::from)?;
        let mut job = Fields::from([
            ("executionId".into(), Raw::String(self.id)),
            ("status".into(), Raw::String(self.status)),
            ("startTime".into(), documents::time(self.started)?),
            ("endTime".into(), documents::time(self.ended)?),
            ("metrics".into(), Raw::Object(metrics)),
        ]);
        if !self.message.is_empty() {
            let message = self.message.chars().take(MESSAGE).collect();
            job.insert(
                "error".into(),
                Raw::Object(Fields::from([
                    ("errorCode".into(), Raw::String("InvalidRequest".into())),
                    ("errorMessage".into(), Raw::String(message)),
                ])),
            );
        }
        Ok(Raw::Object(job))
    }
}

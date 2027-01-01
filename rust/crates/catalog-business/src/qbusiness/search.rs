//! Passage retrieval over the documents of one index. Ranking is BM25 over the
//! words of the passages; it does not reproduce the relevance of AWS.
use super::{
    attributes::{self, Attribute, Filter, invalid},
    words,
};
use crate::qbusiness as qb;
use rusqlite::Transaction;
use sha2::{Digest, Sha256};
use std::{collections::HashMap, fmt::Write};
use tenka_sim_aws_catalog::{
    attach::{self, Input, internal, text},
    dispatch::Fields,
    lookup::{Lookup, lookup_path},
    mutation,
    project::Projection,
    raw::{Raw, encode, json_object},
    references::Result,
    store::Row,
    value::Failure,
};

/// The page of a request without maxResults. The official pages state none.
const PAGE: i64 = 10;
const K1: f64 = 1.2;
const B: f64 = 0.75;

pub struct Document {
    pub id: String,
    pub title: String,
    body: String,
    attributes: Vec<Attribute>,
    /// The ARN of its data source, if it has one.
    pub source: String,
}
impl Document {
    /// The attribute that ingestion holds to the official Url pattern.
    pub fn uri(&self) -> Option<&str> {
        self.attributes
            .iter()
            .find_map(|attribute| match &attribute.value {
                attributes::Value::Text(uri) if attribute.name == "_source_uri" => {
                    Some(uri.as_str())
                }
                _ => None,
            })
    }
}

/// The documents of one index at one moment. The version changes with every
/// change of the set.
#[derive(Default)]
pub struct Corpus {
    pub index: String,
    version: String,
    pub documents: Vec<Document>,
}

pub struct Passage<'a> {
    pub document: &'a Document,
    pub text: String,
    terms: usize,
    /// How often it holds each word of the query, by the place of the word.
    counts: Vec<(usize, u32)>,
    score: f64,
}

/// Read the index that a native retriever names.
pub fn corpus(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, retriever: &Row) -> Result<Corpus> {
    if text(&retriever.document, "type") != "NATIVE_INDEX" {
        return Err(invalid("Only NATIVE_INDEX retrievers are searched by the simulator; no Amazon Kendra index is reachable.").into());
    }
    let index = match lookup_path(
        &retriever.document,
        "configuration.nativeIndexConfiguration.indexId",
    ) {
        Some(Raw::String(index)) => index.clone(),
        _ => String::new(),
    };
    let arn = qb::child(tx, &q.call.region, "index", &retriever.parent, &index)?.arn;
    let mut query = tx
        .prepare(
            "SELECT document_id,COALESCE(title,''),body,attributes,updated_ms,COALESCE(source_arn,'')
             FROM aws_qbusiness_documents WHERE index_arn=? ORDER BY seq",
        )
        .map_err(qb::database)?;
    let mut rows = query.query([&arn]).map_err(qb::database)?;
    let mut version = String::new();
    let mut documents = Vec::new();
    while let Some(row) = rows.next().map_err(qb::database)? {
        let read = || -> rusqlite::Result<_> {
            Ok((
                Document {
                    id: row.get(0)?,
                    title: row.get(1)?,
                    body: row.get(2)?,
                    attributes: Vec::new(),
                    source: row.get(5)?,
                },
                row.get::<_, String>(3)?,
                row.get::<_, i64>(4)?,
            ))
        };
        let (mut document, stored, updated) = read().map_err(qb::database)?;
        document.attributes = json_object(format!("{{\"list\":{stored}}}").as_bytes())
            .ok()
            .and_then(|stored| attributes::read(stored.get("list")?))
            .ok_or_else(internal)?;
        let _ = write!(version, "{}:{}:{updated};", document.id.len(), document.id);
        documents.push(document);
    }
    Ok(Corpus {
        index,
        version: qb::hex(&Sha256::digest(&version)),
        documents,
    })
}

/// Rank the passages that hold a word of the query, in the documents that
/// match the filter. Ties keep the order of documents and passages.
pub fn rank<'a>(
    documents: &'a [Document],
    query: &str,
    filter: Option<&Filter>,
) -> Vec<Passage<'a>> {
    let mut wanted = HashMap::new();
    words::terms(query, |term| {
        let next = wanted.len();
        wanted.entry(term.to_owned()).or_insert(next);
    });
    let mut holding = vec![0_u32; wanted.len()];
    let (mut count, mut total) = (0_usize, 0_usize);
    let mut ranked = Vec::new();
    for document in documents {
        if filter.is_some_and(|filter| !filter.matches(&document.attributes)) {
            continue;
        }
        for text in words::passages(&document.body) {
            let mut terms = 0;
            let mut counts: Vec<(usize, u32)> = Vec::new();
            words::terms(&text, |term| {
                terms += 1;
                let Some(&at) = wanted.get(term) else {
                    return;
                };
                match counts.iter_mut().find(|(word, _)| *word == at) {
                    Some((_, count)) => *count += 1,
                    None => {
                        counts.push((at, 1));
                        holding[at] += 1;
                    }
                }
            });
            count += 1;
            total += terms;
            if !counts.is_empty() {
                // Equal counts give equal scores only when added in one order.
                counts.sort_unstable();
                ranked.push(Passage {
                    document,
                    text,
                    terms,
                    counts,
                    score: 0.,
                });
            }
        }
    }
    let (count, total) = (count as f64, total as f64);
    for passage in &mut ranked {
        for &(at, times) in &passage.counts {
            let (tf, df) = (f64::from(times), f64::from(holding[at]));
            let idf = (1. + (count - df + 0.5) / (df + 0.5)).ln();
            passage.score += idf * tf * (K1 + 1.)
                / (tf + K1 * (1. - B + B * passage.terms as f64 * count / total));
        }
    }
    ranked.sort_by(|a, b| b.score.total_cmp(&a.score));
    ranked
}

/// Page the ranked passages of the retriever that the request names.
pub fn search(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let filter = input
        .get("attributeFilter")
        .map(|filter| Filter::parse(filter, "attributeFilter"))
        .transpose()?;
    let app = text(q.input, "applicationId");
    let query = text(q.input, "queryText");
    let retriever = match lookup_path(q.input, "contentSource.retriever.retrieverId") {
        Some(Raw::String(id)) => id.as_str(),
        _ => "",
    };
    q.auth.authorize(&qb::application(q, app))?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let found = qb::child(&tx, &q.call.region, "retriever", app, retriever)?;
    let corpus = corpus(q, &tx, &found)?;
    drop(tx);
    let given = q.input.get("attributeFilter").cloned();
    let request = encode(&Raw::Array(vec![
        Raw::String(corpus.version),
        Raw::String(app.into()),
        Raw::String(retriever.into()),
        Raw::String(corpus.index),
        Raw::String(query.into()),
        given.unwrap_or(Raw::Null),
    ]))
    .map_err(Failure::from)?;
    let fingerprint = qb::hex(&Sha256::digest(&request)[..12]);
    let ranked = rank(&corpus.documents, query, filter.as_ref());
    // A token belongs to the request and to the exact documents it was
    // computed from, so a page of a changed index is refused.
    let token = |offset: usize| format!("{offset}.{fingerprint}");
    let start = match q.input.get("nextToken") {
        Some(Raw::String(given)) => given
            .split('.')
            .next()
            .and_then(|offset| offset.parse().ok())
            .filter(|&offset| offset > 0 && offset < ranked.len() && *given == token(offset))
            .ok_or_else(|| {
                invalid("The nextToken does not belong to this search, or the index changed since the previous page.")
            })?,
        _ => 0,
    };
    let page = usize::try_from(qb::page_size(input, PAGE)).unwrap_or(0);
    let end = (start + page).min(ranked.len());
    let mut out = Fields::from([(
        "relevantContent".into(),
        Raw::Array(ranked[start..end].iter().map(content).collect()),
    )]);
    if end < ranked.len() {
        out.insert("nextToken".into(), Raw::String(token(end)));
    }
    attach::output(q, out)
}

fn content(passage: &Passage<'_>) -> Raw {
    let document = passage.document;
    let confidence = Fields::from([(
        "scoreConfidence".into(),
        Raw::String("NOT_AVAILABLE".into()),
    )]);
    let mut item = Fields::from([
        ("content".into(), Raw::String(passage.text.clone())),
        ("documentId".into(), Raw::String(document.id.clone())),
        ("scoreAttributes".into(), Raw::Object(confidence)),
    ]);
    if !document.title.is_empty() {
        item.insert("documentTitle".into(), Raw::String(document.title.clone()));
    }
    if let Some(uri) = document.uri() {
        item.insert("documentUri".into(), Raw::String(uri.into()));
    }
    if !document.attributes.is_empty() {
        item.insert(
            "documentAttributes".into(),
            attributes::stored(&document.attributes),
        );
    }
    Raw::Object(item)
}

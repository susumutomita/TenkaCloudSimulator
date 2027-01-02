//! Local question set drafts and immutable versions. No feed or schedule work.
use super::{Attachment, Fields, Hook, Input, Lookup, Projection, Raw, Result, attach, page, read};
use crate::{
    raw::{self, Fault},
    store::{self, Row, write},
    value::stamp,
};
use rusqlite::Transaction;
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;

const LISTS: [&str; 3] = ["yesNo", "yesNoPerOption", "chooseOne"];
const VERSION: &str = "questionSetVersion";
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "elementalinference.CreateQuestionSet.check",
        Hook::Check(create),
    ),
    (
        "elementalinference.Resources.questionSet.initDocument",
        Hook::Document(init),
    ),
    (
        "elementalinference.UpdateQuestionSet.merged",
        Hook::Merged(change),
    ),
    (
        "elementalinference.UpdateQuestionSet.record",
        Hook::Stored(modified),
    ),
    (
        "elementalinference.GetQuestionSet.handle",
        Hook::Handle(get),
    ),
    (
        "elementalinference.DeleteQuestionSet.checkDelete",
        Hook::Stored(released),
    ),
    (
        "elementalinference.DeleteQuestionSetVersion.checkDelete",
        Hook::Stored(released),
    ),
    (
        "elementalinference.CreateQuestionSetVersion.handle",
        Hook::Handle(publish),
    ),
    (
        "elementalinference.ListQuestionSetVersions.handle",
        Hook::Handle(versions),
    ),
];

fn array<'a>(doc: &'a Fields, key: &str) -> &'a [Raw] {
    match doc.get(key) {
        Some(Raw::Array(values)) => values,
        _ => &[],
    }
}

fn create(doc: &mut Fields) -> attach::Checked {
    if let Some(Raw::Object(tags)) = doc.get("tags")
        && tags
            .keys()
            .any(|k| k.get(..4).is_some_and(|v| v.eq_ignore_ascii_case("aws:")))
    {
        return Err(Fault::invalid("Tag keys starting with aws: are reserved.").into());
    }
    check(doc)
}

fn check(doc: &Fields) -> attach::Checked {
    let mut names = BTreeSet::new();
    let mut scored = 0;
    for list in LISTS {
        for item in array(doc, list) {
            let Raw::Object(q) = item else {
                return Err(Fault::invalid("Expected a question.").into());
            };
            let name = attach::text(q, "name");
            if !names.insert(name) {
                return Err(Fault::invalid(format!(
                    "{list}: the question name {name} is used twice."
                ))
                .into());
            }
            if attach::text(q, "question").len() > 256 {
                return Err(Fault::invalid(format!(
                    "{list}: the text of question {name} is longer than 256 bytes."
                ))
                .into());
            }
            let opts = array(q, "options");
            let mut keys = BTreeSet::new();
            let mut texts = BTreeSet::new();
            for opt in opts {
                let Raw::Object(o) = opt else {
                    return Err(Fault::invalid("Expected an option.").into());
                };
                let key = attach::text(o, "name");
                let text = attach::text(o, "text");
                if text.len() > 16 {
                    return Err(Fault::invalid(format!(
                        "The text of option {key} of question {name} is longer than 16 bytes."
                    ))
                    .into());
                }
                if !keys.insert(key) || !texts.insert(text.to_lowercase()) {
                    return Err(Fault::invalid(format!(
                        "The options of question {name} must have different names and texts."
                    ))
                    .into());
                }
            }
            scored += if list == "yesNoPerOption" {
                opts.len()
            } else {
                1
            };
        }
    }
    match scored {
        0 => Err(Fault::invalid("A question set needs at least one question.").into()),
        1..=100 => Ok(()),
        _ => Err(Fault::invalid(format!(
            "A question set has at most 100 scored items; this one has {scored}."
        ))
        .into()),
    }
}

fn digest(doc: &mut Fields) {
    let mut content = Fields::new();
    for key in LISTS {
        if array(doc, key).is_empty() {
            doc.remove(key);
        }
    }
    for key in ["name"].into_iter().chain(LISTS) {
        if let Some(v) = doc.get(key) {
            content.insert(key.into(), v.clone());
        }
    }
    // The model allows only checked strings and arrays of objects here.
    let bytes = raw::encode(&Raw::Object(content)).expect("validated question set");
    doc.insert(
        "sha256".into(),
        Raw::String(
            Sha256::digest(bytes)
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect(),
        ),
    );
}

fn init(doc: &mut Fields) {
    doc.insert("references".into(), Raw::Array(vec![]));
    digest(doc);
}

fn change(doc: &mut Fields, _: &Fields) -> attach::Checked {
    check(doc)?;
    let old = doc.remove("sha256");
    digest(doc);
    if old.as_ref() != doc.get("sha256") {
        doc.remove("lastModifiedAt");
    }
    Ok(())
}

fn modified(q: &mut Lookup, _: &Transaction, row: &mut Row) -> Result<()> {
    row.document
        .entry("lastModifiedAt".into())
        .or_insert_with(|| Raw::String(stamp::format(q.env.now)));
    Ok(())
}

fn released(_: &mut Lookup, tx: &Transaction, row: &mut Row) -> Result<()> {
    let versions = if row.kind == VERSION {
        vec![]
    } else {
        read::list(tx, &row.service, &row.region, VERSION, &row.id)?
    };
    let count = versions
        .iter()
        .chain(std::iter::once(&*row))
        .flat_map(|r| array(&r.document, "references"))
        .filter_map(|v| {
            if let Raw::String(id) = v {
                Some(id)
            } else {
                None
            }
        })
        .collect::<BTreeSet<_>>()
        .len();
    if count > 0 {
        return Err(attach::fault(
            "conflict",
            "",
            format!("{} {} is in use by {count} feed(s).", row.kind, row.id),
        )
        .into());
    }
    Ok(())
}

fn version_output(p: &mut Projection, set: Row, mut version: Row) -> Result<Fields> {
    if let Some(latest) = set.document.get("latestVersion") {
        version
            .document
            .insert("latestVersion".into(), latest.clone());
    }
    version.tags = set.tags;
    Ok(p.output(&version)?)
}

fn get(q: &mut Lookup, _: &Input, p: &mut Projection) -> Result<Fields> {
    let (set, _) = q.lookup(attach::resource(q, "questionSet")?)?;
    let wanted = attach::text(q.input, "questionSetVersion");
    if matches!(wanted, "" | "DRAFT") {
        return Ok(p.output(&set)?);
    }
    let version = match read::find(q.db, &set.service, &set.region, VERSION, &set.id, wanted) {
        Ok(v) if v.id == wanted => v,
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(attach::missing(format!(
                "Question set {} has no version {wanted}.",
                set.id
            ))
            .into());
        }
        Err(e) => return Err(e.into()),
    };
    version_output(p, set, version)
}

fn publish(q: &mut Lookup, _: &Input, p: &mut Projection) -> Result<Fields> {
    let (before, _) = q.lookup(attach::resource(q, "questionSet")?)?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let mut set = read::find_arn(&tx, &before.service, &before.arn)?;
    let hash = attach::text(&set.document, "sha256");
    if q.input.contains_key("sha256") && attach::text(q.input, "sha256") != hash {
        return Err(attach::fault(
            "conflict",
            "",
            format!("sha256: the DRAFT has changed; its digest is {hash}."),
        )
        .into());
    }
    let rows = read::list(&tx, &set.service, &set.region, VERSION, &set.id)?;
    let latest = attach::text(&set.document, "latestVersion");
    if let Some(v) = rows
        .iter()
        .find(|v| v.id == latest && attach::text(&v.document, "sha256") == hash)
    {
        return version_output(p, set, v.clone());
    }
    if rows.len() >= 98 {
        return Err(attach::fault(
            "limit",
            "",
            "A question set has at most 98 published versions besides the DRAFT.",
        )
        .into());
    }
    let number = latest
        .parse::<u64>()
        .unwrap_or_default()
        .checked_add(1)
        .ok_or_else(attach::internal)?
        .to_string();
    let mut document = Fields::from([
        ("version".into(), Raw::String(number.clone())),
        (
            "lastModifiedAt".into(),
            Raw::String(stamp::format(q.env.now)),
        ),
        ("references".into(), Raw::Array(vec![])),
    ]);
    for key in ["arn", "id", "name", "sha256"].into_iter().chain(LISTS) {
        if let Some(v) = set.document.get(key) {
            document.insert(key.into(), v.clone());
        }
    }
    if let Some(description) = q.input.get("description") {
        document.insert("description".into(), description.clone());
    }
    let version = Row {
        service: set.service.clone(),
        region: set.region.clone(),
        kind: VERSION.into(),
        parent: set.id.clone(),
        id: number.clone(),
        name: number.clone(),
        arn: format!("{}/version/{number}", set.arn),
        document,
        seq: write::next_seq(&tx)?,
        ..Default::default()
    };
    write::insert_unchecked(&tx, &version)?;
    set.document
        .insert("latestVersion".into(), Raw::String(number));
    write::update_row(&tx, &set)?;
    let output = version_output(p, set, version)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(output)
}

fn versions(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let set = q
        .parent_row(attach::resource(q, VERSION)?)?
        .ok_or_else(attach::internal)?;
    q.auth.authorize(&set.arn)?;
    let mut rows = read::list(q.db, &set.service, &set.region, VERSION, &set.id)?;
    let token = attach::text(q.input, "nextToken");
    let number = |r: &Row| r.id.parse::<i64>().unwrap_or_default();
    if token.is_empty() {
        rows.push(set.clone());
    } else {
        let after =
            page::page_after(token, q.call.name, &set.region, &set.id).ok_or_else(|| {
                attach::fault("token", "", "Invalid pagination token for this request.")
            })?;
        rows.retain(|r| after == 0 || number(r) < after);
    }
    rows.reverse();
    let limit = match q.input.get("maxResults") {
        Some(Raw::Number(n)) => n.parse::<usize>().unwrap_or(100).max(1),
        _ => 100,
    };
    let mut fields = Fields::new();
    if rows.len() > limit {
        let after = if rows[limit - 1].kind == VERSION {
            number(&rows[limit - 1])
        } else {
            0
        };
        fields.insert(
            "nextToken".into(),
            Raw::String(page::page_token(q.call.name, &set.region, &set.id, after)),
        );
        rows.truncate(limit);
    }
    let items = rows
        .into_iter()
        .map(|r| {
            Raw::Object(
                r.document
                    .into_iter()
                    .filter(|(k, _)| {
                        matches!(
                            k.as_str(),
                            "version" | "description" | "lastModifiedAt" | "sha256"
                        )
                    })
                    .collect(),
            )
        })
        .collect();
    fields.insert("versions".into(), Raw::Array(items));
    Ok(fields)
}

//! The lists of key-values, of their keys and labels, and of their revisions.
use super::{
    key_value::FIELDS,
    problem::{NO_RANGE, Result, invalid},
    request::{Answer, Call, header, unknown_place},
    store::{Source, name, wire},
};
use http::StatusCode;
use serde_json::{Value, json};
use tenka_sim_rules::azure::appconfig::{
    PAGE,
    filter::{Filter, Matcher},
};

impl Call<'_> {
    fn matcher(&self, revisions: bool) -> Result<Matcher> {
        let (key, label) = (self.param("key"), self.given("label"));
        Ok(Matcher::new("", key, label, self.tags(), revisions)?)
    }
}

/// The key-values of the store or of one snapshot.
pub fn key_values(call: &Call<'_>) -> Result<Answer> {
    let mut source = match call.given("snapshot") {
        None => call.current(),
        Some(_)
            if ["key", "label", "tags"]
                .iter()
                .any(|f| call.given(f).is_some()) =>
        {
            return Err(invalid(
                "snapshot",
                "A snapshot is listed without other filters.",
            ));
        }
        Some(name) => Source::new(
            "azure_appconfig_snapshot_items WHERE snapshot=?",
            call.snapshot(name)?.seq,
        ),
    };
    let matcher = call.matcher(false)?;
    let fields = call.selected(FIELDS)?;
    if let Some([key, label]) = call.after()? {
        source = source.and(
            "(key,label)>(?,?)",
            [Box::new(key) as _, Box::new(label) as _],
        );
    }
    let (mut items, mut last, mut next) = (Vec::new(), Value::Null, None);
    call.scan(source, "key,label", |kv| {
        if !matcher.matches(&kv) {
            return Ok(true);
        }
        if items.len() == PAGE {
            next = Some(last.take());
            return Ok(false);
        }
        items.push(fields.of(wire(&kv)));
        last = json!([kv.key, kv.label]);
        Ok(true)
    })?;
    call.page("kvset", "/kv", items, next)
}

pub fn keys(call: &Call<'_>) -> Result<Answer> {
    names(call, "key", "keyset", "/keys")
}

pub fn labels(call: &Call<'_>) -> Result<Answer> {
    names(call, "label", "labelset", "/labels")
}

/// The keys or the labels in use, each once.
fn names(call: &Call<'_>, column: &str, kind: &'static str, list: &str) -> Result<Answer> {
    let wanted = match call.param("name") {
        b"" => b"*",
        name => name,
    };
    let filter = Filter::parse("name", wanted, false)?;
    call.selected(&["name"])?;
    let mut source = call.current();
    if let Some([after]) = call.after()? {
        source = source.and(&format!("{column}>?"), [Box::new(after) as _]);
    }
    let mut statement = call.tx.prepare(&format!(
        "SELECT DISTINCT {column} FROM {} ORDER BY 1",
        source.from
    ))?;
    let mut rows = statement.query(rusqlite::params_from_iter(source.values))?;
    let (mut items, mut last, mut next) = (Vec::new(), String::new(), None);
    while let Some(row) = rows.next()? {
        let value: String = row.get(0)?;
        if !filter.matches(&value) {
            continue;
        }
        if items.len() == PAGE {
            next = Some(json!([last]));
            break;
        }
        items.push(json!({"name": name(&value)}));
        last = value;
    }
    call.page(kind, list, items, next)
}

/// The states of key-values, the newest first.
pub fn revisions(call: &Call<'_>) -> Result<Answer> {
    let matcher = call.matcher(true)?;
    let fields = call.selected(FIELDS)?;
    let place = call.after()?;
    let mut source = Source::new(
        "azure_appconfig_revisions WHERE store=?",
        call.store.clone(),
    );
    if let Some(at) = call.target.at {
        source = source.and("modified<=?", [Box::new(at) as _]);
    }
    let range = item_range(&header(call.http, http::header::RANGE))?;
    if let Some([place]) = place {
        if range.is_some() {
            return Err(invalid(
                "Range",
                "A range is of the whole list, not of a page.",
            ));
        }
        // The place is a number, because the revision itself can be gone by now.
        let seq: i64 = place.parse().map_err(|_| unknown_place())?;
        source = source.and("seq<?", [Box::new(seq) as _]);
    }
    let (mut items, mut last, mut next) = (Vec::new(), String::new(), None);
    let mut total = 0;
    call.scan(source, "seq DESC", |kv| {
        if !matcher.matches(&kv) {
            return Ok(true);
        }
        total += 1;
        if let Some((first, end)) = range {
            if total > first && total <= end.wrapping_add(1) && items.len() < PAGE {
                items.push(fields.of(wire(&kv)));
            }
            return Ok(true);
        }
        if items.len() == PAGE {
            next = Some(std::mem::take(&mut last));
            return Ok(false);
        }
        items.push(fields.of(wire(&kv)));
        last = kv.etag;
        Ok(true)
    })?;
    if range.is_some() && items.is_empty() {
        return Err(NO_RANGE);
    }
    let count = items.len() as i64;
    let next = match next {
        Some(etag) => Some(json!([call.revision(&etag)?.to_string()])),
        None => None,
    };
    let mut answer = call.page("kvset", "/revisions", items, next)?;
    let headers = &mut answer.headers;
    headers.push((http::header::ACCEPT_RANGES, "items".into()));
    if let Some((first, _)) = range.filter(|_| answer.status == StatusCode::OK) {
        answer.status = StatusCode::PARTIAL_CONTENT;
        let shown = format!("items {first}-{}/{total}", first + count - 1);
        headers.push((http::header::CONTENT_RANGE, shown));
    }
    Ok(answer)
}

/// Read "items=first-last", where the last can be missing. A page is the most
/// that a range returns.
fn item_range(header: &str) -> Result<Option<(i64, i64)>> {
    if header.is_empty() {
        return Ok(None);
    }
    let read = || {
        let range = header.strip_prefix("items=")?;
        let (first, last) = range.split_once('-').unwrap_or((range, ""));
        let first: i64 = first.parse().ok()?;
        let end = match last {
            "" => first.wrapping_add(PAGE as i64 - 1),
            last => last.parse().ok()?,
        };
        (first >= 0 && end >= first).then_some((first, end))
    };
    match read() {
        None => Err(invalid("Range", "The range must be items=first-last.")),
        range => Ok(range),
    }
}

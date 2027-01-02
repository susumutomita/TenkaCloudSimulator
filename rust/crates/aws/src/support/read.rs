//! Paging uses the Go store's query identity and exclusive sequence boundary.
use super::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use serde::Serialize;
use sha2::{Digest, Sha256};

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Page {
    filter: [u8; 32],
    before: i64,
}

fn filter(operation: &str, author: &str, input: &Input) -> Result<[u8; 32]> {
    // Preserve encoding/json's field order, nil slices, omitted serviceCode and HTML escaping.
    let mut ids = input.case_id_list.clone();
    ids.sort();
    let query = Input {
        case_id: input.case_id.clone(),
        case_id_list: ids,
        display_id: input.display_id.clone(),
        include_resolved_cases: input.include_resolved_cases,
        include_communications: input.include_communications,
        after_time: input.after_time.clone(),
        before_time: input.before_time.clone(),
        ..Input::default()
    };
    let encoded = serde_json::to_string(&query).map_err(|_| Error::Internal)?;
    let encoded = encoded
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029");
    let mut hash = Sha256::new();
    hash.update(operation);
    hash.update([0]);
    hash.update(author);
    hash.update([0]);
    hash.update(encoded);
    Ok(hash.finalize().into())
}
fn mac(key: &[u8; 32], body: &[u8]) -> Result<Hmac<Sha256>> {
    let mut signer = Hmac::<Sha256>::new_from_slice(key).map_err(|_| Error::Internal)?;
    signer.update(body);
    Ok(signer)
}
fn boundary(key: &[u8; 32], token: &str, expected: [u8; 32]) -> Result<i64> {
    if token.is_empty() {
        return Ok(i64::MAX);
    }
    if token.len() > 2048 {
        return Err(Error::Invalid);
    }
    let bytes = URL_SAFE_NO_PAD.decode(token).map_err(|_| Error::Invalid)?;
    let (body, signature) = bytes.split_at(bytes.len().checked_sub(32).ok_or(Error::Invalid)?);
    mac(key, body)?
        .verify_slice(signature)
        .map_err(|_| Error::Invalid)?;
    let page: Page = serde_json::from_slice(body).map_err(|_| Error::Invalid)?;
    if page.filter != expected || page.before <= 0 {
        return Err(Error::Invalid);
    }
    Ok(page.before)
}
fn reply(
    key: &[u8; 32],
    filter: [u8; 32],
    name: &str,
    mut items: Vec<(i64, Value)>,
    limit: usize,
) -> Result<Value> {
    let mut result = json!({});
    if items.len() > limit {
        items.truncate(limit);
        let page = Page {
            filter,
            before: items[limit - 1].0,
        };
        let mut bytes = serde_json::to_vec(&page).map_err(|_| Error::Internal)?;
        let tag = mac(key, &bytes)?.finalize().into_bytes();
        bytes.extend_from_slice(&tag);
        result["nextToken"] = json!(URL_SAFE_NO_PAD.encode(bytes));
    }
    result[name] = Value::Array(items.into_iter().map(|(_, v)| v).collect());
    Ok(result)
}
fn moment(s: &str) -> Result<Option<OffsetDateTime>> {
    if s.is_empty() {
        return Ok(None);
    }
    OffsetDateTime::parse(s, &Rfc3339)
        .map(Some)
        .map_err(|_| Error::Invalid)
}
fn messages(
    store: &Store<'_>,
    tx: &Transaction<'_>,
    input: &Input,
    limit: usize,
    check_case: Option<i64>,
) -> Result<Value> {
    let filter = filter("DescribeCommunications", store.author, input)?;
    let before = boundary(store.paging_key, &input.next_token, filter)?;
    if let Some(cutoff) = check_case {
        status(tx, &input.case_id, cutoff)?;
    }
    let (after, until) = (moment(&input.after_time)?, moment(&input.before_time)?);
    if matches!((after,until),(Some(a),Some(b)) if a>b) {
        return Err(Error::Invalid);
    }
    let lower = after.map_or(i64::MIN, |t| {
        micros(t) + i64::from(t.nanosecond() % 1000 != 0)
    });
    let upper = until.map_or(i64::MAX, micros);
    let mut query = tx.prepare(
        "SELECT sequence,created_us,body,author FROM aws_support_communications
         WHERE case_id=? AND sequence<? AND created_us BETWEEN ? AND ?
         ORDER BY sequence DESC LIMIT ?",
    )?;
    let mut rows = query.query(params![
        input.case_id,
        before,
        lower,
        upper,
        limit as i64 + 1
    ])?;
    let mut files = tx.prepare(
        "SELECT attachment_id,name FROM aws_support_attachments WHERE sequence=? ORDER BY position",
    )?;
    let mut items = Vec::new();
    while let Some(row) = rows.next()? {
        let seq = row.get(0)?;
        let mut item = json!({"caseId":input.case_id,"body":row.get::<_,String>(2)?,"timeCreated":timestamp(row.get(1)?)?,"submittedBy":row.get::<_,String>(3)?});
        let attached = files
            .query_map([seq], |r| {
                Ok(json!({"attachmentId":r.get::<_,String>(0)?,"fileName":r.get::<_,String>(1)?}))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        if !attached.is_empty() {
            item["attachmentSet"] = Value::Array(attached)
        }
        items.push((seq, item));
    }
    reply(store.paging_key, filter, "communications", items, limit)
}
pub(super) fn list(
    store: &Store<'_>,
    tx: &Transaction<'_>,
    operation: &str,
    input: &Input,
    cutoff: i64,
) -> Result<Value> {
    let limit = if input.max_results == 0 {
        100
    } else {
        input.max_results
    };
    if operation == "DescribeCommunications" {
        if input.case_id.is_empty() {
            return Err(Error::Invalid);
        }
        return messages(store, tx, input, limit, Some(cutoff));
    }
    let filter = filter(operation, store.author, input)?;
    let before = boundary(store.paging_key, &input.next_token, filter)?;
    if input.case_id_list.len() > 100 {
        return Err(Error::Invalid);
    }
    let display = if input.display_id.is_empty() {
        None
    } else {
        let id = input
            .display_id
            .parse::<i64>()
            .map_err(|_| Error::Invalid)?;
        if id <= 0 || id.to_string() != input.display_id {
            return Err(Error::Invalid);
        }
        Some(id)
    };
    for id in &input.case_id_list {
        status(tx, id, cutoff)?;
    }
    let mut query = tx.prepare(
        "SELECT display_id,c.case_id,subject,status,language,created_us,service_code
         FROM aws_support_cases c LEFT JOIN aws_support_case_services USING(case_id)
         WHERE display_id<? AND created_us>=? AND (? OR status<>'resolved')
         AND (?4 IS NULL OR display_id=?4) ORDER BY display_id DESC",
    )?;
    let mut rows = query.query(params![
        before,
        cutoff,
        input.include_resolved_cases,
        display
    ])?;
    let mut items = Vec::new();
    while let Some(row) = rows.next()? {
        let case_id: String = row.get(1)?;
        if !input.case_id_list.is_empty() && !input.case_id_list.contains(&case_id) {
            continue;
        }
        let id: i64 = row.get(0)?;
        let mut item = json!({"caseId":case_id,"displayId":id.to_string(),"subject":row.get::<_,String>(2)?,
 "status":row.get::<_,String>(3)?,"language":row.get::<_,String>(4)?,"timeCreated":timestamp(row.get(5)?)?});
        if let Some(code) = row.get::<_, Option<String>>(6)? {
            item["serviceCode"] = json!(code)
        }
        if input.include_communications != Some(false) {
            item["recentCommunications"] = messages(
                store,
                tx,
                &Input {
                    case_id,
                    ..Input::default()
                },
                5,
                None,
            )?;
        }
        items.push((id, item));
        if items.len() > limit {
            break;
        }
    }
    reply(store.paging_key, filter, "cases", items, limit)
}

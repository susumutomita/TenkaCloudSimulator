//! Regional, read-only views of the operator's synthetic account records.
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use rusqlite::Row;
use serde_json::{Value, json};
use sha2::Sha256;
use tenka_sim_aws_catalog::{
    attach::{self, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::Canonical,
};

fn account(row: &Row<'_>, base: &str) -> rusqlite::Result<Value> {
    let id: String = row.get(0)?;
    let destinations: String = row.get(3)?;
    let events: Value = serde_json::from_str(&destinations).map_err(|e| {
        rusqlite::Error::FromSqlConversionFailure(3, rusqlite::types::Type::Text, Box::new(e))
    })?;
    Ok(json!({
        "arn":format!("{base}waba/{id}"), "id":format!("waba-{id}"),
        "wabaId":row.get::<_,String>(1)?, "registrationStatus":"COMPLETE",
        "linkDate":row.get::<_,i64>(2)? as f64/1000., "wabaName":"",
        "eventDestinations":events
    }))
}

fn phone(row: &Row<'_>, base: &str) -> rusqlite::Result<Value> {
    let id: String = row.get(0)?;
    let number: String = row.get(2)?;
    let region: String = row.get(3)?;
    let display = match number.strip_prefix("+120655501") {
        Some(n) if n.len() == 2 && n.bytes().all(|b| b.is_ascii_digit()) => {
            format!("+1 206-555-01{n}")
        }
        _ => number.clone(),
    };
    let mut value = json!({
        "arn":format!("{base}phone-number-id/{id}"), "phoneNumberId":format!("phone-number-id-{id}"),
        "metaPhoneNumberId":row.get::<_,String>(1)?, "phoneNumber":number,
        "displayPhoneNumber":display,"displayPhoneNumberName":"","qualityRating":""
    });
    if !region.is_empty() {
        value["dataLocalizationRegion"] = region.into();
    }
    Ok(value)
}

// Bind each continuation to the same process, operation and region.
fn signature(q: &Lookup<'_, '_, '_, '_>, offset: usize) -> Result<Hmac<Sha256>> {
    let mut mac =
        Hmac::<Sha256>::new_from_slice(&attach::operator(q).key).map_err(|_| internal())?;
    mac.update(format!("socialmessaging:{}:{}:{offset}", q.call.name, q.call.region).as_bytes());
    Ok(mac)
}

fn list(q: &Lookup<'_, '_, '_, '_>, input: &Input, base: &str) -> Result<Fields> {
    let bad = || attach::fault("validation", "ValidationException", "Invalid nextToken.");
    let start = if let Some(Canonical::String(token)) = input.get("nextToken") {
        let (raw, tag) = token.split_once('.').ok_or_else(bad)?;
        let index = raw.parse::<usize>().map_err(|_| bad())?;
        if index == 0 || raw != index.to_string() {
            return Err(bad().into());
        }
        signature(q, index)?
            .verify_slice(&URL_SAFE_NO_PAD.decode(tag).map_err(|_| bad())?)
            .map_err(|_| bad())?;
        index
    } else {
        0
    };
    let size = match input.get("maxResults") {
        Some(Canonical::Integer(n)) => usize::try_from(*n).map_err(|_| internal())?,
        _ => 100,
    };
    let mut stmt = q.db.prepare(
        "SELECT id,meta_id,link_ms,destinations FROM aws_social_wabas
        WHERE region=? ORDER BY link_ms,id LIMIT ? OFFSET ?",
    )?;
    let mut items = stmt
        .query_map(
            (
                &q.call.region,
                i64::try_from(size + 1).map_err(|_| internal())?,
                i64::try_from(start).map_err(|_| bad())?,
            ),
            |r| account(r, base),
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut reply = json!({});
    if items.len() > size {
        items.truncate(size);
        let end = start.checked_add(size).ok_or_else(bad)?;
        let tag = URL_SAFE_NO_PAD.encode(signature(q, end)?.finalize().into_bytes());
        reply["nextToken"] = format!("{end}.{tag}").into();
    }
    reply["linkedAccounts"] = Value::Array(items);
    attach::reply(q, &reply)
}

pub(super) fn read(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let region = &q.call.region;
    let base = format!("arn:aws:social-messaging:{region}:{}:", q.env.account);
    if q.call.name == "ListLinkedWhatsAppBusinessAccounts" {
        q.auth.authorize("*")?;
        return list(q, input, &base);
    }
    let by_phone = q.call.name == "GetLinkedWhatsAppBusinessAccountPhoneNumber";
    let kind = if by_phone { "phone-number-id" } else { "waba" };
    let value = text(q.input, "id");
    let prefix = format!("{base}{kind}/");
    let short = value.strip_prefix(&format!("{kind}-"));
    let arn = short.map_or_else(|| value.to_owned(), |id| format!("{prefix}{id}"));
    q.auth.authorize(&arn)?;
    let missing = || {
        attach::fault(
            "notfound",
            "ResourceNotFoundException",
            "The linked resource does not exist in this Region.",
        )
    };
    let id = arn
        .strip_prefix(&prefix)
        .filter(|s| s.len() == 32 && s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f')))
        .ok_or_else(missing)?;
    let tx = q.db.unchecked_transaction()?;
    let result = if by_phone {
        let mut stmt = tx.prepare(
            "SELECT id,meta_id,number,localization,waba FROM aws_social_phones
            WHERE region=? AND id=?",
        )?;
        let mut rows = stmt.query([region.as_str(), id])?;
        let row = rows.next()?.ok_or_else(missing)?;
        json!({"phoneNumber":phone(row,&base)?,"linkedWhatsAppBusinessAccountId":format!("waba-{}",row.get::<_,String>(4)?)})
    } else {
        let mut stmt = tx.prepare(
            "SELECT id,meta_id,link_ms,destinations FROM aws_social_wabas WHERE region=? AND id=?",
        )?;
        let mut rows = stmt.query([region.as_str(), id])?;
        let mut item = account(rows.next()?.ok_or_else(missing)?, &base)?;
        let mut phones = tx.prepare(
            "SELECT id,meta_id,number,localization FROM aws_social_phones
            WHERE region=? AND waba=? ORDER BY id",
        )?;
        item["phoneNumbers"] = Value::Array(
            phones
                .query_map([region.as_str(), id], |r| phone(r, &base))?
                .collect::<rusqlite::Result<_>>()?,
        );
        json!({"account":item})
    };
    tx.commit()?;
    attach::reply(q, &result)
}

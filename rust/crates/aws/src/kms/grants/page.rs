use super::*;
use serde::{Deserialize, Serialize};

const PAGE: &str = "kmsgp1";
const BAD: Error = Error("InvalidMarkerException", "Invalid grant page marker.");

// Field order, including the capital ID, is part of the Go marker format.
#[derive(Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "PascalCase")]
struct Page {
    region: String,
    key: String,
    #[serde(rename = "FilterID")]
    filter_id: String,
    grantee: String,
    after: String,
    limit: i64,
}

pub(super) fn list(tx: &Transaction<'_>, region: &str, id: &str, input: &Input) -> Result<Value> {
    if !input.grant_id.is_empty() && !valid_id(&input.grant_id) {
        return Err(INVALID_ID);
    }
    if !input.grantee_principal.is_empty() {
        role_name(&input.grantee_principal)?;
    }
    if !(1..=100).contains(&input.limit) {
        return Err(Error::invalid());
    }
    store::read(tx, region, id)?;
    let mut page = Page {
        region: region.into(),
        key: id.into(),
        filter_id: input.grant_id.clone(),
        grantee: input.grantee_principal.clone(),
        after: String::new(),
        limit: input.limit,
    };
    let signer = token::Signer::load(tx)?;
    if !input.marker.is_empty() {
        let saved: Page = signer.open(PAGE, &input.marker).ok_or(BAD)?;
        if !valid_id(&saved.after) {
            return Err(BAD);
        }
        page.after.clone_from(&saved.after);
        if saved != page {
            return Err(BAD);
        }
    }
    let mut stmt = tx.prepare(
        "SELECT grant_id,name,created,role_arn FROM aws_kms_grants
        WHERE region=?1 AND key_id=?2 AND grant_id>?3 AND (?4='' OR grant_id=?4)
        AND (?5='' OR role_arn=?5) ORDER BY grant_id LIMIT ?6",
    )?;
    let mut rows = stmt.query(params![
        region,
        id,
        page.after,
        page.filter_id,
        page.grantee,
        page.limit + 1
    ])?;
    let mut grants = Vec::new();
    let mut marker = None;
    while let Some(row) = rows.next()? {
        let grant: String = row.get(0)?;
        let name: String = row.get(1)?;
        let created: f64 = row.get(2)?;
        let principal: String = row.get(3)?;
        if grants.len() == page.limit as usize {
            marker = Some(signer.seal(PAGE, &page)?);
            break;
        }
        page.after = grant;
        let date = if created.fract() == 0.0 && created.abs() < i64::MAX as f64 {
            json!(created as i64)
        } else {
            json!(created)
        };
        let mut item = json!({"KeyId":store::arn(region,id),"GrantId":page.after,"CreationDate":date,
            "GranteePrincipal":principal,"IssuingAccount":format!("arn:aws:iam::{ACCOUNT}:root"),"Operations":["DescribeKey"]});
        if !name.is_empty() {
            item["Name"] = Value::String(name);
        }
        grants.push(item);
    }
    let mut out = json!({"Grants":grants,"Truncated":marker.is_some()});
    if let Some(value) = marker {
        out["NextMarker"] = Value::String(value);
    }
    Ok(out)
}

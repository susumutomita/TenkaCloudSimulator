//! CloudSearch index field definitions only. No document access or indexing.
use super::*;
use rusqlite::OptionalExtension;

fn options(raw: Option<&str>) -> Result<Option<Value>> {
    raw.map(|value| {
        serde_json::from_str::<Value>(value)
            .ok()
            .filter(Value::is_object)
            .ok_or_else(|| store::Error::Invalid("invalid stored index field").into())
    })
    .transpose()
}

pub(super) fn describe(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let region = &q.call.region;
    let domain = text(q.input, "DomainName");
    q.auth.authorize(&format!(
        "arn:aws:cloudsearch:{region}:{}:domain/{domain}",
        q.env.account
    ))?;
    let seq: i64 =
        q.db.query_row(
            "SELECT seq FROM aws_catalog_resources WHERE service='cloudsearch'
        AND region=? AND kind='domain' AND parent='' AND name=?",
            [region, domain],
            |row| row.get(0),
        )
        .optional()?
        .ok_or_else(|| {
            attach::fault(
                "notfound",
                "ResourceNotFoundException",
                "The search domain does not exist.",
            )
        })?;
    let deployed_only = matches!(q.input.get("Deployed"), Some(Raw::Bool(true)));
    let mut stmt = q.db.prepare(
        "SELECT name,pending,deployed,created_ms,updated_ms,version FROM aws_cloudsearch_fields
        WHERE region=? AND domain_seq=? ORDER BY name",
    )?;
    let mut rows = stmt.query(rusqlite::params![region, seq])?;
    let mut fields = Vec::new();
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        let pending: Option<String> = row.get(1)?;
        let deployed: Option<String> = row.get(2)?;
        let changed = !deployed_only && pending != deployed;
        let pending = options(pending.as_deref())?;
        let deployed = options(deployed.as_deref())?;
        if let Some(Raw::Array(names)) = q.input.get("FieldNames")
            && !names.contains(&Raw::String(name))
        {
            continue;
        }
        if deployed_only && deployed.is_none() {
            continue;
        }
        let deleting = changed && pending.is_none();
        let selected = if deployed_only || deleting {
            deployed
        } else {
            pending
        };
        fields.push(json!({
            "Options": selected,
            "Status": {
                "CreationDate": timestamp(row.get(3)?)?,
                "UpdateDate": timestamp(row.get(4)?)?,
                "UpdateVersion": row.get::<_,i64>(5)?,
                "State": if changed {"RequiresIndexDocuments"} else {"Active"},
                "PendingDeletion":deleting
            }
        }));
    }
    attach::reply(q, &json!({"IndexFields":fields}))
}

use super::{Definitions, Error, Result, authorize, decode, validate};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;

fn cursor(region: &str, input: &Value) -> Result<(String, i64)> {
    // Only the validated ASCII family and status participate in the Go fingerprint.
    let mut filters = json!({});
    for key in ["jobDefinitionName", "status"] {
        if let Some(v) = input.get(key) {
            filters[key] = v.clone();
        }
    }
    let digest = |s: String| {
        use std::fmt::Write;
        let mut text = String::with_capacity(64);
        for byte in Sha256::digest(s) {
            write!(text, "{byte:02x}").unwrap();
        }
        text
    };
    let scope = digest(filters.to_string());
    let prefix = digest(format!("DescribeJobDefinitions\0{region}\0{scope}"))[..16].to_owned();
    let Some(token) = input.get("nextToken") else {
        return Ok((prefix, 0));
    };
    let seq = token
        .as_str()
        .and_then(|s| s.strip_prefix(&prefix))
        .filter(|s| {
            s.len() == 16
                && s.bytes()
                    .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
        })
        .and_then(|s| i64::from_str_radix(s, 16).ok())
        .ok_or_else(|| Error::Invalid("Invalid pagination token for this request.".into()))?;
    Ok((prefix, seq))
}
impl Definitions<'_> {
    pub fn describe(
        &self,
        input: &Value,
        mut check: impl FnMut(&str, &str) -> bool,
    ) -> Result<Value> {
        authorize(&mut check, "batch:DescribeJobDefinitions", "*")?;
        let mut selected = BTreeSet::new();
        if let Some(v) = input.get("jobDefinitions") {
            let message = "Provide 1 to 100 jobDefinitions identifiers without other filters or page members.";
            let ids = v
                .as_array()
                .filter(|ids| {
                    (1..=100).contains(&ids.len())
                        && input.as_object().is_some_and(|o| o.len() == 1)
                })
                .ok_or_else(|| Error::Invalid(message.into()))?;
            for id in ids {
                selected.insert(validate::revision(id, true)?);
            }
        }
        let name = input
            .get("jobDefinitionName")
            .map(validate::family)
            .transpose()?;
        let status = input.get("status");
        if status.is_some_and(|s| s != "ACTIVE" && s != "INACTIVE") {
            return Err(Error::Invalid(
                "The status filter must be ACTIVE or INACTIVE.".into(),
            ));
        }
        let limit = input
            .get("maxResults")
            .map_or(Some(100), Value::as_u64)
            .filter(|n| (1..=100).contains(n))
            .ok_or_else(|| Error::Invalid("maxResults must be between 1 and 100.".into()))?;
        let (prefix, after) = cursor(self.region, input)?;
        let mut stmt = self.db.prepare(
            "SELECT seq,id,arn,document,tags FROM aws_catalog_resources
              WHERE service='batch' AND region=? AND kind='jobDefinition' AND parent='' AND seq>?
              ORDER BY seq",
        )?;
        let mut rows = stmt.query((self.region, after))?;
        let mut page = Vec::new();
        let mut result = json!({});
        let mut last = after;
        while let Some(r) = rows.next()? {
            if !selected.is_empty()
                && !selected.contains(r.get::<_, String>(1)?.as_str())
                && !selected.contains(r.get::<_, String>(2)?.as_str())
            {
                continue;
            }
            let mut doc = decode(&r.get::<_, String>(3)?)?;
            if name.is_some_and(|n| doc["jobDefinitionName"] != n)
                || status.is_some_and(|s| &doc["status"] != s)
            {
                continue;
            }
            if page.len() as u64 == limit {
                result["nextToken"] = json!(format!("{prefix}{last:016x}"));
                break;
            }
            last = r.get(0)?;
            doc["tags"] = decode(&r.get::<_, String>(4)?)?;
            page.push(doc);
        }
        result["jobDefinitions"] = Value::Array(page);
        Ok(result)
    }
}

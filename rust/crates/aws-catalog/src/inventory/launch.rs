//! Launch Wizard deployment summaries, independent of the optional workload catalog.
use super::*;

pub(super) fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let mut filters = Vec::new();
    if let Some(Raw::Array(items)) = q.input.get("filters") {
        for item in items {
            let Raw::Object(f) = item else {
                return Err(crate::authorize::internal().into());
            };
            let key = text(f, "name");
            if key.is_empty() {
                return Err(
                    Failure::from(crate::raw::Fault::invalid("Each filter needs a name.")).into(),
                );
            }
            filters.push((key, f.get("values")));
        }
    }
    q.auth.authorize("*")?;
    let call = q.call;
    let scope = store::fingerprint(input, &["nextToken", "maxResults"]).map_err(Failure::from)?;
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => page::page_after(token, call.name, &call.region, &scope)
            .ok_or_else(|| {
                Failure::from(crate::raw::Fault::invalid(
                    "The next token does not match this request.",
                ))
            })?,
        _ => 0,
    };
    let size = limit(input, 100);
    // Check the stored maps without returning their contents in the summary.
    let mut stmt = q.db.prepare(
        "SELECT seq,id,name,workload,pattern,status,created_ms,
       json_type(specifications)='object' AND json_type(tags)='object'
       AND NOT EXISTS(SELECT 1 FROM json_each(specifications) WHERE type NOT IN ('text','null'))
       AND NOT EXISTS(SELECT 1 FROM json_each(tags) WHERE type NOT IN ('text','null'))
       FROM aws_lw_deployments WHERE region=? ORDER BY seq",
    )?;
    let mut rows = stmt.query([&call.region])?;
    let mut items = Vec::new();
    let mut last = 0;
    let mut out = json!({});
    while let Some(r) = rows.next()? {
        let seq: i64 = r.get(0)?;
        let workload: String = r.get(3)?;
        let status: String = r.get(5)?;
        if !r.get::<_, bool>(7)?
            || !call.service.model().shapes["DeploymentStatus"]
                .choices
                .contains(&status)
        {
            return Err(store::Error::Invalid("invalid stored Launch Wizard deployment").into());
        }
        let matches = filters.iter().all(|(key, values)| {
            let want = if *key == "DEPLOYMENT_STATUS" {
                &status
            } else {
                &workload
            };
            let Some(Raw::Array(list)) = values else {
                return false;
            };
            list.iter()
                .any(|value| matches!(value,Raw::String(s) if s==want))
        });
        if seq <= after || !matches {
            continue;
        }
        if items.len() == size {
            out["nextToken"] = json!(page::page_token(call.name, &call.region, &scope, last));
            continue;
        }
        last = seq;
        items.push(json!({
            "id": r.get::<_, String>(1)?, "name": r.get::<_, String>(2)?,
            "workloadName": workload, "patternName": r.get::<_, String>(4)?,
            "status": status, "createdAt": timestamp(r.get(6)?)?
        }));
    }
    out["deployments"] = Value::Array(items);
    attach::reply(q, &out)
}

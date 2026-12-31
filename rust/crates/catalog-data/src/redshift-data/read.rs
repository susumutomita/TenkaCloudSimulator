use super::*;
use hmac::{Hmac, KeyInit, Mac};
use rusqlite::named_params;
use sha2::Sha256;

pub(super) fn single(q: &Lookup, now: i64) -> Result<Value> {
    let id = field(q.input, "Id");
    let mut stmt =
        q.db.prepare(
            "SELECT cluster,workgroup,db_user,database,query,status,error,result,result_rows,
                created_ms,updated_ms FROM aws_redshift_data_statements
         WHERE id=? AND region=? AND principal=? AND created_ms>?",
        )
        .map_err(store::Error::from)?;
    let mut rows = stmt
        .query(params![
            id,
            q.call.region,
            q.call.principal,
            rules::statement_cutoff(now)
        ])
        .map_err(store::Error::from)?;
    let r = rows
        .next()
        .map_err(store::Error::from)?
        .ok_or_else(|| missing(id, "Query does not exist.".into()))?;
    let s = |i: usize| r.get::<_, String>(i).map_err(store::Error::from);
    let n = |i: usize| r.get::<_, i64>(i).map_err(store::Error::from);
    let status = s(5)?;
    let result: Option<String> = r.get(7).map_err(store::Error::from)?;
    match q.call.name {
        "DescribeStatement" => {
            let mut out = json!({
                "Id": id, "Database": s(3)?, "QueryString": s(4)?, "Status": status,
                "CreatedAt": stamp(n(9)?)?, "UpdatedAt": stamp(n(10)?)?,
                "HasResultSet": result.is_some(), "ResultRows": n(8)?,
                "ResultSize": -1, "ResultFormat": "JSON"
            });
            if let Some(e) = r.get::<_, Option<String>>(6).map_err(store::Error::from)? {
                out["Error"] = json!(e);
            }
            target(&mut out, &s(0)?, &s(2)?, &s(1)?);
            Ok(out)
        }
        "GetStatementResult" => {
            if q.input.contains_key("NextToken") {
                return Err(invalid("The NextToken was not issued for this statement result.").into());
            }
            let data=result.ok_or_else(||invalid(format!("Query does not have result: the statement status is {status}.")))?;
            let columns:Vec<input::Column>=serde_json::from_str(&data).map_err(|_|internal())?;
            let mut metadata=vec![];
            let mut record=vec![];
            for c in columns {
                metadata.push(json!({
                    "isCaseSensitive": false, "isCurrency": false, "isSigned": true,
                    "label": c.name, "name": c.name, "nullable": 1, "precision": 10,
                    "scale": 0, "schemaName": "", "tableName": "", "typeName": "int4",
                    "length": 0
                }));
                record.push(json!({"longValue": c.value}));
            }
            Ok(json!({"Records": [record], "ColumnMetadata": metadata, "TotalNumRows": 1}))
        }
        "CancelStatement" => Err(invalid(format!(
            "Could not cancel a query that is already in {status} state: the simulator completes every statement when it is submitted, so no statement is ever running."
        )).into()),
        _ => Err(internal().into())
    }
}

struct Page<'a> {
    key: &'a [u8; 32],
    region: &'a str,
    principal: &'a str,
    scope: String,
}
impl Page<'_> {
    fn sign(&self, ms: i64, seq: i64) -> String {
        use std::fmt::Write;
        let mut position = format!("{ms}.{seq}");
        let mut mac = Hmac::<Sha256>::new_from_slice(self.key).expect("32-byte key");
        for s in [self.region, self.principal, &self.scope] {
            mac.update(s.as_bytes());
            mac.update(&[0]);
        }
        mac.update(position.as_bytes());
        position.push('.');
        for b in &mac.finalize().into_bytes()[..16] {
            write!(position, "{b:02x}").unwrap();
        }
        position
    }
    fn boundary(&self, token: &str) -> Option<(i64, i64)> {
        let mut parts = token.split('.');
        let ms = parts.next()?.parse().ok()?;
        let seq = parts.next()?.parse().ok()?;
        constant_time_eq::constant_time_eq(token.as_bytes(), self.sign(ms, seq).as_bytes())
            .then_some((ms, seq))
    }
}

pub(super) fn list(q: &Lookup, input: &Input, key: &[u8; 32], now: i64) -> Result<Value> {
    let page = Page {
        key,
        region: &q.call.region,
        principal: q.call.principal,
        scope: store::fingerprint(input, &["NextToken", "MaxResults"]).map_err(Failure::from)?,
    };
    let (ms, seq) = match get(q.input, "NextToken") {
        Some(t) => page
            .boundary(t)
            .ok_or_else(|| invalid("The NextToken was not issued for this request."))?,
        None => (i64::MAX, i64::MAX),
    };
    let max = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n.parse().ok(),
        _ => None,
    };
    let (status, limit) = rules::list_options(get(q.input, "Status"), max);
    let mut stmt = q.db.prepare(
        "SELECT id,query,status,created_ms,updated_ms,statement_name,rowid
         FROM aws_redshift_data_statements
         WHERE region=:region AND principal=:principal AND created_ms>:expiry
           AND (:status='ALL' OR status=:status)
           AND (:name='' OR substr(CAST(statement_name AS BLOB),1,length(CAST(:name AS BLOB)))=CAST(:name AS BLOB))
           AND (:cluster IS NULL OR cluster=:cluster)
           AND (:group IS NULL OR workgroup=:group OR workgroup_arn=:group)
           AND (:db IS NULL OR database=:db)
           AND (created_ms,rowid)<(:ms,:seq)
         ORDER BY created_ms DESC,rowid DESC LIMIT :limit",
    ).map_err(store::Error::from)?;
    let mut rows = stmt
        .query(named_params! {
            ":region": page.region, ":principal": page.principal, ":expiry": rules::statement_cutoff(now),
            ":status": status, ":name": field(q.input, "StatementName"),
            ":cluster": get(q.input, "ClusterIdentifier"), ":group": get(q.input, "WorkgroupName"),
            ":db": get(q.input, "Database"), ":ms": ms, ":seq": seq, ":limit": limit + 1
        })
        .map_err(store::Error::from)?;
    let mut items = vec![];
    let mut last = (0, 0);
    let mut out = json!({});
    while let Some(r) = rows.next().map_err(store::Error::from)? {
        if items.len() == limit as usize {
            out["NextToken"] = json!(page.sign(last.0, last.1));
            break;
        }
        let created = r.get(3).map_err(store::Error::from)?;
        let updated = r.get(4).map_err(store::Error::from)?;
        let s = |i: usize| r.get::<_, String>(i).map_err(store::Error::from);
        let mut item = json!({
            "Id": s(0)?, "QueryString": s(1)?, "Status": s(2)?,
            "CreatedAt": stamp(created)?, "UpdatedAt": stamp(updated)?,
            "IsBatchStatement": false, "ResultFormat": "JSON"
        });
        if let Some(name) = r.get::<_, Option<String>>(5).map_err(store::Error::from)? {
            item["StatementName"] = json!(name);
        }
        items.push(item);
        last = (created, r.get(6).map_err(store::Error::from)?);
    }
    out["Statements"] = Value::Array(items);
    Ok(out)
}

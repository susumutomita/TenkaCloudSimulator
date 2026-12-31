//! Batch job definition metadata only. The caller supplies authenticated
//! account/region, catalog shape-checked input and the request's IAM check.
mod describe;
mod validate;
use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde_json::{Value, json};

#[derive(Debug, PartialEq)]
pub enum Error {
    Invalid(String),
    Denied,
    Limit(&'static str),
    Conflict,
    Storage,
}
type Result<T> = std::result::Result<T, Error>;
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
pub struct Definitions<'a> {
    pub db: &'a mut Connection,
    pub region: &'a str,
    pub account: &'a str,
}

fn authorize(check: &mut impl FnMut(&str, &str) -> bool, action: &str, target: &str) -> Result<()> {
    if check(action, target) {
        Ok(())
    } else {
        Err(Error::Denied)
    }
}

fn decode(s: &str) -> Result<Value> {
    serde_json::from_str::<Value>(s)
        .ok()
        .filter(Value::is_object)
        .ok_or(Error::Storage)
}
// Go's encoding/json escapes these characters before measuring the UTF-8 budget.
fn encode(doc: &Value) -> Result<String> {
    let text = doc
        .to_string()
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029");
    if text.len() > 65536 {
        return Err(Error::Limit(
            "The resource description exceeds the simulator's 64 KiB metadata limit.",
        ));
    }
    Ok(text)
}

fn budget(db: &Connection) -> Result<()> {
    let size: i64 = db.query_row(
        "SELECT (SELECT COALESCE(sum(length(document)+length(tags)),0)
                   FROM aws_catalog_resources) +
                (SELECT COALESCE(sum(length(CAST(description AS BLOB))+200),0)
                   FROM aws_ec2_prefix_list_entries)",
        [],
        |r| r.get(0),
    )?;
    if size > 32 << 20 {
        return Err(Error::Limit(
            "The simulator catalog metadata budget is exhausted.",
        ));
    }
    Ok(())
}

fn tags(text: &str) -> Result<Value> {
    let values = decode(text)?;
    if !values
        .as_object()
        .is_some_and(|m| m.values().all(Value::is_string))
    {
        return Err(Error::Storage);
    }
    Ok(values)
}

struct Revision {
    seq: i64,
    id: String,
    arn: String,
    document: Value,
    tags: Value,
}

// As in the Go catalog, validate the bounded regional snapshot before filtering.
// A corrupt row must not turn into a partial page or allow another allocation.
fn revisions(db: &Connection, region: &str) -> Result<Vec<Revision>> {
    let mut stmt = db.prepare(
        "SELECT seq,id,arn,document,tags FROM aws_catalog_resources
          WHERE service='batch' AND region=? AND kind='jobDefinition' AND parent=''
          ORDER BY seq",
    )?;
    let mut rows = stmt.query([region])?;
    let mut saved = Vec::new();
    while let Some(row) = rows.next()? {
        saved.push(Revision {
            seq: row.get(0)?,
            id: row.get(1)?,
            arn: row.get(2)?,
            document: decode(&row.get::<_, String>(3)?)?,
            tags: tags(&row.get::<_, String>(4)?)?,
        });
    }
    Ok(saved)
}

fn next_revision(db: &Connection, region: &str, name: &str) -> Result<i64> {
    let docs = revisions(db, region)?;
    if docs.len() >= 50 {
        return Err(Error::Limit(
            "The simulator job definition revision limit for this region is exhausted.",
        ));
    }
    let mut next = 1;
    for row in docs {
        let doc = row.document;
        if doc["jobDefinitionName"] == name {
            let revision = doc["revision"]
                .as_i64()
                .filter(|n| (1..i64::from(i32::MAX)).contains(n))
                .ok_or(Error::Storage)?;
            next = next.max(revision + 1);
        }
    }
    Ok(next)
}

impl Definitions<'_> {
    fn arn(&self, id: &str) -> String {
        format!(
            "arn:aws:batch:{}:{}:job-definition/{id}",
            self.region, self.account
        )
    }

    pub fn register(
        &mut self,
        input: &Value,
        mut check: impl FnMut(&str, &str) -> bool,
    ) -> Result<Value> {
        let name = validate::register(input)?;
        if let Some(role) = input["containerProperties"]["executionRoleArn"].as_str() {
            authorize(&mut check, "iam:PassRole", role)?;
        }
        let family = self.arn(name);
        authorize(&mut check, "batch:RegisterJobDefinition", &family)?;
        // Serialize allocation with insertion. Inactive revisions retain their number.
        let tx = self
            .db
            .transaction_with_behavior(TransactionBehavior::Immediate)?;
        let revision = next_revision(&tx, self.region, name)?;
        let id = format!("{name}:{revision}");
        let arn = format!("{family}:{revision}");
        let result = json!({"jobDefinitionName":name,"jobDefinitionArn":arn,"revision":revision});
        let mut doc = result.clone();
        doc["type"] = json!("container");
        doc["containerOrchestrationType"] = json!("ECS");
        doc["status"] = json!("ACTIVE");
        doc["platformCapabilities"] = json!(["EC2"]);
        for key in [
            "containerProperties",
            "platformCapabilities",
            "parameters",
            "retryStrategy",
            "timeout",
        ] {
            if let Some(v) = input.get(key) {
                doc[key] = v.clone();
            }
        }
        let seq: i64 = tx.query_row(
            "UPDATE aws_catalog_sequence SET next=next+1 WHERE id=1 RETURNING next-1",
            [],
            |r| r.get(0),
        )?;
        let changed = tx.execute(
            "INSERT INTO aws_catalog_resources
             (service,region,kind,parent,id,name,arn,document,tags,seq,generation)
             VALUES('batch',?1,'jobDefinition','',?2,?2,?3,?4,'{}',?5,1)",
            params![self.region, id, arn, encode(&doc)?, seq],
        )?;
        if changed != 1 {
            return Err(Error::Conflict);
        }
        budget(&tx)?;
        tx.commit()?;
        Ok(result)
    }

    pub fn deregister(
        &mut self,
        input: &Value,
        mut check: impl FnMut(&str, &str) -> bool,
    ) -> Result<Value> {
        let id = validate::revision(&input["jobDefinition"], false)?;
        let arn = if id.starts_with("arn:") {
            id.to_owned()
        } else {
            self.arn(id)
        };
        let saved = self
            .db
            .query_row(
                "SELECT seq,generation,document,tags FROM aws_catalog_resources
              WHERE service='batch' AND region=? AND kind='jobDefinition' AND parent='' AND arn=?",
                params![self.region, arn],
                |r| {
                    Ok((
                        r.get::<_, i64>(0)?,
                        r.get::<_, i64>(1)?,
                        r.get::<_, String>(2)?,
                        r.get::<_, String>(3)?,
                    ))
                },
            )
            .optional()?;
        authorize(&mut check, "batch:DeregisterJobDefinition", &arn)?;
        let (seq, generation, text, tag_text) = saved
            .ok_or_else(|| Error::Invalid(format!("The jobDefinition {id} does not exist.")))?;
        let mut doc = decode(&text)?;
        tags(&tag_text)?;
        if doc["status"] != "ACTIVE" {
            return Err(Error::Invalid(
                "The active job definition revision does not exist.".into(),
            ));
        }
        doc["status"] = json!("INACTIVE");
        let tx = self
            .db
            .transaction_with_behavior(TransactionBehavior::Immediate)?;
        let changed = tx.execute(
            "UPDATE aws_catalog_resources SET document=?,generation=generation+1
              WHERE service='batch' AND region=? AND kind='jobDefinition' AND parent=''
                AND arn=? AND seq=? AND generation=?",
            params![encode(&doc)?, self.region, arn, seq, generation],
        )?;
        if changed != 1 {
            return Err(Error::Conflict);
        }
        budget(&tx)?;
        tx.commit()?;
        Ok(json!({}))
    }
}

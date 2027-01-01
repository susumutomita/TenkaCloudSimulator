//! Local workload settings and immutable milestones. Shared dispatch owns
//! official shape validation, final projection, IAM, clock and transaction.
//! Roll back on every failure, including projection failure.
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
mod milestones;
pub(crate) mod serve;
#[derive(Debug, PartialEq)]
pub enum Fault {
    Invalid,
    Missing,
    Conflict,
    Limit,
    Denied,
    Storage,
    Unsupported,
    /// A refusal in the words of the reference, by its kind.
    Refused(&'static str, &'static str),
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
impl From<serde_json::Error> for Fault {
    fn from(_: serde_json::Error) -> Self {
        Self::Storage
    }
}
pub type Result<T> = std::result::Result<T, Fault>;
pub struct Context<'a> {
    pub partition: &'a str,
    pub account: &'a str,
    pub region: &'a str,
    pub principal: &'a str,
    pub now_rfc3339: &'a str,
    pub now_seconds: i64,
    pub page_key: &'a [u8; 32],
}
const CREATE: &str = "CreateMilestone";
const LIST: &str = "ListMilestones";
const GET: &str = "GetMilestone";
const ANSWER: &str = "GetAnswer";
const REVISE: &str = "UpdateAnswer";
const ANSWERS: &str = "ListAnswers";
const REVIEW: &str = "GetLensReview";
const REVIEWS: &str = "ListLensReviews";
const IMPORT: &str = "ImportLens";
const LENSES: &str = "ListLenses";
const READ: &str = "GetWorkload";
const ATTACH: &str = "AssociateLenses";
const DETACH: &str = "DisassociateLenses";
const UPDATE: &str = "UpdateWorkload";

fn encode(v: &impl serde::Serialize) -> Result<String> {
    Ok(serde_json::to_string(v)?
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029"))
}
fn hex(data: &[u8]) -> String {
    use std::fmt::Write;
    let mut text = String::with_capacity(data.len() * 2);
    for byte in data {
        write!(&mut text, "{byte:02x}").expect("string write")
    }
    text
}
fn fingerprint(v: &Value) -> Result<String> {
    Ok(hex(&Sha256::digest(encode(v)?)))
}
fn one(count: usize) -> Result<()> {
    if count == 1 {
        Ok(())
    } else {
        Err(Fault::Storage)
    }
}
struct Workload {
    arn: String,
    name: String,
    doc: Value,
    tags: String,
    seq: i64,
    generation: i64,
}
impl Workload {
    fn load(tx: &Transaction<'_>, region: &str, id: &str, arn: String) -> Result<Self> {
        let mut stmt=tx.prepare("SELECT name,document,tags,seq,generation FROM aws_catalog_resources WHERE service='wellarchitected' AND kind='workload' AND parent='' AND region=? AND id=? AND arn=?")?;
        let mut rows = stmt.query(params![region, id, arn])?;
        let row = rows.next()?.ok_or(Fault::Missing)?;
        let doc: Value = serde_json::from_str(&row.get::<_, String>(1)?)?;
        if doc["WorkloadArn"] != arn || doc["WorkloadId"] != id {
            return Err(Fault::Storage);
        }
        Ok(Self {
            arn,
            name: row.get(0)?,
            doc,
            tags: row.get(2)?,
            seq: row.get(3)?,
            generation: row.get(4)?,
        })
    }
    fn view(&self) -> Result<Value> {
        let mut view = self.doc.clone();
        let tags: std::collections::BTreeMap<String, String> = serde_json::from_str(&self.tags)?;
        view["Tags"] = json!(tags);
        Ok(view)
    }
    fn update(&mut self, tx: &Transaction<'_>, ctx: &Context<'_>, input: &Value) -> Result<()> {
        let previous = self.doc["WorkloadName"]
            .as_str()
            .ok_or(Fault::Storage)?
            .to_owned();
        for (field, v) in input.as_object().ok_or(Fault::Invalid)? {
            match field.as_str() {
                "WorkloadId" => continue,
                "WorkloadName"
                | "Description"
                | "Environment"
                | "AccountIds"
                | "AwsRegions"
                | "NonAwsRegions"
                | "PillarPriorities"
                | "ArchitecturalDesign"
                | "ReviewOwner"
                | "IsReviewOwnerUpdateAcknowledged"
                | "IndustryType"
                | "Industry"
                | "Notes"
                | "ImprovementStatus"
                | "Applications" => self.doc[field] = v.clone(),
                _ => return Err(Fault::Invalid),
            }
        }
        self.doc["UpdatedAt"] = json!(ctx.now_rfc3339);
        let mut name = self.doc["WorkloadName"]
            .as_str()
            .filter(|s| (3..=100).contains(&s.chars().count()))
            .ok_or(Fault::Invalid)?;
        if name != self.name {
            let taken:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='wellarchitected' AND kind='workload' AND region=? AND parent='' AND name=? AND arn<>?)",params![ctx.region,name,self.arn],|r|r.get(0))?;
            if taken {
                // A legacy rename could update only the document. Preserve the
                // original index entry when the document name is unchanged.
                if name != previous {
                    return Err(Fault::Conflict);
                }
                name = &self.name;
            }
        }
        self.save(tx, ctx, name)
    }
    fn save(&self, tx: &Transaction<'_>, ctx: &Context<'_>, name: &str) -> Result<()> {
        let text = encode(&self.doc)?;
        if text.len() > 65536 {
            return Err(Fault::Limit);
        }
        one(tx.execute("UPDATE aws_catalog_resources SET name=?,document=?,generation=generation+1 WHERE service='wellarchitected' AND arn=? AND seq=? AND generation=?",params![name,text,self.arn,self.seq,self.generation])?)?;
        let size:i64=tx.query_row("SELECT (SELECT coalesce(sum(length(document)+length(tags)),0) FROM aws_catalog_resources)
            +(SELECT coalesce(sum(length(CAST(description AS BLOB))+200),0) FROM aws_ec2_prefix_list_entries)",[],|r|r.get(0))?;
        if size > 32 * 1024 * 1024 {
            return Err(Fault::Limit);
        }
        let saved:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='wellarchitected' AND kind='workload' AND region=? AND parent='' AND id=? AND name=? AND arn=? AND document=? AND tags=? AND seq=? AND generation=?)",
            params![ctx.region,self.doc["WorkloadId"].as_str(),name,self.arn,text,self.tags,self.seq,self.generation.checked_add(1).ok_or(Fault::Storage)?],|r|r.get(0))?;
        if !saved {
            return Err(Fault::Storage);
        }
        Ok(())
    }
}
/// Attach the custom lenses of a workload that this transaction creates.
/// Aliases and ARNs of the public lenses stay names without local questions.
pub fn created(tx: &Transaction<'_>, ctx: &Context<'_>, id: &str, arn: &str) -> Result<()> {
    let mut workload = Workload::load(tx, ctx.region, id, arn.to_owned())?;
    let public = format!("arn:aws:wellarchitected:{}::lens/", ctx.region);
    let customs: Vec<_> = workload.doc["Lenses"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
        .filter(|lens| {
            lens.starts_with("arn:")
                && !lens.strip_prefix(&public).is_some_and(|alias| {
                    (1..=128).contains(&alias.len())
                        && !alias.starts_with(['_', '-'])
                        && alias
                            .bytes()
                            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
                })
        })
        .collect();
    if customs.is_empty() {
        return Ok(());
    }
    let input = json!({"LensAliases":customs});
    milestones::lenses::change(tx, ctx, &mut workload, &input, false)?;
    Ok(())
}
/// The custom lenses of the region. `id` names the lens that an import makes.
pub fn lens(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    input: &Value,
    id: &str,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    let target = match op {
        IMPORT | LENSES => "*",
        _ => input["LensAlias"].as_str().unwrap_or_default(),
    };
    if !allow(&format!("wellarchitected:{op}"), target) {
        return Err(Fault::Denied);
    }
    milestones::versions::execute(tx, ctx, op, input, id)
}
pub fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    input: &Value,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    if !matches!(
        op,
        READ | UPDATE
            | CREATE
            | GET
            | LIST
            | ATTACH
            | DETACH
            | ANSWER
            | REVISE
            | ANSWERS
            | REVIEW
            | REVIEWS
    ) {
        return Err(Fault::Unsupported);
    }
    let id = input["WorkloadId"]
        .as_str()
        .filter(|s| {
            s.len() == 32
                && s.bytes()
                    .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
        })
        .ok_or(Fault::Invalid)?;
    let arn = format!(
        "arn:{}:wellarchitected:{}:{}:workload/{id}",
        ctx.partition, ctx.region, ctx.account
    );
    if !allow(&format!("wellarchitected:{op}"), &arn) {
        return Err(Fault::Denied);
    }
    if op == CREATE {
        return milestones::create(tx, ctx, input, id, arn);
    }
    let mut workload = Workload::load(tx, ctx.region, id, arn)?;
    match op {
        ATTACH | DETACH => milestones::lenses::change(tx, ctx, &mut workload, input, op == DETACH),
        ANSWER | REVISE | ANSWERS | REVIEW | REVIEWS => {
            milestones::review_api::execute(tx, ctx, &mut workload, op, id, input)
        }
        GET => milestones::get(tx, &workload.arn, id, input),
        LIST => milestones::list(tx, ctx, &workload.arn, id, input),
        _ => {
            if op == UPDATE {
                workload.update(tx, ctx, input)?
            }
            Ok(json!({"Workload":workload.view()?}))
        }
    }
}

//! CodeCatalyst project lifecycle within a previously imported local space.
use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde_json::{Value, json};
use tenka_sim_rules::policy::ADMINISTRATOR;

#[derive(Debug, PartialEq)]
pub enum Error {
    Denied,
    Invalid,
    Missing,
    Conflict,
    Quota,
    Internal,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
type Result<T> = std::result::Result<T, Error>;

/// Populated by the authenticated local gateway, never deserialized.
pub struct Actor<'a> {
    pub operator: bool,
    pub authenticated: &'a str,
    pub selected: &'a str,
    pub temporary: bool,
}
pub enum Operation<'a> {
    Create {
        display: &'a str,
        description: &'a str,
    },
    Get(&'a str),
    Update {
        project: &'a str,
        description: &'a str,
    },
    Delete(&'a str),
    List {
        limit: Option<usize>,
        token: Option<&'a str>,
    },
}
fn name(s: &str, display: bool) -> bool {
    (3..=63).contains(&s.len())
        && s.split(|c| matches!(c, '-' | '_' | '.') || (display && c == ' '))
            .all(|part| !part.is_empty() && part.bytes().all(|b| b.is_ascii_alphanumeric()))
}
fn description_ok(s: &str) -> bool {
    s.is_empty()
        || (s.len() <= 200
            && s.as_bytes()[0].is_ascii_alphanumeric()
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"-_.,;:/+=?&$% ".contains(&b)))
}
impl Operation<'_> {
    fn valid(&self) -> bool {
        match *self {
            Self::Create {
                display,
                description,
            } => name(display, true) && description_ok(description),
            Self::Get(project) | Self::Delete(project) => name(project, false),
            Self::Update {
                project,
                description,
            } => name(project, false) && description_ok(description),
            Self::List { limit, token } => {
                (1..=100).contains(&limit.unwrap_or(25)) && token != Some("")
            }
        }
    }
}
fn page(tx: &Connection, space: &str, limit: usize, mut token: Option<&str>) -> Result<Value> {
    let mut stmt = tx.prepare(
        "SELECT cursor,name,display,description FROM aws_cc_projects WHERE space=? ORDER BY name",
    )?;
    let mut rows = stmt.query([space])?;
    let mut items = Vec::new();
    let mut last = String::new();
    while let Some(row) = rows.next()? {
        let cursor: String = row.get(0)?;
        let item = json!({"name":row.get::<_,String>(1)?,"displayName":row.get::<_,String>(2)?,"description":row.get::<_,String>(3)?});
        if let Some(wanted) = token {
            if wanted == cursor {
                token = None
            }
            continue;
        }
        if items.len() == limit {
            return Ok(json!({"items":items,"nextToken":last}));
        }
        items.push(item);
        last = cursor;
    }
    if token.is_some() {
        return Err(Error::Invalid);
    }
    Ok(json!({"items":items}))
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(Error::Internal) }
}
pub fn execute(
    db: &mut Connection,
    actor: &Actor<'_>,
    headers: &http::HeaderMap,
    space: &str,
    op: Operation<'_>,
    fresh_cursor: impl FnOnce() -> Result<String>,
) -> Result<Value> {
    if !actor.operator
        || actor.authenticated != ADMINISTRATOR
        || actor.selected != actor.authenticated
        || actor.temporary
        || headers.contains_key("authorization")
        || headers.contains_key("x-amz-security-token")
        || headers
            .get("x-simulator-service")
            .is_none_or(|v| v != "codecatalyst")
    {
        return Err(Error::Denied);
    }
    if [
        "content-type",
        "x-simulator-service",
        "x-simulator-principal",
        "x-simulator-region",
    ]
    .iter()
    .any(|key| headers.get_all(*key).iter().count() > 1)
        || headers.contains_key("content-encoding")
        || headers.contains_key("x-amz-target")
        || !name(space, false)
        || !op.valid()
    {
        return Err(Error::Invalid);
    }
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    tx.query_row(
        "SELECT region,display,description FROM aws_cc_spaces WHERE name=?",
        [space],
        |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, String>(1)?,
                r.get::<_, String>(2)?,
            ))
        },
    )
    .optional()?
    .ok_or(Error::Missing)?;
    let result = match op {
        Operation::List { limit, token } => page(&tx, space, limit.unwrap_or(25), token)?,
        Operation::Create {
            display,
            description,
        } => {
            let project = display.to_ascii_lowercase().replace(' ', "-");
            let (count,exists):(i64,bool)=tx.query_row("SELECT count(*),count(CASE WHEN name=? THEN 1 END) FROM aws_cc_projects WHERE space=?",[&project,space],|r|Ok((r.get(0)?,r.get(1)?)))?;
            if exists {
                return Err(Error::Conflict);
            }
            if count >= 100 {
                return Err(Error::Quota);
            }
            let cursor = fresh_cursor()?;
            if cursor.is_empty() {
                return Err(Error::Internal);
            }
            one(tx.execute("INSERT INTO aws_cc_projects(space,name,display,description,cursor) VALUES(?,?,?,?,?)",params![space,project,display,description,cursor])?)?;
            json!({"spaceName":space,"name":project,"displayName":display,"description":description})
        }
        Operation::Get(project)
        | Operation::Delete(project)
        | Operation::Update { project, .. } => {
            let (display, description): (String, String) = tx
                .query_row(
                    "SELECT display,description FROM aws_cc_projects WHERE space=? AND name=?",
                    [space, project],
                    |row| Ok((row.get(0)?, row.get(1)?)),
                )
                .optional()?
                .ok_or(Error::Missing)?;
            let mut output = json!({"spaceName":space,"name":project,"displayName":display});
            if matches!(op, Operation::Delete(_)) {
                one(tx.execute(
                    "DELETE FROM aws_cc_projects WHERE space=? AND name=?",
                    [space, project],
                )?)?;
            } else if let Operation::Update { description, .. } = op {
                one(tx.execute(
                    "UPDATE aws_cc_projects SET description=? WHERE space=? AND name=?",
                    [description, space, project],
                )?)?;
                output["description"] = json!(description);
            } else {
                output["description"] = json!(description)
            }
            output
        }
    };
    tx.commit()?;
    Ok(result)
}

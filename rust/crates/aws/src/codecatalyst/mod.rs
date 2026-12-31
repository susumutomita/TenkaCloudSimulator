//! Local CodeCatalyst spaces, projects and workflow metadata.
pub mod fixture;
pub mod http_api;
pub use rules::{Actor, Operation};
use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde_json::{Value, json};
use tenka_sim_rules::aws::codecatalyst as rules;
#[derive(Debug, PartialEq)]
pub enum Error {
    Denied,
    Invalid,
    Validation(&'static str),
    Missing,
    Conflict,
    Quota,
    SpaceNotEmpty,
    Unsupported,
    Cancelled,
    Internal,
}
pub type Result<T> = core::result::Result<T, Error>;

impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
impl From<rules::Error> for Error {
    fn from(error: rules::Error) -> Self {
        match error {
            rules::Error::Validation(message) => Self::Validation(message),
            rules::Error::Quota => Self::Quota,
            rules::Error::Conflict => Self::Conflict,
            rules::Error::SpaceNotEmpty => Self::SpaceNotEmpty,
        }
    }
}

use rules::{description_ok, name, project_name};
#[cfg(test)]
mod tests;
fn page(
    mut rows: rusqlite::Rows<'_>,
    limit: usize,
    mut token: Option<&str>,
    scan: impl Fn(&rusqlite::Row<'_>) -> Result<Value>,
) -> Result<Value> {
    let mut items = Vec::new();
    let mut last = String::new();
    while let Some(row) = rows.next()? {
        let cursor: String = row.get(0)?;
        let item = scan(row)?;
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
        return Err(Error::Validation("nextToken does not belong to this list."));
    }
    Ok(json!({"items":items}))
}
fn create_project(
    tx: &Connection,
    space: &str,
    display: &str,
    description: &str,
    cursor: &str,
) -> Result<String> {
    if cursor.is_empty() {
        return Err(Error::Internal);
    }
    let project = project_name(display);
    one(tx.execute(
        "INSERT INTO aws_cc_projects(space,name,display,description,cursor) VALUES(?,?,?,?,?)",
        params![space, project, display, description, cursor],
    )?)?;
    Ok(project)
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(Error::Internal) }
}
fn authorize(actor: &Actor<'_>, headers: &http::HeaderMap) -> Result<()> {
    if !rules::operator(actor)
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
    {
        return Err(Error::Validation("Ambiguous request headers."));
    }
    if headers.contains_key("content-encoding") || headers.contains_key("x-amz-target") {
        return Err(Error::Validation(
            "Use a plain CodeCatalyst REST path and body.",
        ));
    }
    Ok(())
}
pub fn execute(
    db: &mut Connection,
    cancelled: impl FnOnce() -> bool,
    actor: &Actor<'_>,
    headers: &http::HeaderMap,
    space: &str,
    op: Operation<'_>,
    fresh_cursor: impl FnOnce() -> Result<String>,
) -> Result<Value> {
    authorize(actor, headers)?;
    op.validate(space)?;
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    if let Operation::ListSpaces(token) = op {
        let result = page(
            tx.prepare(
                "SELECT cursor,name,region,display,description FROM aws_cc_spaces ORDER BY name",
            )?
            .query([])?,
            25,
            token,
            |row| {
                Ok(
                    json!({"name":row.get::<_,String>(1)?,"regionName":row.get::<_,String>(2)?,"displayName":row.get::<_,String>(3)?,"description":row.get::<_,String>(4)?}),
                )
            },
        )?;
        commit(tx, cancelled)?;
        return Ok(result);
    }
    let (region, display, description) = tx
        .query_row(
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
        Operation::ListSpaces(_) => return Err(Error::Internal),
        Operation::GetSpace => json!({
            "name": space, "regionName": region,
            "displayName": display, "description": description
        }),
        Operation::UpdateSpace(text) => {
            one(tx.execute(
                "UPDATE aws_cc_spaces SET description=? WHERE name=?",
                [text, space],
            )?)?;
            json!({"name":space,"displayName":display,"description":text})
        }
        Operation::DeleteSpace => {
            let exists: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_cc_projects WHERE space=?)",
                [space],
                |r| r.get(0),
            )?;
            rules::can_delete_space(exists)?;
            one(tx.execute("DELETE FROM aws_cc_spaces WHERE name=?", [space])?)?;
            json!({"name":space,"displayName":display})
        }
        Operation::ListWorkflows {
            project,
            limit,
            token,
        } => {
            require_project(&tx, space, project)?;
            let mut stmt = tx.prepare(
                "SELECT cursor,data FROM aws_cc_workflows WHERE space=? AND project=? ORDER BY id",
            )?;
            page(
                stmt.query([space, project])?,
                limit.unwrap_or(25),
                token,
                |row| fixture::workflow(&row.get::<_, String>(1)?),
            )?
        }
        Operation::GetWorkflow { project, id } => {
            require_project(&tx, space, project)?;
            let data: String = tx
                .query_row(
                    "SELECT data FROM aws_cc_workflows WHERE space=? AND project=? AND id=?",
                    params![space, project, id.to_ascii_lowercase()],
                    |r| r.get(0),
                )
                .optional()?
                .ok_or(Error::Missing)?;
            let mut value = fixture::workflow(&data)?;
            value["spaceName"] = json!(space);
            value["projectName"] = json!(project);
            value
        }
        Operation::List { limit, token } => {
            let mut stmt=tx.prepare(
                "SELECT cursor,name,display,description FROM aws_cc_projects WHERE space=? ORDER BY name"
            )?;
            page(stmt.query([space])?, limit.unwrap_or(25), token, |row| {
                Ok(json!({
                    "name":row.get::<_,String>(1)?,
                    "displayName":row.get::<_,String>(2)?,
                    "description":row.get::<_,String>(3)?
                }))
            })?
        }
        Operation::Create {
            display,
            description,
        } => {
            let project = project_name(display);
            let (count,exists):(i64,bool)=tx.query_row(
                "SELECT count(*),count(CASE WHEN name=? THEN 1 END) FROM aws_cc_projects WHERE space=?",
                [&project,space],|r|Ok((r.get(0)?,r.get(1)?))
            )?;
            rules::can_create(exists, count)?;
            let project = create_project(&tx, space, display, description, &fresh_cursor()?)?;
            json!({
                "spaceName":space,"name":project,
                "displayName":display,"description":description
            })
        }
        Operation::Get(project)
        | Operation::Delete(project)
        | Operation::Update { project, .. } => {
            let (display, description) = require_project(&tx, space, project)?;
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
    commit(tx, cancelled)?;
    Ok(result)
}
fn require_project(tx: &Connection, space: &str, project: &str) -> Result<(String, String)> {
    tx.query_row(
        "SELECT display,description FROM aws_cc_projects WHERE space=? AND name=?",
        [space, project],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )
    .optional()?
    .ok_or(Error::Missing)
}

fn commit(tx: rusqlite::Transaction<'_>, cancelled: impl FnOnce() -> bool) -> Result<()> {
    if cancelled() {
        return Err(Error::Cancelled);
    }
    tx.commit()?;
    Ok(())
}

pub fn matches(request: &http::Request<Vec<u8>>) -> bool {
    let headers = request.headers();
    let path = request.uri().path();
    headers
        .get_all("x-simulator-service")
        .iter()
        .any(|v| v == "codecatalyst")
        || headers
            .get("authorization")
            .and_then(|h| h.to_str().ok())
            .is_some_and(|v| {
                (v.starts_with("Bearer ")
                    && (path == "/v1/spaces" || path.starts_with("/v1/spaces/")))
                    || v.split_once("Credential=")
                        .and_then(|(_, scope)| scope.split('/').nth(3))
                        == Some("codecatalyst")
            })
}

pub fn capabilities() -> Value {
    json!({"operations":["ListSpaces","GetSpace","UpdateSpace","DeleteSpace",
        "ListProjects","CreateProject","GetProject","UpdateProject","DeleteProject",
        "ListWorkflows","GetWorkflow"], "protocol":"REST-JSON","scope":"team",
        "console":false,"workflowExecution":false,"authorization":"local operator"})
}

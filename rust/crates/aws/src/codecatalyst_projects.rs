//! Local CodeCatalyst spaces, projects and workflow metadata.
#[path = "codecatalyst_projects/fixture.rs"]
pub mod fixture;
#[path = "codecatalyst_projects/http_api.rs"]
pub mod http_api;
use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde_json::{Value, json};
use tenka_sim_rules::policy::ADMINISTRATOR;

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
    ListSpaces(Option<&'a str>),
    GetSpace,
    UpdateSpace(&'a str),
    DeleteSpace,
    ListWorkflows {
        project: &'a str,
        limit: Option<usize>,
        token: Option<&'a str>,
    },
    GetWorkflow {
        project: &'a str,
        id: &'a str,
    },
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
    fn validate(&self, space: &str) -> Result<()> {
        use Error::Validation;
        if !matches!(self, Self::ListSpaces(_)) && !name(space, false) {
            return Err(Validation("Provide a valid space name."));
        }
        let project = match *self {
            Self::Get(id)
            | Self::Delete(id)
            | Self::Update { project: id, .. }
            | Self::GetWorkflow { project: id, .. }
            | Self::ListWorkflows { project: id, .. } => Some(id),
            _ => None,
        };
        if project.is_some_and(|id| !name(id, false)) {
            return Err(Validation("Provide a valid project name."));
        }
        match *self {
            Self::GetWorkflow { id, .. } if !fixture::uuid(id) => {
                Err(Validation("Provide a workflow UUID."))
            }
            Self::Create { display, .. } if !name(display, true) => Err(Validation(
                "Provide a project displayName of 3 to 63 characters.",
            )),
            Self::Create { description, .. }
            | Self::Update { description, .. }
            | Self::UpdateSpace(description)
                if !description_ok(description) =>
            {
                Err(Validation(
                    "Provide a valid description of at most 200 characters.",
                ))
            }
            Self::List { limit, .. } | Self::ListWorkflows { limit, .. }
                if !(1..=100).contains(&limit.unwrap_or(25)) =>
            {
                Err(Validation("maxResults must be from 1 to 100."))
            }
            Self::List {
                token: Some(""), ..
            }
            | Self::ListWorkflows {
                token: Some(""), ..
            }
            | Self::ListSpaces(Some("")) => Err(Validation("Provide a nonempty nextToken.")),
            _ => Ok(()),
        }
    }
}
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
fn project_name(display: &str) -> String {
    display.to_ascii_lowercase().replace(' ', "-")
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
            if exists {
                return Err(Error::SpaceNotEmpty);
            }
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
            if exists {
                return Err(Error::Conflict);
            }
            if count >= 100 {
                return Err(Error::Quota);
            }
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

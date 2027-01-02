//! Read only local CodeCommit reference names and tip IDs.
use super::*;
use rusqlite::{OptionalExtension, params};

pub(crate) const HOOKS: &[Attachment] = &[
    ("codecommit.GetBranch.handle", Hook::Handle(read)),
    ("codecommit.ListBranches.handle", Hook::Handle(read)),
];

fn invalid(code: &str, message: &str) -> Failure {
    attach::fault("validation", code, message)
}

fn branch(name: &str) -> attach::Checked {
    if name.is_empty() {
        return Err(invalid(
            "BranchNameRequiredException",
            "A branch name is required.",
        ));
    }
    let oid = name.len() == 40
        && name
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'));
    if matches!(name, "@" | "HEAD")
        || oid
        || name.starts_with('-')
        || name.starts_with("refs/")
        || name.ends_with('.')
        || name.contains("..")
        || name.contains("@{")
        || name.contains([' ', '~', '^', ':', '?', '*', '[', '\\'])
        || name.len() > 256
        || name.chars().any(char::is_control)
        || name
            .split('/')
            .any(|s| s.is_empty() || s.starts_with('.') || s.ends_with(".lock"))
    {
        return Err(invalid(
            "InvalidBranchNameException",
            "The branch name is invalid.",
        ));
    }
    Ok(())
}

fn incomplete() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only complete branch lists without continuation are supported.",
    )
}

fn read(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let name = text(q.input, "repositoryName");
    if name.is_empty() {
        return Err(invalid(
            "RepositoryNameRequiredException",
            "A repository name is required.",
        )
        .into());
    }
    let arn = attach::arn(q, "repository", name)?;
    // Observe the lifetime before policy evaluation, but reveal no lookup
    // outcome until authorized. A replacement cannot inherit the original read.
    let observed =
        q.db.query_row(
            "SELECT id,seq FROM aws_catalog_resources WHERE service='codecommit' AND arn=?",
            [&arn],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
        )
        .optional();
    q.auth.authorize(&arn)?;
    let absent = || {
        invalid(
            "RepositoryDoesNotExistException",
            "The repository does not exist.",
        )
    };
    let (id, seq) = observed?.ok_or_else(absent)?;
    let tx = q.db.unchecked_transaction()?;
    let repo = match store::read::find_arn(&tx, "codecommit", &arn) {
        Ok(row) => row,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(absent().into());
        }
        Err(e) => return Err(e.into()),
    };
    if repo.id != id || repo.seq != seq {
        return Err(invalid(
            "RepositoryDoesNotExistException",
            "The original repository no longer exists.",
        )
        .into());
    }
    if repo.region != q.call.region || repo.kind != "repository" || repo.name != name {
        return Err(attach::internal().into());
    }
    if !text(&repo.document, "kmsKeyId").is_empty() {
        return Err(attach::fault(
            "unsupported",
            "",
            "Git content is unavailable for a customer-key repository.",
        )
        .into());
    }
    if q.call.name == "GetBranch" {
        let key = text(q.input, "branchName");
        branch(key)?;
        let tip: String = tx
            .query_row(
                "SELECT tip FROM aws_codecommit_branches WHERE repository=? AND name=?",
                params![arn, key],
                |r| r.get(0),
            )
            .optional()?
            .ok_or_else(|| invalid("BranchDoesNotExistException", "The branch does not exist."))?;
        return attach::reply(q, &json!({"branch":{"branchName":key,"commitId":tip}}));
    }
    if q.input.contains_key("nextToken") {
        return Err(incomplete().into());
    }
    let mut stmt = tx.prepare(
        "SELECT name FROM aws_codecommit_branches WHERE repository=? ORDER BY seq LIMIT 11",
    )?;
    let names = stmt
        .query_map([arn], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if names.len() > 10 {
        return Err(incomplete().into());
    }
    attach::reply(q, &json!({"branches":names}))
}

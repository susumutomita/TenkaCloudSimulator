//! What AWS DevOps Agent and AWS Security Agent share: most of their operations
//! work on what one resource holds (an agent space, a pack of requirements),
//! and IAM checks them on that resource.
use crate::{
    attach::{self, Checked, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::Result,
    store::{
        self, Row, fingerprint,
        page::{page_after, page_token},
        read,
    },
    value::{Canonical, Failure},
};
use rusqlite::Connection;

const PAGE: usize = 100;
const LARGEST_PAGE: i64 = 1000;

pub fn missing(kind: &str, id: &str) -> Failure {
    attach::missing(format!("The {kind} {id} does not exist."))
}

/// Refuse the ARN of what a resource holds, which only the store has. In AWS
/// those have no ARN and no tags.
pub fn tagged(input: &mut Fields) -> Checked {
    if text(input, "resourceArn").matches('/').count() > 1 {
        return Err(Fault::invalid("resourceArn must name a resource that can have tags.").into());
    }
    Ok(())
}

/// Authorize the operation on the resource that a member of the request names.
/// Only then may the operation tell whether the resource exists.
pub fn authorize(q: &mut Lookup<'_, '_, '_, '_>, kind: &str, member: &str) -> Result<()> {
    let arn = attach::arn(q, kind, text(q.input, member))?;
    Ok(q.auth.authorize(&arn)?)
}

pub fn find(
    q: &Lookup<'_, '_, '_, '_>,
    db: &Connection,
    kind: &str,
    parent: &str,
    id: &str,
) -> Result<Row> {
    let model = &q.call.service.definition().model;
    match read::find_by(db, model, &q.call.region, kind, parent, id, "id") {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(missing(kind, id).into())
        }
        found => Ok(found?),
    }
}

/// Answer from what the resource holds that a member of the request names.
pub fn reads(
    q: &mut Lookup<'_, '_, '_, '_>,
    kind: &str,
    member: &str,
    step: impl FnOnce(&Lookup<'_, '_, '_, '_>, &Row) -> Result<Fields>,
) -> Result<Fields> {
    authorize(q, kind, member)?;
    let holder = find(q, q.db, kind, "", text(q.input, member))?;
    let out = step(q, &holder)?;
    attach::output(q, out)
}

/// The page of the items that the request asks for. The place of an item is
/// what a token holds, so that an item which is deleted meanwhile moves no
/// other out of the list. Every place is above zero.
pub fn page<T>(
    q: &Lookup<'_, '_, '_, '_>,
    input: &Input,
    member: &str,
    mut items: Vec<T>,
    place: impl Fn(&T) -> i64,
    descending: bool,
    view: impl Fn(&T) -> Fields,
) -> Result<Fields> {
    let limit = limit(input)?;
    let at = |item: &T| match place(item) {
        place if descending => (1 << 62) - place,
        place => place,
    };
    items.sort_by_key(at);
    let scope = fingerprint(input, &["nextToken", "maxResults", "limit"]).map_err(Failure::from)?;
    let after = match text(q.input, "nextToken") {
        "" => 0,
        token => page_after(token, q.call.name, &q.call.region, &scope)
            .ok_or_else(|| fault("token", "", "Invalid pagination token for this request."))?,
    };
    let mut rest = items.iter().filter(|item| at(item) > after);
    let shown = rest.by_ref().take(limit).collect::<Vec<_>>();
    let mut out = Fields::new();
    if let (Some(last), Some(_)) = (shown.last(), rest.next()) {
        let token = page_token(q.call.name, &q.call.region, &scope, at(last));
        out.insert("nextToken".into(), Raw::String(token));
    }
    let shown = shown.into_iter().map(|item| Raw::Object(view(item)));
    out.insert(member.into(), Raw::Array(shown.collect()));
    Ok(out)
}

fn limit(input: &Input) -> std::result::Result<usize, Failure> {
    let mut limit = PAGE;
    for name in ["maxResults", "limit"] {
        if let Some(Canonical::Integer(asked)) = input.get(name) {
            limit = usize::try_from((*asked).min(LARGEST_PAGE))
                .ok()
                .filter(|limit| *limit > 0)
                .ok_or_else(|| Fault::invalid(format!("{name} must be at least 1.")))?;
        }
    }
    Ok(limit)
}

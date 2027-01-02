//! WorkMail organizations, their users and the configuration that they own.
//! Every record is metadata: no mail is received, stored, sent or delivered.
//! A user is a row of a kind that the declaration does not name, so generic
//! tables do not show it, and its organization deletes it.
use regex::Regex;
use rusqlite::Transaction;
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row, page, read, write},
    value::{Canonical, Failure, project, stamp},
};
mod rules;
use rules::{Change, Outcome};

const MODEL: &str = "workmail";
/// The documented default quota of users per organization.
const USERS: usize = 1000;
/// The page of a request without MaxResults. The official pages state none.
const PAGE: usize = 100;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "workmail.CreateOrganization.check",
        Hook::Check(rules::organization),
    ),
    (
        "workmail.Resources.organization.initDocument",
        Hook::Document(rules::domain),
    ),
    (
        "workmail.DeleteOrganization.checkDelete",
        Hook::Stored(delete_users),
    ),
    (
        "workmail.PutAccessControlRule.check",
        Hook::Check(rules::access),
    ),
    (
        "workmail.CreateAvailabilityConfiguration.check",
        Hook::Check(rules::availability),
    ),
    (
        "workmail.UpdateAvailabilityConfiguration.check",
        Hook::Check(rules::availability),
    ),
    ("workmail.TagResource.check", Hook::Check(taggable)),
    ("workmail.UntagResource.check", Hook::Check(taggable)),
    ("workmail.ListTagsForResource.check", Hook::Check(taggable)),
    ("workmail.CreateUser.check", Hook::Check(rules::user)),
    ("workmail.CreateUser.handle", Hook::Handle(users)),
    ("workmail.DescribeUser.check", Hook::Check(rules::user)),
    ("workmail.DescribeUser.handle", Hook::Handle(users)),
    ("workmail.ListUsers.handle", Hook::Handle(users)),
    ("workmail.UpdateUser.check", Hook::Check(rules::user)),
    ("workmail.UpdateUser.handle", Hook::Handle(users)),
    ("workmail.DeleteUser.check", Hook::Check(rules::user)),
    ("workmail.DeleteUser.handle", Hook::Handle(users)),
    (
        "workmail.RegisterToWorkMail.check",
        Hook::Check(rules::user),
    ),
    ("workmail.RegisterToWorkMail.handle", Hook::Handle(users)),
    (
        "workmail.DeregisterFromWorkMail.check",
        Hook::Check(rules::user),
    ),
    (
        "workmail.DeregisterFromWorkMail.handle",
        Hook::Handle(users),
    ),
    ("workmail.GetMailboxDetails.check", Hook::Check(rules::user)),
    ("workmail.GetMailboxDetails.handle", Hook::Handle(users)),
    (
        "workmail.UpdateMailboxQuota.check",
        Hook::Check(rules::user),
    ),
    ("workmail.UpdateMailboxQuota.handle", Hook::Handle(users)),
];

fn taggable(input: &mut Fields) -> Checked {
    static ORGANIZATION: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new("^arn:[a-z-]+:workmail:[a-z0-9-]*:[0-9]{12}:organization/[^/]+$").unwrap()
    });
    let arn = text(input, "ResourceARN");
    if ORGANIZATION.is_match(arn) {
        return Ok(());
    }
    Err(Fault::invalid("Only the ARN of an organization can be tagged.").into())
}

fn delete_users(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    organization: &mut Row,
) -> Result<()> {
    write::delete_children(tx, MODEL, &organization.region, &organization.id, &["user"])?;
    Ok(())
}

/// The organization, which has to exist and to be active.
fn organization(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Row> {
    let found = match read::find_identity(tx, MODEL, region, "organization", "", id) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(fault(
                "validation",
                "OrganizationNotFoundException",
                format!("The organization {id} does not exist in this Region."),
            )
            .into());
        }
        found => found?,
    };
    match found.document.get("State") {
        Some(Raw::String(state)) if state == "Active" => Ok(found),
        state => {
            let state = match state {
                Some(Raw::String(state)) => state,
                _ => "<nil>",
            };
            Err(fault(
                "validation",
                "OrganizationStateException",
                format!("The organization {id} is in state {state}, not Active."),
            )
            .into())
        }
    }
}

/// Every operation asks IAM about its organization before it reads anything.
fn users(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = text(q.input, "OrganizationId").to_owned();
    let arn = attach::arn(q, "organization", &id)?;
    q.auth.authorize(&arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let owner = organization(&tx, &q.call.region, &id)?;
    let out = match q.call.name {
        "CreateUser" => create(q, &tx, &owner)?,
        "ListUsers" => list(q, &tx, &owner.id, input)?,
        _ => change(q, &tx, &owner)?,
    };
    mutation::commit(q.call.request, tx)?;
    let model = q.call.service.model();
    let shape = model
        .operations
        .get(q.call.name)
        .and_then(|operation| operation.output.as_deref())
        .unwrap_or_default();
    Ok(match project(model, shape, &Raw::Object(out), 0) {
        Some(Raw::Object(fields)) => fields,
        _ => Fields::new(),
    })
}

fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    organization: &Row,
) -> Result<Fields> {
    let users = read::list(tx, MODEL, &q.call.region, "user", &organization.id)?;
    let name = text(q.input, "Name");
    if users.iter().any(|user| user.name == name) {
        return Err(fault(
            "validation",
            "NameAvailabilityException",
            format!(
                "The name {name} is already used in the organization {}.",
                organization.id
            ),
        )
        .into());
    }
    if users.len() >= USERS {
        return Err(fault(
            "limit",
            "InvalidParameterException",
            format!(
                "The organization {} already holds {USERS} users, the default quota.",
                organization.id
            ),
        )
        .into());
    }
    let id = attach::issue(q, "uuid")?;
    write::insert_row(
        tx,
        &Row {
            service: MODEL.into(),
            region: q.call.region.clone(),
            kind: "user".into(),
            parent: organization.id.clone(),
            id: id.clone(),
            name: name.into(),
            arn: format!("{}/user/{id}", organization.arn),
            document: rules::created(&id, name, q.input),
            seq: write::next_seq(tx)?,
            ..Row::default()
        },
    )?;
    Ok(Fields::from([("UserId".into(), Raw::String(id))]))
}

/// A token holds the last user of its page and belongs to the organization,
/// Region and filters of the request that issued it.
fn list(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    organization: &str,
    input: &Input,
) -> Result<Fields> {
    let filters = match q.input.get("Filters") {
        Some(Raw::Object(filters)) => Some(filters),
        _ => None,
    };
    let given = input.get("Filters").cloned();
    let scope = store::fingerprint(
        &Input::from([
            ("org".into(), Canonical::String(organization.into())),
            (
                "filters".into(),
                given.unwrap_or(Canonical::Document(Raw::Null)),
            ),
        ]),
        &[],
    )
    .map_err(Failure::from)?;
    let (name, region) = (q.call.name, &q.call.region);
    let after = match q.input.get("NextToken") {
        Some(Raw::String(token)) => {
            page::page_after(token, name, region, &scope).ok_or_else(|| {
                fault(
                    "validation",
                    "InvalidParameterException",
                    "The NextToken is not valid for this request.",
                )
            })?
        }
        _ => 0,
    };
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(limit)) => usize::try_from(*limit).unwrap_or_default(),
        _ => PAGE,
    };
    let mut users = read::list(tx, MODEL, region, "user", organization)?;
    users.retain(|user| user.seq > after && rules::matches(&user.document, filters));
    let mut out = Fields::new();
    if users.len() > limit {
        users.truncate(limit);
        let last = users.last().map_or(0, |user| user.seq);
        out.insert(
            "NextToken".into(),
            Raw::String(page::page_token(name, region, &scope, last)),
        );
    }
    out.insert(
        "Users".into(),
        Raw::Array(
            users
                .into_iter()
                .map(|user| Raw::Object(rules::summary(user)))
                .collect(),
        ),
    );
    Ok(out)
}

/// The user that a UserId, a name or an address selects, in this order.
fn find(
    tx: &Transaction<'_>,
    region: &str,
    organization: &str,
    identifier: &str,
) -> Result<Option<Row>> {
    let mut users = read::list(tx, MODEL, region, "user", organization)?;
    let at = users
        .iter()
        .position(|user| user.id == identifier)
        .or_else(|| users.iter().position(|user| user.name == identifier))
        .or_else(|| {
            users
                .iter()
                .position(|user| rules::holds(&user.document, identifier))
        });
    Ok(at.map(|at| users.swap_remove(at)))
}

/// Run an operation on one existing user.
fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    organization: &Row,
) -> Result<Fields> {
    let region = &q.call.region;
    let member = match q.call.name {
        "RegisterToWorkMail" | "DeregisterFromWorkMail" => "EntityId",
        _ => "UserId",
    };
    let identifier = text(q.input, member);
    let Some(mut user) = find(tx, region, &organization.id, identifier)? else {
        // DeleteUser declares no such error: it changes nothing then.
        if q.call.name == "DeleteUser" {
            return Ok(Fields::new());
        }
        return Err(fault(
            "validation",
            "EntityNotFoundException",
            format!(
                "The user {identifier} does not exist in the organization {}.",
                organization.id
            ),
        )
        .into());
    };
    let taken = |address: &str| -> Result<bool> {
        Ok(read::list(tx, MODEL, region, "user", &organization.id)?
            .iter()
            .any(|other| other.id != user.id && rules::holds(&other.document, address)))
    };
    let change = Change {
        operation: q.call.name,
        input: q.input,
        identifier,
        organization,
        now: &stamp::format(q.env.now),
    };
    match change.decide(&user.document, taken)? {
        Outcome::Answer(out) => return Ok(out),
        Outcome::Delete => write::delete_row(tx, &user)?,
        Outcome::Store(document) => {
            user.document = document;
            write::update_row(tx, &user)?;
        }
    }
    Ok(Fields::new())
}

//! AWS IoT Core. Each part lists the sites that it serves.
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, fault, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::{self, Row, page, read},
    value::{Failure, project, stamp},
};
use time::OffsetDateTime;

mod audit;
mod certificates;
pub(crate) mod detect;
mod groups;
pub(super) mod jobs;
mod message;
mod principals;
mod registry;
mod rules;
mod targets;
mod x509;

const PARTS: &[&[Attachment]] = &[
    &[("iot.preflight", Hook::Preflight(preflight))],
    registry::HOOKS,
    groups::HOOKS,
    jobs::HOOKS,
    certificates::HOOKS,
    principals::HOOKS,
    targets::HOOKS,
    audit::HOOKS,
    audit::SETTINGS,
    audit::FINDINGS,
    detect::HOOKS,
];

pub(super) static HOOKS: LazyLock<Vec<Attachment>> = LazyLock::new(|| PARTS.concat());

/// Only a topic rule is checked against its targets before it is stored.
fn preflight(q: &mut Lookup<'_, '_, '_, '_>) -> Result<()> {
    if !matches!(q.call.name, "CreateTopicRule" | "ReplaceTopicRule") {
        return Ok(());
    }
    Err(fault(
        "unimplemented",
        "",
        "The simulator does not implement the actions of AWS IoT topic rules.",
    )
    .into())
}

fn refuse(message: impl Into<String>) -> Failure {
    fault("validation", "InvalidRequestException", message)
}

fn not_found(message: impl Into<String>) -> Failure {
    fault("notfound", "ResourceNotFoundException", message)
}

fn named(q: &Lookup<'_, '_, '_, '_>, kind: &str, name: &str) -> String {
    let (region, account) = (&q.call.region, q.env.account);
    format!("arn:aws:iot:{region}:{account}:{kind}/{name}")
}

/// Split the ARN of a thing or a thing group of this partition into its
/// Region, account, kind and name.
fn target(arn: &str) -> Option<[&str; 4]> {
    let parts = arn.splitn(6, ':').collect::<Vec<_>>();
    let ["arn", "aws", "iot", region, account, resource] = parts[..] else {
        return None;
    };
    let (kind, name) = resource.split_once('/')?;
    let named = (1..=128).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b':' | b'_' | b'-'));
    (named && matches!(kind, "thing" | "thinggroup")).then_some([region, account, kind, name])
}

fn absent(error: &store::Error) -> bool {
    matches!(
        error,
        store::Error::Database(rusqlite::Error::QueryReturnedNoRows)
    )
}

/// The row of a thing or a static thing group of this Region and account.
fn registered(
    db: &rusqlite::Connection,
    region: &str,
    account: &str,
    arn: &str,
    kind: &str,
) -> Result<Row> {
    let label = if kind == "thing" {
        "Thing"
    } else {
        "Thing group"
    };
    let name = match target(arn) {
        Some([r, a, k, name]) if r == region && a == account && k.eq_ignore_ascii_case(kind) => {
            name
        }
        _ => return Err(not_found(format!("{label} {arn} does not exist.")).into()),
    };
    read::find_by(db, "iot", region, kind, "", name, "name").map_err(|error| {
        if absent(&error) {
            not_found(format!("{label} {name} does not exist.")).into()
        } else {
            error.into()
        }
    })
}

/// A whole number of the request, such as a page size.
fn number(fields: &Fields, member: &str) -> Option<i64> {
    match fields.get(member) {
        Some(Raw::Number(n)) => n.parse().ok(),
        _ => None,
    }
}

fn given<'a>(fields: &'a Fields, member: &str) -> Option<&'a str> {
    fields.contains_key(member).then(|| text(fields, member))
}

fn flag(fields: &Fields, member: &str) -> bool {
    fields.get(member) == Some(&Raw::Bool(true))
}

fn words(value: impl Into<String>) -> Raw {
    Raw::String(value.into())
}

fn object<const N: usize>(members: [(&str, Raw); N]) -> Raw {
    Raw::Object(fields(members))
}

fn fields<const N: usize>(members: [(&str, Raw); N]) -> Fields {
    members.map(|(name, value)| (name.to_owned(), value)).into()
}

fn millis(time: OffsetDateTime) -> i64 {
    time.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

fn moment(ms: i64) -> Result<OffsetDateTime> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_err(|_| store::Error::Invalid("AWS IoT time").into())
}

/// A stored time as the official output shows it.
fn shown(ms: i64) -> Result<Raw> {
    moment(ms).map(|time| Raw::String(stamp::format(time)))
}

/// What the function built, as the official output of the operation.
fn answer(q: &Lookup<'_, '_, '_, '_>, out: Fields) -> Result<Fields> {
    let model = q.call.service.model();
    let shape = model
        .operations
        .get(q.call.name)
        .and_then(|operation| operation.output.as_deref())
        .ok_or_else(internal)?;
    match project(model, shape, &Raw::Object(out), 0) {
        Some(Raw::Object(out)) => Ok(out),
        _ => Err(internal().into()),
    }
}

/// An item of a list with the place from which its next page continues.
type Item = (i64, Raw);

/// The names of the members that page one list.
struct Paging {
    token: &'static str,
    limit: &'static str,
    next: &'static str,
}
const BY_MARKER: Paging = Paging {
    token: "marker",
    limit: "pageSize",
    next: "nextMarker",
};
const BY_TOKEN: Paging = Paging {
    token: "nextToken",
    limit: "maxResults",
    next: "nextToken",
};
const PAGE: i64 = 25;

/// One page of items that are already in list order. Its token is bound to
/// the operation, the Region and the scope.
fn paged(
    q: &Lookup<'_, '_, '_, '_>,
    items: Vec<Item>,
    scope: &str,
    ascending: bool,
    paging: &Paging,
    member: &str,
) -> Result<Fields> {
    let limit = number(q.input, paging.limit).unwrap_or(PAGE);
    let (name, region) = (q.call.name, &q.call.region);
    let after = match given(q.input, paging.token) {
        None => None,
        Some(token) => Some(
            page::page_after(token, name, region, scope)
                .ok_or_else(|| refuse("The pagination token does not belong to this request."))?,
        ),
    };
    let (shown, next) = cut(items, after, limit, ascending);
    let mut out = fields([(member, Raw::Array(shown))]);
    if let Some(last) = next {
        let token = page::page_token(name, region, scope, last);
        out.insert(paging.next.into(), Raw::String(token));
    }
    answer(q, out)
}

/// The items of a page and, when more follow, the place of its last one.
fn cut(
    items: Vec<Item>,
    after: Option<i64>,
    limit: i64,
    ascending: bool,
) -> (Vec<Raw>, Option<i64>) {
    let mut rest = items
        .into_iter()
        .skip_while(|(seq, _)| {
            after.is_some_and(|after| {
                if ascending {
                    *seq <= after
                } else {
                    *seq >= after
                }
            })
        })
        .peekable();
    let (mut shown, mut last) = (Vec::new(), None);
    while (shown.len() as i64) < limit
        && let Some((seq, item)) = rest.next()
    {
        last = Some(seq);
        shown.push(item);
    }
    (shown, last.filter(|_| rest.peek().is_some()))
}

/// What binds the pages of a list to its filters.
fn scope(input: &tenka_sim_aws_catalog::attach::Input) -> Result<String> {
    Ok(store::fingerprint(input, &["nextToken", "maxResults"]).map_err(Failure::from)?)
}

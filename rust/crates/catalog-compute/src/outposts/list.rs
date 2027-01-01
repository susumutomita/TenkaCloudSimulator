//! The lists of sites and Outposts. A filter keeps the rows that equal any of
//! its values, and the filters together keep the rows that match them all.
use tenka_sim_aws_catalog::{
    attach::{self, Input, fault},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, page, read},
    value::{Canonical, Failure},
};

/// More than a Region can hold, so a list without MaxResults is never cut.
const DEFAULT_PAGE: usize = 100;

type Filter = (&'static str, &'static str);
const SITES: &[Filter] = &[
    (
        "OperatingAddressCountryCodeFilter",
        "OperatingAddressCountryCode",
    ),
    (
        "OperatingAddressStateOrRegionFilter",
        "OperatingAddressStateOrRegion",
    ),
    ("OperatingAddressCityFilter", "OperatingAddressCity"),
];
const OUTPOSTS: &[Filter] = &[
    ("LifeCycleStatusFilter", "LifeCycleStatus"),
    ("AvailabilityZoneFilter", "AvailabilityZone"),
    ("AvailabilityZoneIdFilter", "AvailabilityZoneId"),
];

pub(super) fn bad_token() -> Failure {
    fault("token", "", "Invalid pagination token for this request.")
}

/// The operation, Region and filters that a token belongs to.
fn digest(operation: &str, region: &str, scope: &str) -> String {
    page::page_token(operation, region, scope, 0)
        .chars()
        .take(16)
        .collect()
}

/// The official form is `<digits>##<non-space>`.
pub(super) fn token(digest: &str, after: i64) -> String {
    format!("{after}##{digest}")
}
pub(super) fn after(text: &str, digest: &str) -> Option<i64> {
    let (number, _) = text.split_once("##")?;
    let after = number.parse::<i64>().ok().filter(|n| *n >= 0)?;
    (text == token(digest, after)).then_some(after)
}

pub(super) fn matches(row: &Row, filters: &[Filter], input: &Fields) -> bool {
    filters.iter().all(|(member, stored)| {
        let Some(Raw::Array(values)) = input.get(*member) else {
            return true;
        };
        row.document
            .get(*stored)
            .is_some_and(|value| values.contains(value))
    })
}

pub(super) fn run(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let (kind, filters) = match q.call.name {
        "ListSites" => ("site", SITES),
        _ => ("outpost", OUTPOSTS),
    };
    let mut scope = input.clone();
    scope.retain(|member, _| filters.iter().any(|(filter, _)| filter == member));
    let scope = store::fingerprint(&scope, &[]).map_err(Failure::from)?;
    let digest = digest(q.call.name, &q.call.region, &scope);
    let start = match q.input.get("NextToken") {
        Some(Raw::String(text)) => after(text, &digest).ok_or_else(bad_token)?,
        _ => 0,
    };
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) => usize::try_from(*n).unwrap_or(1).clamp(1, DEFAULT_PAGE),
        _ => DEFAULT_PAGE,
    };
    let service = &q.call.service.definition().model;
    let mut rows = read::list(q.db, service, &q.call.region, kind, "")?;
    rows.retain(|row| row.seq > start && matches(row, filters, q.input));
    let more = rows.len() > limit;
    rows.truncate(limit);
    let next = match rows.last() {
        Some(last) if more => token(&digest, last.seq),
        _ => String::new(),
    };
    let resource = attach::resource(q, kind)?;
    Ok(out.list_output(resource, &rows, "NextToken", &next)?)
}

//! The registered operations of AWS Health. The events are those of the
//! operator's file; without it there is none.
use super::{Catalog, Error};
use serde_json::Value;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, refuse},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::Failure,
};
use tenka_sim_rules::aws::REGIONS;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// The option that names the operator's file.
pub const FILE: &str = "health-events-file";

pub(crate) const HOOKS: &[Attachment] = &[
    ("health.DescribeEvents.handle", Hook::Handle(serve)),
    ("health.DescribeEventDetails.handle", Hook::Handle(serve)),
    (
        "health.DescribeAffectedEntities.handle",
        Hook::Handle(serve),
    ),
    (
        "health.DescribeEntityAggregates.handle",
        Hook::Handle(serve),
    ),
    ("health.DescribeEventAggregates.handle", Hook::Handle(serve)),
    ("health.DescribeEventTypes.handle", Hook::Handle(serve)),
];

/// Refuse a file that the service could not serve, before the start.
pub fn check(data: &[u8]) -> std::result::Result<(), &'static str> {
    Catalog::load(data, REGIONS)
        .map(|_| ())
        .map_err(|_| "invalid AWS Health events file")
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    attach::plainly(
        q,
        input,
        |call| {
            let now = OffsetDateTime::parse(call.now, &Rfc3339).map_err(|_| Error::Internal)?;
            let events = match call.operator.files.get(FILE) {
                Some(data) => Catalog::load(data, REGIONS)?,
                None => Catalog::default(),
            };
            events.read(
                call.operation,
                &seconds(call.input),
                call.account,
                (now.unix_timestamp_nanos() / 1_000_000) as i64,
                call.allow,
            )
        },
        refusal,
    )
}

/// The filter with the numbers that the catalog of events compares.
fn seconds(input: &Value) -> Value {
    let mut input = input.clone();
    for ranges in ["startTimes", "endTimes", "lastUpdatedTimes"] {
        let ranges = input.pointer_mut(&format!("/filter/{ranges}"));
        for range in ranges.and_then(Value::as_array_mut).into_iter().flatten() {
            for time in range
                .as_object_mut()
                .into_iter()
                .flat_map(|range| range.values_mut())
            {
                if let Some(millis) = attach::millis(time) {
                    *time = (millis as f64 / 1000.).into();
                }
            }
        }
    }
    input
}

fn refusal(error: Error) -> Option<Failure> {
    let (code, message) = match error {
        Error::UnsupportedLocale => (
            "UnsupportedLocale",
            "The specified locale is not supported; only en is supported.",
        ),
        Error::InvalidPaginationToken => (
            "InvalidPaginationToken",
            "The specified pagination token (nextToken) is not valid.",
        ),
        Error::ValidationException | Error::UnknownOperationException => (
            "ValidationException",
            "The filter or the named events of the request are not valid in the simulator.",
        ),
        Error::AccessDeniedException | Error::InvalidFixture | Error::Internal => return None,
    };
    Some(refuse(code, message))
}

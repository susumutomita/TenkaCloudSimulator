//! Queries over the records of Timestream for LiveAnalytics, and the
//! discovery of the endpoint that serves them.
use serde_json::json;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, refuse, reply},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
};
use tenka_sim_rules::sdk::Arrived;

mod plan;
mod query;
mod snapshot;

pub(crate) const QUERY: &[Attachment] = &[
    ("timestream-query.Query.handle", Hook::Handle(query::serve)),
    (
        "timestream-query.DescribeEndpoints.handle",
        Hook::Handle(endpoints),
    ),
];
pub(crate) const WRITE: &[Attachment] = &[(
    "timestream-write.DescribeEndpoints.handle",
    Hook::Handle(endpoints),
)];

fn endpoints(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let arrived = q.call.request.extensions().get::<Arrived>();
    let Some(Arrived(address)) = arrived.filter(|a| a.0.ip().is_loopback() && a.0.port() != 0)
    else {
        return Err(refuse(
            "InvalidEndpointException",
            "Discovery requires this team's numeric loopback listener.",
        )
        .into());
    };
    let endpoint = json!({"Address": address.to_string(), "CachePeriodInMinutes": 1});
    reply(q, &json!({"Endpoints": [endpoint]}))
}

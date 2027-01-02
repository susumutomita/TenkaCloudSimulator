//! The registered operations of AWS Batch: job definitions. Compute
//! environments, queues and jobs are not served yet.
use super::{Definitions, Error};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::Failure,
};

pub(crate) const HOOKS: &[Attachment] = &[
    ("batch.RegisterJobDefinition", Hook::Handle(serve)),
    ("batch.DeregisterJobDefinition", Hook::Handle(serve)),
    ("batch.DescribeJobDefinitions", Hook::Handle(serve)),
];

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    attach::plainly(
        q,
        input,
        |call| {
            let definitions = Definitions {
                db: call.tx,
                region: call.region,
                account: call.account,
            };
            match call.operation {
                "RegisterJobDefinition" => definitions.register(call.input, call.allow),
                "DeregisterJobDefinition" => definitions.deregister(call.input, call.allow),
                _ => definitions.describe(call.input, call.allow),
            }
        },
        refusal,
    )
}

fn refusal(error: Error) -> Option<Failure> {
    Some(match error {
        Error::Invalid(message) => attach::fault("validation", "", message),
        Error::Limit(message) => attach::fault("limit", "", message),
        Error::Conflict => attach::fault(
            "conflict",
            "",
            "The job definition changed during the request; try again.",
        ),
        Error::Denied | Error::Storage => return None,
    })
}

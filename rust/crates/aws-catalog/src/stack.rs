//! A creation that a CloudFormation stack declares. It passes the input shape
//! and the checks of the operation, and the stack stores the row it gives.
use crate::{
    Route, Service,
    attach::Checked,
    dispatch::Fields,
    generate::{Entropy, Environment},
    prepare::Candidate,
    raw::{self, Raw},
    references,
    store::Row,
    validate,
};
use anyhow::{Result, anyhow, bail};
use serde_json::Value;
use time::OffsetDateTime;

pub(crate) fn error(e: references::Error) -> anyhow::Error {
    match e {
        references::Error::Store(e) => e.into(),
        references::Error::Modeled(e) => e.fault.into(),
    }
}

// The declarations use their validated name as their identity.
struct Named;
impl Entropy for Named {
    fn fill(&mut self, _: &mut [u8]) -> Result<()> {
        bail!("unexpected generated identity in a stack declaration")
    }
}

pub(crate) fn declare(
    service: &'static Service,
    operation: &'static str,
    kind: &str,
    (region, account): (&str, &str),
    input: &Value,
    now: OffsetDateTime,
    check: impl FnOnce(&mut Fields) -> Checked,
) -> Result<(&'static Value, Row)> {
    let Route::Declared { spec, .. } = service.route(operation) else {
        bail!("missing declaration of {operation}")
    };
    let resource = service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == kind)
        .ok_or_else(|| anyhow!("missing resource {kind}"))?;
    let raw = Raw::Object(raw::json_object(&serde_json::to_vec(input)?)?);
    let canonical = validate::input(service, operation, &raw).map_err(|e| e.fault)?;
    let mut fields = Fields::new();
    for (key, value) in canonical {
        fields.insert(key, value.stored()?);
    }
    check(&mut fields).map_err(|e| e.fault)?;
    let candidate = Candidate {
        service,
        name: operation,
        region,
        spec,
        input: &fields,
    };
    let environment = &mut Environment {
        region,
        account,
        principal: "",
        now,
        entropy: &mut Named,
    };
    let row = candidate
        .build(environment, resource, None, 0)
        .map_err(error)?;
    Ok((resource, row))
}

//! A resource that a CloudFormation stack declares. It has the input shape, the
//! bounds and the fields of the operation that creates the same resource.
use crate::{
    Route, Service,
    dispatch::Fields,
    generate::{Entropy, Environment},
    prepare::Candidate,
    raw::{self, Raw},
    references,
    store::Row,
    validate,
    value::Failure,
};
use anyhow::{Result, anyhow, bail};
use serde_json::Value;
use time::OffsetDateTime;

pub(crate) struct Declared {
    pub resource: &'static Value,
    pub row: Row,
}

pub(crate) struct Creation<'a> {
    pub service: &'static Service,
    pub operation: &'static str,
    pub kind: &'a str,
    pub region: &'a str,
    pub account: &'a str,
    /// In whole milliseconds, as the catalog writes its times.
    pub now: OffsetDateTime,
}

pub(crate) fn plain(error: references::Error) -> anyhow::Error {
    match error {
        references::Error::Store(e) => e.into(),
        references::Error::Modeled(e) => e.fault.into(),
    }
}

// Every such resource has its validated name as its identity.
struct Named;
impl Entropy for Named {
    fn fill(&mut self, _: &mut [u8]) -> Result<()> {
        bail!("unexpected generated identity in a stack declaration")
    }
}

impl Creation<'_> {
    pub fn read(
        &self,
        input: &Value,
        check: impl FnOnce(&mut Fields) -> Result<(), Failure>,
    ) -> Result<Declared> {
        let Route::Declared { spec, .. } = self.service.route(self.operation) else {
            bail!("missing declaration for {}", self.operation)
        };
        let resource = self
            .service
            .definition()
            .resources
            .iter()
            .find(|r| r["Kind"] == self.kind)
            .ok_or_else(|| anyhow!("missing resource {}", self.kind))?;
        let raw = Raw::Object(raw::json_object(&serde_json::to_vec(input)?)?);
        let canonical = validate::input(self.service, self.operation, &raw).map_err(|e| e.fault)?;
        let mut fields = Fields::new();
        for (key, value) in canonical {
            fields.insert(key, value.stored()?);
        }
        check(&mut fields).map_err(|e| e.fault)?;
        let candidate = Candidate {
            service: self.service,
            name: self.operation,
            region: self.region,
            spec,
            input: &fields,
        };
        let mut environment = Environment {
            region: self.region,
            account: self.account,
            principal: "",
            now: self.now,
            entropy: &mut Named,
        };
        let row = candidate.build(&mut environment, resource, None, 0);
        Ok(Declared {
            resource,
            row: row.map_err(plain)?,
        })
    }
}

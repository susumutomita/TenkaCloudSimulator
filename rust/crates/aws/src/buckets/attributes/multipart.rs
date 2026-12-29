//! Bind the upload declaration to the same metadata stored on object versions.
use super::{Attributes, Checksum, Failure, checksum, invalid};
use tenka_sim_rules::buckets::{attributes::Algorithm, multipart::checksum::Plan};

pub(in crate::buckets) fn digest(algorithm: Algorithm, data: &[u8]) -> String {
    checksum::digest(algorithm, data)
}

pub(in crate::buckets) fn save(
    mut attributes: Attributes,
    plan: Option<Plan>,
    value: &str,
) -> Result<String, Failure> {
    attributes.checksum = plan.map(|p| Checksum {
        algorithm: p.algorithm.name().into(),
        kind: p.kind().into(),
        value: value.into(),
    });
    attributes.save()
}

pub(in crate::buckets) fn load(raw: &str) -> Result<(Attributes, Option<Plan>), Failure> {
    let attributes = Attributes::load(raw)?;
    let plan = match attributes.checksum.as_ref() {
        None => None,
        Some(c) => Some(
            Plan::parse(&c.algorithm, &c.kind)
                .map_err(|_| invalid())?
                .ok_or_else(invalid)?,
        ),
    };
    Ok((attributes, plan))
}

//! The domain name of a distribution, for a template that asks for it.
use super::{
    Channel,
    request::{Attributes, CustomRequest},
};
use crate::{clock::Ctx, form::Form, ports::Naming, provision::new_fault, stacks};
use anyhow::{Result, bail};
use http::Method;
use serde::Deserialize;

#[derive(Default, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
struct Wanted {
    distribution_id: String,
}

fn is_distribution(id: &str) -> bool {
    (1..=64).contains(&id.len())
        && id
            .bytes()
            .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit())
}

impl Channel {
    /// It changes nothing.
    pub(super) fn distribution_domain(
        &self,
        ctx: &Ctx,
        _region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        let fault = |kind: &'static str| new_fault("GetDistribution", "DistributionId", kind);
        if request.deletes() {
            return Ok(Attributes::new());
        }
        let wanted: Wanted = serde_json::from_str(&request.properties).unwrap_or_default();
        let id = wanted.distribution_id;
        if !is_distribution(&id) {
            bail!(fault("invalid distribution ID"));
        }
        let name = format!("{}.cloudfront.net", id.to_ascii_lowercase());
        let mut domain = name.clone();
        if self.naming == Naming::Dynamic {
            let path = format!("/2020-05-31/distribution/{id}");
            let answer = self.emulator.rest(
                ctx,
                "us-east-1",
                "cloudfront",
                Method::GET,
                &path,
                Form::default(),
                None,
            );
            domain = answer
                .ok()
                .filter(|(_, status)| *status == 200)
                .zip(self.names.as_deref())
                .and_then(|((data, _), names)| {
                    let named = names.distributions(data);
                    stacks::xml(&named, |root| stacks::text_at(root, "DomainName")).ok()
                })
                .filter(|domain| !domain.is_empty())
                .ok_or_else(|| fault("the AWS Emulator does not describe the distribution"))?;
        }
        *physical = name;
        Ok(Attributes::from_iter([(
            "DomainName".into(),
            domain.into(),
        )]))
    }
}

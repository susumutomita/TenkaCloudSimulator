//! Keep the requester's region separate from the storage scope. Several
//! services accept regional endpoints but share one partition-wide store.
use crate::{Route, Service, raw::Fault, route::header};
use http::{
    Method, Request,
    header::{CONTENT_LENGTH, TRANSFER_ENCODING},
};
use percent_encoding::percent_decode_str;
mod endpoints;
#[cfg(test)]
mod tests;

const GLOBAL: &str = "aws-global";
const DEFAULT: &str = "us-east-1";

fn credential(authorization: &str) -> Option<&str> {
    authorization
        .split_once("Credential=")
        .map(|(_, tail)| tail)
}
fn signed_region(authorization: &str) -> Option<&str> {
    let tail = credential(authorization)?;
    let scope = tail.split_once(',').map_or(tail, |(s, _)| s).trim();
    let mut parts = scope.split('/');
    let name = parts.nth(2)?;
    (parts.nth(1).is_some() && parts.next().is_none()).then_some(name)
}
fn select<'a>(signed: Option<&'a str>, hint: &'a str) -> &'a str {
    match signed.unwrap_or(hint) {
        "" => DEFAULT,
        region => region,
    }
}

pub fn caller(r: &Request<Vec<u8>>) -> String {
    select(
        signed_region(header(r, "authorization")),
        header(r, "x-simulator-region"),
    )
    .into()
}

pub fn scope(service: &Service, resource: &str, region: &str) -> String {
    let global = service
        .definition()
        .resources
        .iter()
        .find(|r| r.get("Kind").and_then(|v| v.as_str()) == Some(resource))
        .and_then(|r| r.get("Global"))
        .and_then(|v| v.as_bool())
        .unwrap_or(false);
    if global { GLOBAL } else { region }.to_owned()
}

pub fn region(
    service: &Service,
    r: &Request<Vec<u8>>,
    supported: &[String],
) -> Result<String, Fault> {
    let auth = header(r, "authorization");
    if !auth.is_empty() && !credential(auth).is_some_and(|s| s.starts_with("TCSIM")) {
        return Err(Fault {
            kind: "denied".into(),
            message: "Use unsigned requests or dummy TCSIM credentials.".into(),
        });
    }
    if !header(r, "x-amz-security-token").is_empty() {
        return Err(Fault::invalid("Session tokens are not supported."));
    }
    let hint = header(r, "x-simulator-region");
    let signed = signed_region(auth);
    if !hint.is_empty() && signed.is_some_and(|s| s != hint) {
        return Err(Fault::invalid(
            "Region header and credential scope disagree.",
        ));
    }
    let region = select(signed, hint);
    if !supported.iter().any(|s| s == region) {
        return Err(Fault::invalid("Unsupported simulator region."));
    }
    let spec = service.definition();
    if spec.global {
        global(service, r, region)?;
        return Ok(GLOBAL.into());
    }
    match spec.model.as_str() {
        "marketplace-catalog" if region != DEFAULT => {
            return Err(Fault::invalid(
                "The AWS Marketplace Catalog API endpoint is in us-east-1.",
            ));
        }
        "devicefarm" if region != "us-west-2" => {
            return Err(Fault::invalid(format!(
                "AWS Device Farm has no endpoint in {}; its only endpoint is us-west-2.",
                region.trim()
            )));
        }
        "workspaces-thin-client" if legacy_cleanup(r) => {}
        model => endpoints::regional(model, region)?,
    }
    Ok(region.into())
}

fn global(service: &Service, r: &Request<Vec<u8>>, region: &str) -> Result<(), Fault> {
    let message = match service.definition().model.as_str() {
        "savingsplans" if region != DEFAULT => "The Savings Plans endpoint is in us-east-1.",
        "globalaccelerator" if region != "us-west-2" => {
            "All Global Accelerator API operations run in US West (Oregon) us-west-2."
        }
        "health" if !matches!(region, "us-east-1" | "us-east-2") => {
            "The AWS Health endpoints sign for us-east-1 (active) and us-east-2 (passive)."
        }
        "trustedadvisor" if !endpoints::ADVISOR.contains(&region) => {
            return Err(Fault::invalid(format!(
                "The Trusted Advisor API has no endpoint in {region}."
            )));
        }
        "ce" if region != DEFAULT => {
            let name = header(r, "x-amz-target")
                .split_once('.')
                .map_or("", |(_, name)| name);
            if !matches!(service.route(name), Route::Declared { spec, .. } if spec.get("Kind").and_then(|v| v.as_str()) == Some("query"))
            {
                return Ok(());
            }
            "The Cost Explorer query endpoint is in us-east-1."
        }
        _ => return Ok(()),
    };
    Err(Fault::invalid(message))
}

// Earlier versions stored environments outside the current endpoint set.
fn legacy_cleanup(r: &Request<Vec<u8>>) -> bool {
    (r.method() == Method::GET || r.method() == Method::DELETE)
        && r.body().is_empty()
        && !r.headers().contains_key(TRANSFER_ENCODING)
        && r.headers()
            .get(CONTENT_LENGTH)
            .is_none_or(|v| v.to_str().ok().and_then(|s| s.parse::<u64>().ok()) == Some(0))
        && percent_decode_str(r.uri().path())
            .decode_utf8_lossy()
            .starts_with("/environments")
}

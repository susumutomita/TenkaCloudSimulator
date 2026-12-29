//! Only the local REST management calls in the S2-11 SDK scenario.
use super::{Plan, request};
use anyhow::{Result, bail, ensure};
use std::collections::BTreeSet;

pub(super) fn id(value: &str) -> bool {
    value.len() == 10
        && value
            .bytes()
            .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
}

pub(super) fn operation(method: &str, path: &str) -> Result<&'static str> {
    let parts = path.split('/').collect::<Vec<_>>();
    let ["", "restapis", rest @ ..] = parts.as_slice() else {
        bail!("unknown API Gateway root")
    };
    if let Some(api) = rest.first() {
        ensure!(id(api), "invalid API ID")
    }
    let name = match (method, rest) {
        ("POST", []) => "CreateRestApi",
        ("GET", []) => "GetRestApis",
        ("GET", [_]) => "GetRestApi",
        ("DELETE", [_]) => "DeleteRestApi",
        ("GET", [_, "resources"]) => "GetResources",
        ("POST", [_, "resources", r]) if id(r) => "CreateResource",
        ("GET", [_, "resources", r]) if id(r) => "GetResource",
        ("DELETE", [_, "resources", r]) if id(r) => "DeleteResource",
        ("PUT", [_, "resources", r, "methods", "ANY"]) if id(r) => "PutMethod",
        ("GET", [_, "resources", r, "methods", "ANY"]) if id(r) => "GetMethod",
        ("PUT", [_, "resources", r, "methods", "ANY", "integration"]) if id(r) => "PutIntegration",
        ("POST", [_, "deployments"]) => "CreateDeployment",
        ("GET", [_, "deployments", d]) if id(d) => "GetDeployment",
        ("POST", [_, "stages"]) => "CreateStage",
        ("GET", [_, "stages", "practice"]) => "GetStage",
        ("DELETE", [_, "stages", "practice"]) => "DeleteStage",
        _ => bail!("unsupported API Gateway request"),
    };
    Ok(name)
}

// Do not combine partial coverage on separate states. Every operation has
// to succeed, and be refused to the restricted identity, on both teams.
pub(super) fn verify(plans: &[Plan]) -> Result<()> {
    let inv: crate::Items =
        serde_json::from_str(include_str!("../../../../../parity/inventory.json"))?;
    let required = inv["aws.native.ops"]
        .iter()
        .filter(|n| n.starts_with("apigateway:"))
        .cloned()
        .collect::<BTreeSet<_>>();
    ensure!(
        required.len() == 16 && plans.len() == 4 && plans[0].launch.state != plans[1].launch.state,
        "expected two API Gateway teams and restarts"
    );
    for (first, reopened) in plans[..2].iter().zip(&plans[2..]) {
        ensure!(
            first.launch.state == reopened.launch.state,
            "API Gateway state did not reopen"
        );
        let mut ok = BTreeSet::new();
        let mut denied = BTreeSet::new();
        for e in first.exchanges.iter().chain(&reopened.exchanges) {
            let op = request::operation(e)?;
            if !op.starts_with("apigateway:") {
                continue;
            }
            let success = match e.method.as_str() {
                "GET" => 200,
                "DELETE" => 202,
                _ => 201,
            };
            if e.status == 403 {
                denied.insert(op);
            } else {
                ensure!(e.status == success, "unexpected status for {op}");
                ok.insert(op);
            }
        }
        ensure!(
            ok == required && denied == required,
            "incomplete API Gateway lifecycle coverage"
        );
    }
    Ok(())
}

#[test]
fn only_management_paths_are_admitted() {
    let base = "/restapis/adefc12345/resources/6789012345/methods/ANY";
    assert_eq!(
        operation("PUT", &format!("{base}/integration")).unwrap(),
        "PutIntegration"
    );
    assert!(operation("POST", base).is_err());
    assert!(operation("GET", "/restapis/../resources").is_err());
    assert!(operation("GET", "/restapis/adefc12345/stages/practice/invoke").is_err());
    assert!(operation("GET", "/restapis/adefc12345?x").is_err());
}

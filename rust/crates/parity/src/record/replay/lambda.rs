//! Only compare --unit S2-07 may register the local executable fixture.
//! A supplied recording cannot register a function or select its host.
use super::{Plan, request};
use anyhow::{Context, Result, ensure};
use std::{collections::BTreeSet, fs::File, path::Path, sync::OnceLock};

static REGISTERED: OnceLock<()> = OnceLock::new();
pub(super) fn active() -> bool {
    REGISTERED.get().is_some()
}

pub(super) fn visit(path: &str) -> bool {
    path.strip_prefix("/_lambda-url/us-east-1/")
        .and_then(|s| s.strip_suffix("/ready"))
        .is_some_and(|id| {
            id.len() == 32
                && id
                    .bytes()
                    .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
        })
}

pub(super) fn operation(method: &str, path: &str, query: &str) -> Result<&'static str> {
    ensure!(active(), "unregistered Lambda request");
    let parts = path.split('/').collect::<Vec<_>>();
    let op = match (method, parts.as_slice()) {
        ("POST", ["", "2015-03-31", "functions"]) => "CreateFunction",
        ("GET", ["", "2015-03-31", "functions"]) => "ListFunctions",
        ("GET", ["", "2015-03-31", "functions", "parity-handler"]) => "GetFunction",
        ("DELETE", ["", "2015-03-31", "functions", "parity-handler"]) => "DeleteFunction",
        (
            "GET",
            [
                "",
                "2015-03-31",
                "functions",
                "parity-handler",
                "configuration",
            ],
        ) => "GetFunctionConfiguration",
        ("PUT", ["", "2015-03-31", "functions", "parity-handler", "code"]) => "UpdateFunctionCode",
        (
            "POST",
            [
                "",
                "2015-03-31",
                "functions",
                "parity-handler",
                "invocations",
            ],
        ) => "Invoke",
        ("POST", ["", "2015-03-31", "functions", "parity-handler", "policy"]) => "AddPermission",
        ("GET", ["", "2015-03-31", "functions", "parity-handler", "policy"]) => "GetPolicy",
        (
            "DELETE",
            [
                "",
                "2015-03-31",
                "functions",
                "parity-handler",
                "policy",
                "url" | "invoke",
            ],
        ) => "RemovePermission",
        ("POST", ["", "2021-10-31", "functions", "parity-handler", "url"]) => {
            "CreateFunctionUrlConfig"
        }
        ("GET", ["", "2021-10-31", "functions", "parity-handler", "url"]) => "GetFunctionUrlConfig",
        ("DELETE", ["", "2021-10-31", "functions", "parity-handler", "url"]) => {
            "DeleteFunctionUrlConfig"
        }
        _ => anyhow::bail!("unsupported Lambda route"),
    };
    ensure!(
        query.is_empty()
            || op == "RemovePermission"
                && query
                    .strip_prefix("RevisionId=")
                    .is_some_and(|v| v.len() == 32
                        && v.bytes()
                            .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_uppercase())),
        "unexpected Lambda query"
    );
    Ok(op)
}

pub(super) fn verify(path: &Path, plans: &[Plan]) -> Result<()> {
    ensure!(REGISTERED.set(()).is_ok(), "duplicate Lambda registration");
    let labels: Vec<(String, u16)> = serde_json::from_reader(File::open(path)?)?;
    let mut labels = labels.into_iter();
    let inv: crate::Items =
        serde_json::from_str(include_str!("../../../../../parity/inventory.json"))?;
    let ops = inv["aws.native.ops"]
        .iter()
        .filter(|n| n.starts_with("lambda:"))
        .cloned()
        .collect::<BTreeSet<_>>();
    ensure!(
        plans.len() == 4 && !ops.is_empty() && plans[0].launch.state != plans[1].launch.state,
        "expected two Lambda teams"
    );
    let mut allowed = [BTreeSet::new(), BTreeSet::new()];
    let mut denied = allowed.clone();
    for (i, plan) in plans.iter().enumerate() {
        let team = i % 2;
        ensure!(
            plans[team].launch.state == plan.launch.state,
            "Lambda database changed"
        );
        let mut visits = vec![];
        let mut called = false;
        for e in &plan.exchanges {
            let op = request::operation(e)?;
            if op != "simulator:FunctionUrl" && !op.starts_with("lambda:") {
                continue;
            }
            let label = labels.next().context("missing Lambda label")?;
            ensure!(
                op == label.0 && e.status == label.1,
                "unexpected Lambda exchange"
            );
            if op == "simulator:FunctionUrl" {
                visits.push(e.status);
            } else if e.status == 403 {
                denied[team].insert(op);
            } else {
                let code = match op.as_str() {
                    "lambda:CreateFunction"
                    | "lambda:AddPermission"
                    | "lambda:CreateFunctionUrlConfig" => 201,
                    "lambda:DeleteFunction"
                    | "lambda:RemovePermission"
                    | "lambda:DeleteFunctionUrlConfig" => 204,
                    _ => 200,
                };
                ensure!(e.status == code, "unexpected {op} status");
                called |= op == "lambda:Invoke";
                allowed[team].insert(op);
            }
        }
        ensure!(
            called && visits == if i < 2 { [403, 200] } else { [200, 403] },
            "missing Lambda execution or URL policy transition"
        );
    }
    ensure!(
        labels.next().is_none() && allowed.iter().chain(&denied).all(|set| set == &ops),
        "incomplete Lambda coverage"
    );
    Ok(())
}

#[test]
fn visit_only_accepts_registered_local_path() {
    let path = format!("/_lambda-url/us-east-1/{}/ready", "a".repeat(32));
    assert!(visit(&path));
    assert!(!visit(&path.replace("ready", "other")));
    assert!(!visit(&path.replace("us-east-1", "us-west-2")));
}

//! Bind botocore operation labels to actual signed Query requests. Both
//! teams must exercise every action with and without permission.
use super::{Plan, request};
use anyhow::{Context, Result, ensure};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs::File,
    path::Path,
};

static REGISTERED: std::sync::OnceLock<()> = std::sync::OnceLock::new();
pub(super) fn active() -> bool {
    REGISTERED.get().is_some()
}

pub(super) fn verify(path: &Path, plans: &[Plan]) -> Result<()> {
    REGISTERED.get_or_init(|| ());
    let labels: Vec<(String, u16)> = serde_json::from_reader(File::open(path)?)?;
    let mut labels = labels.into_iter();
    let inventory: crate::Items =
        serde_json::from_str(include_str!("../../../../../parity/inventory.json"))?;
    let ops: BTreeSet<_> = inventory["aws.native.ops"]
        .iter()
        .filter(|op| op.starts_with("cloudformation:"))
        .cloned()
        .collect();
    ensure!(ops.len() == 6, "CloudFormation registration changed");
    let mut teams = BTreeMap::new();
    for plan in plans {
        let (count, success, denial) = teams
            .entry(&plan.launch.state)
            .or_insert_with(|| (0usize, BTreeSet::new(), BTreeSet::new()));
        *count += 1;
        let mut reads = BTreeSet::new();
        for exchange in &plan.exchanges {
            let op = request::operation(exchange)?;
            if op.starts_with("simulator:") {
                continue;
            }
            let (method, status) = labels.next().context("extra CloudFormation request")?;
            ensure!(
                op == method
                    && status == exchange.status
                    && exchange.target == "/"
                    && request::header(exchange, "content-type")?
                        .is_some_and(|v| v.starts_with("application/x-www-form-urlencoded")),
                "CloudFormation SDK transcript mismatch for {op}"
            );
            match status {
                200 => {
                    reads.insert(op.clone());
                    success.insert(op);
                }
                403 => {
                    denial.insert(op);
                }
                _ => anyhow::bail!("unexpected CloudFormation result"),
            }
        }
        for name in [
            "DescribeStacks",
            "DescribeStackEvents",
            "GetTemplate",
            if *count == 1 {
                "CreateStack"
            } else {
                "DeleteStack"
            },
        ] {
            ensure!(
                reads.contains(&format!("cloudformation:{name}")),
                "missing CloudFormation {name}"
            );
        }
    }
    ensure!(
        teams.len() == 2 && labels.next().is_none(),
        "incomplete CloudFormation recording"
    );
    for (count, success, denial) in teams.into_values() {
        ensure!(
            count == 2 && success == ops && denial == ops,
            "incomplete CloudFormation team coverage"
        );
    }
    Ok(())
}

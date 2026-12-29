//! The standalone SDK fixture must account for every registered SSM action.
//! Fail closed when a new action appears or a guest-only call starts succeeding.
use super::{Plan, request};
use anyhow::{Context, Result, ensure};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs::File,
    path::Path,
};

const GUEST: &[&str] = &[
    "ssm:GetCommandInvocation",
    "ssm:ListCommands",
    "ssm:SendCommand",
    "ssm:PutInventory",
    "ssm:ListInventoryEntries",
    "ssm:StartSession",
    "ssm:ResumeSession",
    "ssm:TerminateSession",
];

pub(super) fn verify(labels: &Path, plans: &[Plan]) -> Result<()> {
    let labels: Vec<(String, u16)> = serde_json::from_reader(File::open(labels)?)?;
    let mut labels = labels.into_iter();
    let inventory: crate::Items =
        serde_json::from_str(include_str!("../../../../../parity/inventory.json"))?;
    let actions: BTreeSet<_> = inventory["aws.native.ops"]
        .iter()
        .filter(|s| s.starts_with("ssm:"))
        .map(String::as_str)
        .collect();
    ensure!(
        actions.len() > GUEST.len() && GUEST.iter().all(|op| actions.contains(op)),
        "SSM inventory changed"
    );
    let mut teams = BTreeMap::new();
    for plan in plans {
        let (launches, allowed, denied) = teams
            .entry(&plan.launch.state)
            .or_insert_with(|| (0usize, BTreeSet::new(), BTreeSet::new()));
        *launches += 1;
        let mut reads = BTreeSet::new();
        for e in &plan.exchanges {
            let action = request::operation(e)?;
            if action.starts_with("simulator:") {
                continue;
            }
            let label = labels.next().context("unexpected SSM request")?;
            ensure!(
                actions.contains(action.as_str())
                    && label.0 == action
                    && label.1 == e.status
                    && e.method == "POST"
                    && e.target == "/"
                    && request::header(e, "content-type")? == Some("application/x-amz-json-1.1")
                    && request::header(e, "x-amz-target")?
                        .and_then(|h| h.strip_prefix("AmazonSSM."))
                        == action.strip_prefix("ssm:"),
                "SSM wire does not match the SDK for {action}"
            );
            if e.status == 403 {
                denied.insert(action);
            } else {
                ensure!(
                    e.status == 200 && !GUEST.contains(&action.as_str()),
                    "unexpected SSM outcome for {action}"
                );
                reads.insert(action.clone());
                allowed.insert(action);
            }
        }
        for op in [
            "ssm:GetDocument",
            "ssm:ListDocumentVersions",
            "ssm:GetParameter",
            "ssm:GetParametersByPath",
        ] {
            ensure!(reads.contains(op), "missing SSM readback: {op}");
        }
    }
    ensure!(
        labels.next().is_none() && teams.len() == 2,
        "incomplete SSM team recording"
    );
    for (count, allowed, denied) in teams.into_values() {
        ensure!(count == 2, "expected two launches per SSM team");
        for op in &actions {
            ensure!(
                denied.contains(*op) && allowed.contains(*op) != GUEST.contains(op),
                "missing SSM coverage: {op}"
            );
        }
    }
    Ok(())
}

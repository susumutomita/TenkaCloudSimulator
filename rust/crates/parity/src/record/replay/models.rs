//! Cross-check the SDK fixture's labels with the actual Go HTTP transcript.
//! The labels contain no request or response data and never drive replay.
use std::collections::{BTreeMap, BTreeSet};
use std::ffi::OsString;
use std::fs::File;
use std::path::Path;

use anyhow::{Context, Result, ensure};

use super::{Plan, request};

pub(super) const SUITE: &str = "model_cases";

pub(super) fn command(services: &[String], labels: &Path) -> Vec<OsString> {
    let mut args = vec![
        "python3".into(),
        "-I".into(),
        "-c".into(),
        include_str!("model_cases.py").into(),
        labels.as_os_str().to_owned(),
    ];
    args.extend(services.iter().map(OsString::from));
    args
}

pub(super) fn verify(
    services: &[String],
    labels: &Path,
    plans: &[Plan],
) -> Result<BTreeMap<String, u16>> {
    let labels: Vec<(String, String)> = serde_json::from_reader(File::open(labels)?)?;
    let mut labels = labels.into_iter();
    let mut cases = BTreeMap::new();
    let mut expected = BTreeSet::new();
    for service in services {
        for kind in ["missing", "over_limit", "wrong_type", "unknown", "denied"] {
            expected.insert(format!("{service} {kind}"));
        }
    }
    for exchange in plans.iter().flat_map(|plan| &plan.exchanges) {
        let op = request::operation(exchange)?;
        let (service, _) = op.split_once(':').context("invalid operation")?;
        if service == "simulator" || op == "s3:CreateBucket" {
            continue;
        }
        let (name, kind) = labels.next().context("extra model request")?;
        ensure!(
            name == op && expected.remove(&format!("{service} {kind}")),
            "unexpected model case {name} {kind} for {op}"
        );
        let status = exchange.status;
        ensure!(
            if kind == "denied" {
                status == 403
            } else {
                matches!(status, 400 | 501)
            },
            "{op} {kind} returned HTTP {status}"
        );
        cases.insert(format!("{op} {kind}"), status);
    }
    ensure!(
        expected.is_empty() && labels.next().is_none(),
        "missing model cases: {expected:?}"
    );
    Ok(cases)
}

/// Several S3 operations share an HTTP method and path. Check the observed
/// selectors against the pinned SDK's operation names before counting them.
pub(super) fn verify_s3(labels: &Path, plans: &[Plan]) -> Result<()> {
    let labels: Vec<(String, u16)> = serde_json::from_reader(File::open(labels)?)?;
    let mut labels = labels.into_iter();
    for exchange in plans.iter().flat_map(|p| &p.exchanges) {
        let name = request::operation(exchange)?;
        if name == "simulator:Health" {
            continue;
        }
        let (operation, status) = labels.next().context("unexpected S3 request")?;
        ensure!(
            operation == name && exchange.status == status,
            "S3 transcript disagrees with SDK for {name}"
        );
    }
    ensure!(labels.next().is_none(), "unrecorded S3 SDK calls");
    Ok(())
}

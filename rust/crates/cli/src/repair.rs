//! Offline operator command only. No simulator startup, migrations or IAM.
use tenkacloud_simulator::Options;

#[cfg(not(any(target_os = "linux", target_os = "macos")))]
pub(super) fn run(_: &Options) -> Result<String, &'static str> {
    Err(
        "offline native route repair requires a stock Linux or macOS build with supported SQLite file locking",
    )
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
mod files;

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub(super) fn run(o: &Options) -> tenka_simulator::repair::Result<String> {
    use files::{State, deadline};
    use tenka_simulator::repair::{self, Result};
    let _ = rustix::process::umask(rustix::fs::Mode::from_raw_mode(0o077));
    let arg = |k: &str| o.get(k).unwrap_or_default();
    let (region, vpc) = (arg("region"), arg("vpc-id"));
    repair::validate(region, vpc)?;
    let until = deadline();
    let working = State::open(arg("state"), until)?;
    if o.command().ends_with(" plan") {
        return Ok(working.read_plan(region, vpc)?.0.json());
    }
    let digest = arg("expect-plan");
    if !repair::valid_digest(digest) {
        return Err("apply requires a lowercase exact plan digest".into());
    }
    let original = State::open(arg("original"), until)?;
    if working.same(&original) {
        return Err("apply requires a distinct working copy; the original is never written".into());
    }
    let (baseline, source) = original.read_plan(region, vpc)?;
    if baseline.status != "ready" || baseline.plan_digest != digest {
        return Err("stale repair plan: the unchanged original does not match".into());
    }
    let (observed, current) = working.read_plan(region, vpc)?;
    if observed.status == "already-repaired" && observed.plan_digest == digest {
        return Ok(observed.json());
    }
    if observed.status != "ready" || current != source || observed.plan_digest != digest {
        return Err(
            "stale repair plan: the stopped working copy does not match the original".into(),
        );
    }
    let guard = |state: &State| -> Result<()> {
        if !state.fingerprint().is_ok_and(|bytes| bytes == source) {
            return Err("repair state changed after plan; no result committed".into());
        }
        Ok(())
    };
    let applied = working
        .database(true, |db| {
            repair::apply(
                db,
                region,
                vpc,
                digest,
                |db| {
                    working.verify(db, true)?;
                    guard(&working)
                },
                |db| {
                    working.verify(db, true)?;
                    guard(&original)
                },
            )
        })
        .map_err(files::diagnostic)?;
    let (confirmed, _) = working.read_plan(region, vpc).map_err(|e| {
        format!("apply committed; exact readback unavailable, re-plan before retrying: {e}")
    })?;
    if confirmed.status != "already-repaired" || confirmed.plan_digest != digest {
        return Err(
            "apply committed; exact readback was not verified, re-plan before retrying".into(),
        );
    }
    Ok(applied.json())
}

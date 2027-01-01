//! Managed Lustre instances, checked as they are about to be stored, so that
//! a creation and an update keep to the same rules.
use super::{list, number, object, objects, range, text};
use crate::PROJECT;
use crate::catalog::{Map, Result, invalid, missing, store};
use regex::Regex;
use rusqlite::Transaction;
use std::sync::LazyLock;
use tenka_sim_rules::gcp::catalog as rules;
use time::{Date, Duration, Month};

/// The label rules of Google Cloud.
/// <https://docs.cloud.google.com/resource-manager/docs/labels-overview>
fn label(key: &str, value: &str) -> bool {
    static KEY: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$").expect("fixed pattern")
    });
    static VALUE: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$").expect("fixed pattern"));
    KEY.is_match(key) && VALUE.is_match(value)
}

fn capacity(previous: Option<&Map>, next: &Map) -> Result<()> {
    let mode = object(next, "dynamicTierOptions").map_or("DISABLED", |o| text(o, "mode"));
    let wanted = number(next, "capacityGib").unwrap_or_default();
    let before = previous.map(|p| number(p, "capacityGib").unwrap_or_default());
    let throughput = number(next, "perUnitStorageThroughput").unwrap_or_default();
    rules::lustre::capacity(mode, throughput, wanted, before).map_err(invalid)?;
    let Some(previous) = previous.filter(|_| before != Some(wanted)) else {
        return Ok(());
    };
    for field in ["maintenancePolicy", "accessRulesOptions"] {
        if previous.get(field) != next.get(field) {
            return Err(invalid(format!(
                "A capacity increase and a change of '{field}' cannot be combined in one request."
            )));
        }
    }
    Ok(())
}

/// The settings for root squash.
/// <https://docs.cloud.google.com/managed-lustre/docs/ip-based-access-control>
fn access(options: &Map) -> Result<()> {
    let mode = text(options, "defaultSquashMode");
    if !matches!(mode, "NO_SQUASH" | "ROOT_SQUASH") {
        return Err(invalid(
            "Field 'accessRulesOptions.defaultSquashMode' must be NO_SQUASH or ROOT_SQUASH.",
        ));
    }
    for field in ["defaultSquashUid", "defaultSquashGid"] {
        let id = number(options, field).unwrap_or_default();
        if id < 0 || id > 0 && mode == "NO_SQUASH" {
            return Err(invalid(format!(
                "Field 'accessRulesOptions.{field}' must not be negative, and must not be set with NO_SQUASH."
            )));
        }
    }
    for (i, rule) in objects(options, "accessRules") {
        let at = format!("accessRulesOptions.accessRules[{i}]");
        let field = format!("{at}.ipAddressRanges");
        let mut ranges = list(rule, "ipAddressRanges")
            .iter()
            .map(|value| range(&field, value.as_str().unwrap_or_default(), true))
            .collect::<Result<Vec<_>>>()?;
        let name = text(rule, "name");
        let named = (1..=16).contains(&name.len())
            && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_');
        if !named || text(rule, "squashMode") != "NO_SQUASH" || ranges.is_empty() {
            return Err(invalid(format!(
                "Field '{at}' needs a name of 1 to 16 letters, digits and underscores, the squashMode NO_SQUASH and at least one of ipAddressRanges."
            )));
        }
        ranges.sort_by(|a, b| a.order(b));
        if let Some(pair) = ranges.windows(2).find(|pair| pair[0].overlaps(pair[1])) {
            return Err(invalid(format!(
                "Field '{field}' has the overlapping ranges {} and {}.",
                pair[0], pair[1]
            )));
        }
    }
    Ok(())
}

fn clock(window: &Map, field: &str) -> bool {
    object(window, field).is_some_and(|at| {
        [
            ("hours", 24),
            ("minutes", 60),
            ("seconds", 60),
            ("nanos", 1_000_000_000),
        ]
        .iter()
        .all(|(part, end)| (0..*end).contains(&number(at, part).unwrap_or_default()))
    })
}

/// A google.type.Date. Without a year it comes back every year.
fn date(window: &Map, field: &str) -> Option<(Date, bool)> {
    let value = object(window, field)?;
    let part = |name| number(value, name).unwrap_or_default();
    let yearly = part("year") == 0;
    // A leap year, so February 29 is a day.
    let year = if yearly { 2000 } else { part("year") };
    let month = Month::try_from(u8::try_from(part("month")).ok()?).ok()?;
    let year = i32::try_from(year)
        .ok()
        .filter(|y| (1..=9999).contains(y))?;
    let day = Date::from_calendar_date(year, month, u8::try_from(part("day")).ok()?).ok()?;
    Some((day, yearly))
}

/// Two weeks at most, and over the turn of the year where it is yearly.
fn exclusion(window: &Map) -> bool {
    let (Some((start, yearly)), Some((mut end, same))) =
        (date(window, "startDate"), date(window, "endDate"))
    else {
        return false;
    };
    if yearly && end < start {
        end += Duration::days(366);
    }
    yearly == same && clock(window, "time") && end >= start && end - start <= Duration::days(14)
}

/// <https://docs.cloud.google.com/managed-lustre/docs/maintenance-policies>
fn maintenance(policy: &Map) -> Result<()> {
    let count = |field| list(policy, field).len();
    if count("weeklyMaintenanceWindows") > 1 || count("maintenanceExclusionWindow") > 1 {
        return Err(invalid(
            "Field 'maintenancePolicy' takes one weekly window and one exclusion window.",
        ));
    }
    for (_, window) in objects(policy, "weeklyMaintenanceWindows") {
        let day = text(window, "dayOfWeek");
        if matches!(day, "" | "DAY_OF_WEEK_UNSPECIFIED") || !clock(window, "startTime") {
            return Err(invalid(
                "Field 'maintenancePolicy.weeklyMaintenanceWindows[0]' needs a dayOfWeek and a startTime from 00:00 to 23:59.",
            ));
        }
    }
    for (_, window) in objects(policy, "maintenanceExclusionWindow") {
        if !exclusion(window) {
            return Err(invalid(
                "Field 'maintenancePolicy.maintenanceExclusionWindow[0]' needs a time, and a startDate and endDate at most two weeks apart, both with a year or both without one.",
            ));
        }
    }
    Ok(())
}

pub(super) fn fit(tx: &Transaction<'_>, previous: Option<&Map>, next: &mut Map) -> Result<()> {
    capacity(previous, next)?;
    if let Some(labels) = object(next, "labels")
        && (labels.len() > 64
            || !labels
                .iter()
                .all(|(key, value)| label(key, value.as_str().unwrap_or_default())))
    {
        return Err(invalid(
            "Field 'labels' takes at most 64 labels. Keys and values have at most 63 lowercase letters, digits, underscores and hyphens, and a key starts with a letter.",
        ));
    }
    if let Some(options) = object(next, "accessRulesOptions") {
        access(options)?;
    }
    let windows = ["weeklyMaintenanceWindows", "maintenanceExclusionWindow"];
    match object(next, "maintenancePolicy") {
        Some(policy) if windows.iter().any(|w| !list(policy, w).is_empty()) => {
            maintenance(policy)?;
        }
        // An empty policy removes the policy.
        _ => {
            next.remove("maintenancePolicy");
        }
    }
    if previous.is_some() {
        // The rest of an instance never changes.
        return Ok(());
    }
    let filesystem = text(next, "filesystem");
    if !(1..=8).contains(&filesystem.len())
        || !filesystem.bytes().all(|b| b.is_ascii_alphanumeric())
    {
        return Err(invalid(
            "Field 'filesystem' must have 1 to 8 letters and digits.",
        ));
    }
    let network = crate::catalog::normalize(text(next, "network"));
    let own = format!("projects/{PROJECT}/global/networks/");
    if !network.strip_prefix(&own).is_some_and(rules::resource_id) {
        return Err(invalid(format!(
            "Field 'network' must be projects/{PROJECT}/global/networks/{{network}}; the simulator has no other project."
        )));
    }
    let found = store::find(tx, "compute", &network)?;
    if !found.is_some_and(|row| row.collection == "networks") {
        return Err(missing(format!(
            "Referenced resource '{network}' in field 'network' was not found."
        )));
    }
    next.insert("network".into(), network.into());
    Ok(())
}

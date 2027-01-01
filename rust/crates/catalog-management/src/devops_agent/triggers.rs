//! Triggers and their schedules. No trigger fires here, so each is paused.
use super::{assets, invalid};
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{Checked, text},
    cron,
    dispatch::Fields,
    lookup::{Lookup, lookup_path},
    raw::Raw,
    references::Result,
    store::Row,
};

const PAUSED: &str = "Inactive";
const MINUTES_PER_DAY: u64 = 24 * 60;
/// The longest period, in minutes: 100 years.
const LONGEST: u64 = 100 * 365 * MINUTES_PER_DAY;

fn fields<'a>(holder: &'a Fields, path: &str) -> Option<&'a Fields> {
    match lookup_path(holder, path)? {
        Raw::Object(fields) => Some(fields),
        _ => None,
    }
}

fn string<'a>(holder: &'a Fields, path: &str) -> &'a str {
    match lookup_path(holder, path) {
        Some(Raw::String(text)) => text,
        _ => "",
    }
}

pub(super) fn paused(input: &mut Fields) -> Checked {
    match input.get("status") {
        Some(status) if *status != Raw::String(PAUSED.into()) => Err(invalid(format!(
            "status must be {PAUSED}: no trigger fires in the simulator, so none can be active."
        ))),
        _ => Ok(()),
    }
}

pub(super) fn check(input: &mut Fields) -> Checked {
    if text(input, "type") != "TIME_BASED" {
        return Err(invalid(
            "type must be TIME_BASED: an event trigger needs a webhook, and the simulator serves none.",
        ));
    }
    let spec = fields(input, "condition.schedule.spec");
    let plain = match lookup_path(input, "condition.schedule.expression") {
        Some(Raw::String(text)) => Some(text.as_str()),
        _ => None,
    };
    let expression = match (plain, spec) {
        (Some(text), None) => text.to_owned(),
        (None, Some(spec)) => derived(spec),
        _ => {
            return Err(invalid(
                "condition.schedule needs exactly one of expression and spec.",
            ));
        }
    };
    scheduled(&expression)?;
    let action = fields(input, "action");
    let task = fields(input, "action.task");
    let agent = string(input, "action.task.agent");
    if action.is_none_or(|action| action.len() != 2)
        || string(input, "action.actionType") != "create:task"
        || task.is_none_or(|task| task.len() != 1)
        || custom_agent(agent).is_none()
    {
        return Err(invalid(
            r#"action must be {"actionType": "create:task", "task": {"agent": "custom:<assetId>"}}."#,
        ));
    }
    paused(input)
}

/// The ID of the custom agent that a task names.
fn custom_agent(agent: &str) -> Option<&str> {
    let id = agent.strip_prefix("custom:")?;
    let letter = |b: u8| b.is_ascii_alphanumeric() || b"_.-".contains(&b);
    ((1..=128).contains(&id.len()) && id.bytes().all(letter)).then_some(id)
}

/// The minutes of a period such as `rate(5 minutes)`, or nothing for a text of
/// another form.
fn period(expression: &str) -> Option<u64> {
    let inner = expression.strip_prefix("rate(")?.strip_suffix(')')?;
    let (value, unit) = inner.split_once(' ')?;
    let minutes = match unit.strip_suffix('s').unwrap_or(unit) {
        "minute" => 1,
        "hour" => 60,
        "day" => MINUTES_PER_DAY,
        _ => return None,
    };
    let digits = (1..=8).contains(&value.len()) && value.bytes().all(|b| b.is_ascii_digit());
    Some(digits.then(|| value.parse::<u64>().ok())?? * minutes)
}

/// Take the two forms of the user guide.
fn scheduled(expression: &str) -> Checked {
    if let Some(minutes) = period(expression) {
        return match (1..=LONGEST).contains(&minutes) {
            true => Ok(()),
            false => Err(invalid(
                "The rate of a schedule must be a period of 1 minute to 100 years.",
            )),
        };
    }
    cron::parse(expression).map(|_| ()).map_err(|reason| {
        invalid(format!(
            "A schedule must have the form rate(value unit) or cron(minutes hours day-of-month month day-of-week year): {reason}."
        ))
    })
}

/// The expression of a structured schedule. The one of a time range is
/// anchored at `startAfter`.
fn derived(spec: &Fields) -> String {
    if let Some(cron) = fields(spec, "cron") {
        return text(cron, "expression").into();
    }
    let start = string(spec, "timeRange.startAfter");
    if start.len() != 5 {
        return String::new();
    }
    let number = |part: Option<&str>| part.and_then(|part| part.parse::<i64>().ok());
    let hour = number(start.get(..2)).unwrap_or_default();
    let minute = number(start.get(3..)).unwrap_or_default();
    let weekly = string(spec, "timeRange.recurrence.weekly.dayOfWeek");
    let monthly = match lookup_path(spec, "timeRange.recurrence.monthly.dayOfMonth") {
        Some(Raw::Number(day)) => day.parse::<f64>().ok(),
        _ => None,
    };
    let (month, week) = match (weekly.get(..3).filter(|_| weekly.len() > 3), monthly) {
        (Some(day), _) => ("?".into(), day),
        (None, Some(day)) => ((day as i64).to_string(), "?"),
        (None, None) => ("*".into(), "?"),
    };
    format!("cron({minute} {hour} {month} * {week} *)")
}

/// Add the expression that a response always has.
pub(super) fn derive(document: &mut Fields) {
    let Some(expression) = fields(document, "condition.schedule.spec").map(derived) else {
        return;
    };
    if let Some(Raw::Object(condition)) = document.get_mut("condition")
        && let Some(Raw::Object(schedule)) = condition.get_mut("schedule")
    {
        schedule.insert("expression".into(), Raw::String(expression));
    }
}

/// Find the custom agent that a new trigger names.
pub(super) fn known(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let agent = custom_agent(string(&row.document, "action.task.agent"))
        .ok_or_else(|| invalid("The action names no custom agent."))?;
    assets::named(tx, &row.region, &row.parent, "custom_agent", agent)
}

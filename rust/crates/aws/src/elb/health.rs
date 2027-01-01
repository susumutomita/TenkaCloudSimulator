//! Due targets are detached snapshots. The caller releases the database
//! before running each guest and records its result only after it returns.
use super::{Health, Result, TargetGroup, arn_region, encode, form, internal};
use rusqlite::{Connection, OptionalExtension, params};
use serde::Serialize;
use std::collections::BTreeMap;

#[cfg(test)]
mod tests;

#[derive(Debug)]
pub(crate) struct Check {
    pub region: String,
    pub group: String,
    pub function: String,
    pub health: Health,
    epoch: i64,
}

impl Check {
    /// Lambda's single-value ELB event, without any original request headers.
    pub(crate) fn event(&self) -> Vec<u8> {
        #[derive(Serialize)]
        #[serde(rename_all = "camelCase")]
        struct Event<'a> {
            request_context: serde_json::Value,
            http_method: &'a str,
            path: &'a str,
            query_string_parameters: BTreeMap<&'a str, &'a str>,
            headers: BTreeMap<&'a str, &'a str>,
            body: &'a str,
            is_base64_encoded: bool,
        }
        encode(&Event {
            request_context: serde_json::json!({"elb":{"targetGroupArn":self.group}}),
            http_method: "GET",
            path: &self.health.path,
            query_string_parameters: BTreeMap::new(),
            headers: BTreeMap::from([("user-agent", "ELB-HealthChecker/2.0")]),
            body: "",
            is_base64_encoded: false,
        })
        .into_bytes()
    }
}

pub(crate) enum Outcome {
    Status(u16),
    Timeout,
    Internal,
    Failed,
}

impl Outcome {
    fn failure(self, matcher: &str) -> Option<(&'static str, String)> {
        match self {
            Self::Status(code) => {
                let matched = form::matcher(matcher).is_ok_and(|ranges| {
                    ranges
                        .iter()
                        .any(|&(low, high)| (low..=high).contains(&i64::from(code)))
                });
                if matched {
                    return None;
                }
                Some((
                    "Target.ResponseCodeMismatch",
                    format!("Health checks failed with these codes: [{code}]"),
                ))
            }
            Self::Timeout => Some(("Target.Timeout", "Request timed out".into())),
            Self::Internal => Some((
                "Elb.InternalError",
                "Health checks failed due to an internal error".into(),
            )),
            Self::Failed => Some(("Target.FailedHealthChecks", "Health checks failed".into())),
        }
    }
}

pub(crate) fn due_checks(db: &Connection, now_seconds: i64, limit: i64) -> Result<Vec<Check>> {
    let mut stmt = db.prepare(
        "SELECT t.target_group,t.function_arn,t.epoch,g.document
         FROM aws_elb_targets t JOIN aws_elb_target_groups g ON g.arn=t.target_group
         WHERE g.checks=1 AND t.epoch=g.epoch AND t.due<=? AND t.function_arn NOT GLOB 'i-*'
         AND EXISTS(SELECT 1 FROM aws_elb_listeners l WHERE l.target_group=t.target_group)
         ORDER BY t.due,t.target_group LIMIT ?",
    )?;
    let mut rows = stmt.query([now_seconds, limit])?;
    let mut checks = Vec::new();
    while let Some(row) = rows.next()? {
        let group: String = row.get(0)?;
        let tg: TargetGroup =
            serde_json::from_str(&row.get::<_, String>(3)?).map_err(|_| internal())?;
        checks.push(Check {
            region: arn_region(&group, "target group")
                .ok_or_else(internal)?
                .into(),
            group,
            function: row.get(1)?,
            epoch: row.get(2)?,
            health: tg.health,
        });
    }
    Ok(checks)
}

struct State {
    name: String,
    reason: String,
    description: String,
    successes: i64,
    failures: i64,
}

impl State {
    fn apply(&mut self, health: &Health, outcome: Outcome) {
        // Below the threshold retain the previous state and explanation.
        if let Some((reason, description)) = outcome.failure(&health.matcher) {
            self.successes = 0;
            self.failures = self.failures.wrapping_add(1);
            if self.name == "unhealthy" || self.failures >= health.unhealthy {
                self.name = "unhealthy".into();
                self.reason = reason.into();
                self.description = description;
            }
        } else {
            self.successes = self.successes.wrapping_add(1);
            self.failures = 0;
            // The first passed check is sufficient on a new registration.
            if self.name != "unhealthy" || self.successes >= health.healthy {
                self.name = "healthy".into();
                self.reason.clear();
                self.description.clear();
            }
        }
    }
}

/// False means the registration or the group changed while the check ran.
/// The next interval starts when this particular invocation began.
pub(crate) fn record_check(
    db: &mut Connection,
    check: &Check,
    started_seconds: i64,
    outcome: Outcome,
) -> Result<bool> {
    let tx = db.transaction()?;
    let current = tx.query_row(
        "SELECT t.state,t.reason,t.description,t.successes,t.failures
         FROM aws_elb_targets t JOIN aws_elb_target_groups g ON g.arn=t.target_group
         WHERE t.target_group=?1 AND t.function_arn=?2 AND t.epoch=?3 AND g.epoch=?3 AND g.checks=1",
        params![check.group,check.function,check.epoch],
        |row| Ok(State {
            name: row.get(0)?,
            reason: row.get(1)?,
            description: row.get(2)?,
            successes: row.get(3)?,
            failures: row.get(4)?,
        }),
    ).optional()?;
    let Some(mut state) = current else {
        return Ok(false);
    };
    state.apply(&check.health, outcome);
    let due = started_seconds
        .checked_add(check.health.interval)
        .ok_or_else(internal)?;
    tx.execute(
        "UPDATE aws_elb_targets SET state=?,reason=?,description=?,successes=?,failures=?,due=?
         WHERE target_group=?",
        params![
            state.name,
            state.reason,
            state.description,
            state.successes,
            state.failures,
            due,
            check.group
        ],
    )?;
    tx.commit()?;
    Ok(true)
}

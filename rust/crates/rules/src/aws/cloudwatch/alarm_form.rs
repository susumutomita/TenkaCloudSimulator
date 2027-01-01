//! CloudWatch metric alarm inputs and saved configuration invariants.
use super::{
    AlarmConfig, AlarmDescribe, MetricAlarm,
    form::{Form, Result, decimal, invalid, metric_name, printable, statistic, timestamp, unit},
};
use alloc::{
    collections::BTreeMap,
    format,
    string::{String, ToString},
    vec::Vec,
};

pub fn alarm_arn(region: &str, name: &str) -> String {
    format!("arn:aws:cloudwatch:{region}:000000000000:alarm:{name}")
}

fn response_plan(s: &str) -> bool {
    s.strip_prefix("arn:aws:ssm-incidents::000000000000:response-plan/")
        .is_some_and(|id| {
            (1..=200).contains(&id.len())
                && id
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
        })
}

pub fn valid_state(state: &str) -> bool {
    matches!(state, "OK" | "ALARM" | "INSUFFICIENT_DATA")
}

impl Form {
    fn alarm_name(&mut self, key: &str) -> Result<String> {
        let name = self.required(key)?;
        if !printable(&name, 255) {
            return Err(invalid(
                "Use a nonempty printable alarm name of at most 255 bytes.",
            ));
        }
        Ok(name)
    }

    pub fn delete_alarm(mut self) -> Result<String> {
        let name = self.alarm_name("AlarmNames.member.1")?;
        if !self.0.is_empty() {
            return Err(invalid(
                "Delete exactly one named alarm; unsupported fields are refused.",
            ));
        }
        Ok(name)
    }

    fn empty_list(&mut self, key: &str) -> Result<bool> {
        match self.0.remove(key) {
            None => Ok(false),
            Some(literal) if literal.is_empty() => Ok(true),
            _ => Err(invalid(format!(
                "{key} uses numbered members or an empty list."
            ))),
        }
    }

    pub fn alarm_config(mut self) -> Result<AlarmConfig> {
        let alarm_name = self.alarm_name("AlarmName")?;
        let alarm_description = self.0.remove("AlarmDescription").unwrap_or_default();
        if alarm_description.len() > 1024
            || alarm_description.chars().any(|c| {
                matches!(c, '\u{fffe}' | '\u{ffff}') || c.is_control() && !matches!(c, '\n' | '\t')
            })
        {
            return Err(invalid("Invalid alarm description."));
        }
        let actions_enabled = match self.0.remove("ActionsEnabled").as_deref() {
            None | Some("true") => true,
            Some("false") => false,
            _ => return Err(invalid("ActionsEnabled must be true or false.")),
        };
        for key in ["AlarmActions", "OKActions", "InsufficientDataActions"] {
            self.empty_list(key)?;
        }
        let mut alarm_actions = Vec::new();
        for i in 1.. {
            let Some(action) = self.0.remove(&format!("AlarmActions.member.{i}")) else {
                break;
            };
            if i > 5 || !response_plan(&action) || alarm_actions.contains(&action) {
                return Err(invalid(
                    "AlarmActions takes up to 5 different response plans of AWS Systems Manager Incident Manager; other alarm actions are unsupported.",
                ));
            }
            alarm_actions.push(action);
        }
        let namespace = self.namespace()?;
        let name = self.0.remove("MetricName").unwrap_or_default();
        if !metric_name(&name) {
            return Err(invalid("Supply a supported metric name."));
        }
        let (dimensions_json, dimensions) = self.dimensions("Dimensions")?;
        let u = self.0.remove("Unit").unwrap_or_default();
        if !unit(&u) {
            return Err(invalid("An explicit supported Unit is required."));
        }
        let stat = self.0.remove("Statistic").unwrap_or_default();
        if !statistic(&stat) {
            return Err(invalid("Use a supported basic Statistic."));
        }
        if self.0.remove("Period").as_deref() != Some("60")
            || self.0.remove("EvaluationPeriods").as_deref() != Some("1")
            || self.0.remove("DatapointsToAlarm").is_some_and(|s| s != "1")
        {
            return Err(invalid(
                "Only Period=60 and one evaluation/datapoint are supported.",
            ));
        }
        let threshold = self
            .0
            .remove("Threshold")
            .as_deref()
            .and_then(decimal)
            .ok_or_else(|| invalid("Supply a finite bounded threshold."))?;
        let comparison_operator = self.0.remove("ComparisonOperator").unwrap_or_default();
        if !matches!(
            comparison_operator.as_str(),
            "GreaterThanThreshold"
                | "GreaterThanOrEqualToThreshold"
                | "LessThanThreshold"
                | "LessThanOrEqualToThreshold"
        ) {
            return Err(invalid("Unsupported comparison operator."));
        }
        if self
            .0
            .remove("TreatMissingData")
            .is_some_and(|s| s != "missing")
        {
            return Err(invalid("Only TreatMissingData=missing is supported."));
        }
        if !self.0.is_empty() {
            return Err(invalid("Unknown or unsupported alarm field."));
        }
        Ok(AlarmConfig {
            alarm_name,
            alarm_description,
            actions_enabled,
            alarm_actions,
            metric_name: name,
            namespace,
            statistic: stat,
            dimensions,
            period: 60,
            unit: u,
            evaluation_periods: 1,
            datapoints_to_alarm: 1,
            threshold,
            comparison_operator,
            treat_missing_data: "missing".into(),
            dimensions_json,
        })
    }

    pub fn alarm_describe(mut self) -> Result<AlarmDescribe> {
        let name = if !self.empty_list("AlarmNames")? && self.0.contains_key("AlarmNames.member.1")
        {
            self.alarm_name("AlarmNames.member.1")?
        } else {
            String::new()
        };
        let prefix = self.0.remove("AlarmNamePrefix").unwrap_or_default();
        if !prefix.is_empty() && !printable(&prefix, 255) {
            return Err(invalid("Invalid alarm prefix."));
        }
        if !name.is_empty() && !prefix.is_empty() {
            return Err(invalid("Do not combine an exact name and prefix."));
        }
        let state = self.0.remove("StateValue").unwrap_or_default();
        if !state.is_empty() && !valid_state(&state) {
            return Err(invalid("Invalid alarm state filter."));
        }
        if !self.empty_list("AlarmTypes")?
            && self
                .0
                .remove("AlarmTypes.member.1")
                .is_some_and(|s| s != "MetricAlarm")
        {
            return Err(invalid("Only metric alarms are supported."));
        }
        let limit = match self.0.remove("MaxRecords") {
            Some(s) => s
                .parse()
                .ok()
                .filter(|n| (1..=100).contains(n))
                .ok_or_else(|| invalid("MaxRecords must be 1 through 100."))?,
            None => 100,
        };
        let token = self.0.remove("NextToken").unwrap_or_default();
        if token.len() > 2048 {
            return Err(invalid("Invalid alarm continuation."));
        }
        if !self.0.is_empty() {
            return Err(invalid("Unknown or unsupported alarm query field."));
        }
        Ok(AlarmDescribe {
            name,
            prefix,
            state,
            limit,
            token,
        })
    }
}

/// Re-admit stored configuration without correcting dimensions, action order
/// or defaults. The storage adapter separately checks the reason data document.
pub fn valid_saved_alarm(a: &MetricAlarm) -> bool {
    if !valid_state(&a.state_value)
        || a.state_reason.is_empty()
        || [
            &a.alarm_configuration_updated_timestamp,
            &a.state_updated_timestamp,
            &a.state_transitioned_timestamp,
        ]
        .iter()
        .any(|t| timestamp(t).is_none())
    {
        return false;
    }
    let mut f = BTreeMap::from([
        ("AlarmName".into(), a.alarm_name.clone()),
        ("AlarmDescription".into(), a.alarm_description.clone()),
        ("ActionsEnabled".into(), a.actions_enabled.to_string()),
        ("Namespace".into(), a.namespace.clone()),
        ("MetricName".into(), a.metric_name.clone()),
        ("Unit".into(), a.unit.clone()),
        ("Statistic".into(), a.statistic.clone()),
        ("Period".into(), a.period.to_string()),
        ("EvaluationPeriods".into(), a.evaluation_periods.to_string()),
        (
            "DatapointsToAlarm".into(),
            a.datapoints_to_alarm.to_string(),
        ),
        ("Threshold".into(), a.threshold.to_string()),
        ("ComparisonOperator".into(), a.comparison_operator.clone()),
        ("TreatMissingData".into(), a.treat_missing_data.clone()),
    ]);
    for (i, d) in a.dimensions.iter().enumerate() {
        let p = format!("Dimensions.member.{}.", i + 1);
        f.insert(format!("{p}Name"), d.name.clone());
        f.insert(format!("{p}Value"), d.value.clone());
    }
    for (i, action) in a.alarm_actions.iter().enumerate() {
        f.insert(format!("AlarmActions.member.{}", i + 1), action.clone());
    }
    Form(f).alarm_config().is_ok_and(|c| c == a.config)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn alarm_admission_and_readback() {
        let mut f: BTreeMap<String, String> = [
            ("AlarmName", "test"),
            ("Namespace", "Factory"),
            ("MetricName", "Temperature"),
            ("Unit", "None"),
            ("Statistic", "Maximum"),
            ("Period", "60"),
            ("EvaluationPeriods", "1"),
            ("Threshold", "-1.2e-2"),
            ("ComparisonOperator", "GreaterThanThreshold"),
            (
                "AlarmActions.member.1",
                "arn:aws:ssm-incidents::000000000000:response-plan/Test_2",
            ),
        ]
        .into_iter()
        .map(|(k, v)| (k.into(), v.into()))
        .collect();
        let config = Form(f.clone()).alarm_config().unwrap();
        assert!(config.actions_enabled);
        assert_eq!(config.treat_missing_data, "missing");
        f.insert(
            "AlarmActions.member.2".into(),
            config.alarm_actions[0].clone(),
        );
        assert!(Form(f).alarm_config().is_err());
        let stamp = "2020-01-01T00:00:00Z";
        let mut a = MetricAlarm {
            config,
            state_value: "INSUFFICIENT_DATA".into(),
            state_reason: "created".into(),
            alarm_configuration_updated_timestamp: stamp.into(),
            state_updated_timestamp: stamp.into(),
            state_transitioned_timestamp: stamp.into(),
            ..Default::default()
        };
        assert!(valid_saved_alarm(&a));
        a.config.dimensions_json.clear();
        assert!(!valid_saved_alarm(&a));
    }

    #[test]
    fn alarm_filters_and_single_delete() {
        let mut f = BTreeMap::from([("AlarmNames.member.1".into(), "first".into())]);
        assert_eq!(Form(f.clone()).delete_alarm().unwrap(), "first");
        assert_eq!(Form(f.clone()).alarm_describe().unwrap().limit, 100);
        f.insert("AlarmNames.member.2".into(), "second".into());
        assert!(Form(f.clone()).delete_alarm().is_err());
        assert!(Form(f).alarm_describe().is_err());
    }
}

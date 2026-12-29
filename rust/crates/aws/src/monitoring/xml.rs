use super::*;
use crate::roles::xml::escape;
use store::float;
use tenka_sim_rules::monitoring::{Datapoint, MetricAlarm};
const NS: &str = "http://monitoring.amazonaws.com/doc/2010-08-01/";
pub(super) fn error(kind: &str, code: &str, message: &str) -> String {
    format!(
        "<ErrorResponse xmlns=\"{NS}\"><Error><Type>{kind}</Type><Code>{code}</Code><Message>{}</Message></Error><RequestId>local-cloudwatch</RequestId></ErrorResponse>",
        escape(message)
    )
}
pub(super) fn success(action: &str, out: &str) -> String {
    format!(
        "<{action}Response xmlns=\"{NS}\">{out}<ResponseMetadata><RequestId>local-cloudwatch</RequestId></ResponseMetadata></{action}Response>"
    )
}
fn field(out: &mut String, k: &str, v: &str) {
    out.push_str(&format!("<{k}>{}</{k}>", escape(v)));
}
pub(super) fn points(name: &str, points: Vec<Datapoint>) -> String {
    let mut out = format!(
        "<GetMetricStatisticsResult><Label>{}</Label><Datapoints>",
        escape(name)
    );
    for p in points {
        out.push_str("<member>");
        field(&mut out, "Timestamp", &p.timestamp);
        for (k, v) in [
            ("SampleCount", p.sample_count),
            ("Average", p.average),
            ("Sum", p.sum),
            ("Minimum", p.minimum),
            ("Maximum", p.maximum),
        ] {
            if let Some(v) = v {
                field(&mut out, k, &float(v))
            }
        }
        field(&mut out, "Unit", &p.unit);
        out.push_str("</member>");
    }
    out.push_str("</Datapoints></GetMetricStatisticsResult>");
    out
}
pub(super) fn alarms(alarms: Vec<MetricAlarm>, next: &str) -> String {
    let mut out = format!("<DescribeAlarmsResult xmlns=\"{NS}\"><MetricAlarms>");
    for a in alarms {
        out.push_str("<member>");
        field(&mut out, "AlarmName", &a.alarm_name);
        field(&mut out, "AlarmDescription", &a.alarm_description);
        field(&mut out, "ActionsEnabled", &a.actions_enabled.to_string());
        out.push_str("<AlarmActions>");
        for action in &a.alarm_actions {
            field(&mut out, "member", action)
        }
        out.push_str("</AlarmActions>");
        field(&mut out, "MetricName", &a.metric_name);
        field(&mut out, "Namespace", &a.namespace);
        field(&mut out, "Statistic", &a.statistic);
        out.push_str("<Dimensions>");
        for dim in &a.dimensions {
            out.push_str("<member>");
            field(&mut out, "Name", &dim.name);
            field(&mut out, "Value", &dim.value);
            out.push_str("</member>");
        }
        out.push_str("</Dimensions>");
        field(&mut out, "Period", &a.period.to_string());
        field(&mut out, "Unit", &a.unit);
        field(
            &mut out,
            "EvaluationPeriods",
            &a.evaluation_periods.to_string(),
        );
        field(
            &mut out,
            "DatapointsToAlarm",
            &a.datapoints_to_alarm.to_string(),
        );
        field(&mut out, "Threshold", &float(a.threshold));
        field(&mut out, "ComparisonOperator", &a.comparison_operator);
        field(&mut out, "TreatMissingData", &a.treat_missing_data);
        field(&mut out, "AlarmArn", &a.alarm_arn);
        field(
            &mut out,
            "AlarmConfigurationUpdatedTimestamp",
            &a.alarm_configuration_updated_timestamp,
        );
        field(&mut out, "StateValue", &a.state_value);
        field(&mut out, "StateReason", &a.state_reason);
        field(&mut out, "StateReasonData", &a.state_reason_data);
        field(
            &mut out,
            "StateUpdatedTimestamp",
            &a.state_updated_timestamp,
        );
        field(
            &mut out,
            "StateTransitionedTimestamp",
            &a.state_transitioned_timestamp,
        );
        out.push_str("</member>");
    }
    out.push_str("</MetricAlarms>");
    if !next.is_empty() {
        field(&mut out, "NextToken", next)
    }
    out.push_str("</DescribeAlarmsResult>");
    out
}

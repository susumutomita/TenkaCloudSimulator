//! Regional CloudWatch sample aggregation and completed-minute alarms.
//! https://docs.aws.amazon.com/AmazonCloudWatch/latest/APIReference/API_GetMetricStatistics.html
pub mod alarm_form;
pub mod form;
use alloc::{collections::BTreeSet, string::String, vec::Vec};
use serde::{Deserialize, Deserializer, Serialize, Serializer};

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Sample {
    pub name: String,
    pub dimensions: String,
    pub unit: String,
    pub at: i64,
    pub value: f64,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Query {
    pub name: String,
    pub dimensions: String,
    pub unit: String,
    pub start: i128,
    pub end: i128,
    pub period: i64,
    pub stats: BTreeSet<String>,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Datapoint {
    pub timestamp: String,
    pub sample_count: Option<f64>,
    pub average: Option<f64>,
    pub sum: Option<f64>,
    pub minimum: Option<f64>,
    pub maximum: Option<f64>,
    pub unit: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct AlarmDimension {
    pub name: String,
    pub value: String,
}

// Go leaves an empty slice nil. It serializes to null for Dimensions but is
// omitted altogether for AlarmActions, including in legacy documents.
fn emit_dimensions<S: Serializer>(dims: &[AlarmDimension], s: S) -> Result<S::Ok, S::Error> {
    (!dims.is_empty()).then_some(dims).serialize(s)
}
fn read_dimensions<'de, D: Deserializer<'de>>(d: D) -> Result<Vec<AlarmDimension>, D::Error> {
    Ok(Option::<Vec<AlarmDimension>>::deserialize(d)?.unwrap_or_default())
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct AlarmConfig {
    pub alarm_name: String,
    pub alarm_description: String,
    pub actions_enabled: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub alarm_actions: Vec<String>,
    pub metric_name: String,
    pub namespace: String,
    pub statistic: String,
    #[serde(
        serialize_with = "emit_dimensions",
        deserialize_with = "read_dimensions"
    )]
    pub dimensions: Vec<AlarmDimension>,
    pub period: i64,
    pub unit: String,
    pub evaluation_periods: i64,
    pub datapoints_to_alarm: i64,
    pub threshold: f64,
    pub comparison_operator: String,
    pub treat_missing_data: String,
    #[serde(rename = "DimensionsJSON")]
    pub dimensions_json: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct MetricAlarm {
    #[serde(flatten)]
    pub config: AlarmConfig,
    pub alarm_arn: String,
    pub alarm_configuration_updated_timestamp: String,
    pub state_value: String,
    pub state_reason: String,
    pub state_reason_data: String,
    pub state_updated_timestamp: String,
    pub state_transitioned_timestamp: String,
    pub generation: String,
}
impl core::ops::Deref for MetricAlarm {
    type Target = AlarmConfig;
    fn deref(&self) -> &Self::Target {
        &self.config
    }
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct AlarmDescribe {
    pub name: String,
    pub prefix: String,
    pub state: String,
    pub token: String,
    pub limit: usize,
}
#[derive(Clone, Debug, Default, PartialEq)]
pub struct AlarmObservation {
    pub namespace: String,
    pub metric_name: String,
    pub unit: String,
    pub statistic: String,
    pub start: i64,
    pub end: i64,
    pub sample_count: i64,
    pub value: Option<f64>,
    pub comparison_operator: String,
    pub state: String,
    pub threshold: f64,
}

#[derive(Default)]
pub struct Aggregate {
    min: f64,
    max: f64,
    sum: f64,
    correction: f64,
    count: i64,
}
impl Aggregate {
    pub fn add(&mut self, v: f64) {
        if self.count == 0 {
            self.min = v;
            self.max = v;
        } else {
            self.min = self.min.min(v);
            self.max = self.max.max(v);
        }
        // Neumaier compensation preserves a small sample between two large
        // values that cancel, in chronological sample order.
        let total = self.sum + v;
        self.correction += if self.sum.abs() >= v.abs() {
            (self.sum - total) + v
        } else {
            (v - total) + self.sum
        };
        self.sum = total;
        self.count += 1;
    }
    pub fn statistic(&self, key: &str) -> Option<f64> {
        if self.count == 0 {
            return None;
        }
        let sum = self.sum + self.correction;
        Some(match key {
            "SampleCount" => self.count as f64,
            "Sum" => sum,
            "Average" => sum / self.count as f64,
            "Minimum" => self.min,
            "Maximum" => self.max,
            _ => return None,
        })
    }
    pub fn point(&self, timestamp: String, unit: String, stats: &BTreeSet<String>) -> Datapoint {
        let read = |key: &str| stats.get(key).and_then(|name| self.statistic(name));
        Datapoint {
            timestamp,
            unit,
            sample_count: read("SampleCount"),
            average: read("Average"),
            sum: read("Sum"),
            minimum: read("Minimum"),
            maximum: read("Maximum"),
        }
    }
    pub fn observation(&self, c: &AlarmConfig, start: i64, end: i64) -> Option<AlarmObservation> {
        let value = self.statistic(&c.statistic);
        let state = if self.count == 0 {
            "INSUFFICIENT_DATA"
        } else {
            let v = value?;
            let breach = match c.comparison_operator.as_str() {
                "GreaterThanThreshold" => v > c.threshold,
                "GreaterThanOrEqualToThreshold" => v >= c.threshold,
                "LessThanThreshold" => v < c.threshold,
                "LessThanOrEqualToThreshold" => v <= c.threshold,
                _ => return None,
            };
            if breach { "ALARM" } else { "OK" }
        };
        Some(AlarmObservation {
            namespace: c.namespace.clone(),
            metric_name: c.metric_name.clone(),
            unit: c.unit.clone(),
            statistic: c.statistic.clone(),
            start,
            end,
            sample_count: self.count,
            value,
            comparison_operator: c.comparison_operator.clone(),
            state: state.into(),
            threshold: c.threshold,
        })
    }
}

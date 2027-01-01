//! What a campaign collects from decoded samples of a vehicle. The Edge Agent
//! of a vehicle does this in AWS.
use super::{Fields, Raw, condition::Condition, condition::Kind, condition::truth, items, text};
use std::collections::BTreeMap;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// A checked sample. The kind is the column type that the documented schemas
/// of the destinations give to the data type of the signal.
#[derive(Clone, Debug, PartialEq)]
pub(super) struct Reading {
    pub signal: String,
    pub kind: &'static str,
    pub text: String,
    /// Milliseconds since the epoch.
    pub at: i64,
    /// The value in a condition.
    pub number: f64,
}

enum Measure {
    Whole(i64, i64),
    Real,
    Truth,
    Words,
}

/// Arrays, timestamps and structures have no documented scalar column.
fn measure(data_type: &str) -> Option<Measure> {
    Some(match data_type {
        "INT8" => Measure::Whole(i8::MIN.into(), i8::MAX.into()),
        "UINT8" => Measure::Whole(0, u8::MAX.into()),
        "INT16" => Measure::Whole(i16::MIN.into(), i16::MAX.into()),
        "UINT16" => Measure::Whole(0, u16::MAX.into()),
        "INT32" => Measure::Whole(i32::MIN.into(), i32::MAX.into()),
        "UINT32" => Measure::Whole(0, u32::MAX.into()),
        "INT64" => Measure::Whole(i64::MIN, i64::MAX),
        "UINT64" => Measure::Whole(0, i64::MAX),
        "FLOAT" | "DOUBLE" => Measure::Real,
        "BOOLEAN" => Measure::Truth,
        "STRING" => Measure::Words,
        _ => return None,
    })
}

pub(super) fn kind(data_type: &str) -> Option<Kind> {
    match measure(data_type)? {
        Measure::Whole(..) | Measure::Real => Some(Kind::Number),
        Measure::Truth => Some(Kind::Boolean),
        Measure::Words => None,
    }
}

/// A sample as a reading. None when its value is not one of the data type.
pub(super) fn reading(signal: &str, at: i64, data_type: &str, value: &Raw) -> Option<Reading> {
    let (kind, text, number) = match (measure(data_type)?, value) {
        (Measure::Whole(min, max), Raw::Number(text)) => {
            let number = text.parse::<i64>().ok()?;
            if !(min..=max).contains(&number) {
                return None;
            }
            ("BIGINT", text.clone(), number as f64)
        }
        (Measure::Real, Raw::Number(text)) => {
            let number = text.parse::<f64>().ok().filter(|n| n.is_finite())?;
            ("DOUBLE", text.clone(), number)
        }
        (Measure::Truth, Raw::Bool(value)) => ("BOOLEAN", value.to_string(), truth(*value)),
        (Measure::Words, Raw::String(text)) if !text.is_empty() => ("VARCHAR", text.clone(), 0.),
        _ => return None,
    };
    Some(Reading {
        signal: signal.into(),
        kind,
        text,
        at,
        number,
    })
}

enum Trigger {
    /// The period, and the last one that started an event.
    Time { period: i64, last: i64 },
    Condition {
        condition: Condition,
        rising: bool,
        interval: i64,
        after: i64,
        met: bool,
        last: Option<i64>,
    },
}

struct Rule {
    name: String,
    samples: i64,
    spacing: i64,
}

/// The collection settings of a stored campaign.
pub(super) struct Campaign {
    start: i64,
    expiry: i64,
    rules: Vec<Rule>,
    trigger: Trigger,
}

pub(super) enum Unusable {
    Corrupt,
    /// The simulator does not evaluate the condition.
    Condition,
}

fn whole(fields: &Fields, member: &str) -> i64 {
    match fields.get(member) {
        Some(Raw::Number(number)) => number.parse::<f64>().unwrap_or_default() as i64,
        _ => 0,
    }
}

/// A `*` stands for any text within a name.
fn matches(pattern: &str, name: &str) -> bool {
    let mut parts = pattern.split('*');
    let first = parts.next().unwrap_or_default();
    let Some(mut rest) = name.strip_prefix(first) else {
        return false;
    };
    let Some(last) = parts.next_back() else {
        return rest.is_empty();
    };
    for part in parts {
        let Some(at) = rest.find(part) else {
            return false;
        };
        rest = &rest[at + part.len()..];
    }
    rest.ends_with(last)
}

impl Campaign {
    pub(super) fn read(
        document: &Fields,
        kinds: impl Fn(&str) -> Option<Kind>,
    ) -> Result<Self, Unusable> {
        let time = |member: &str| {
            let time = OffsetDateTime::parse(text(document, member), &Rfc3339);
            let time = time.map_err(|_| Unusable::Corrupt)?.unix_timestamp_nanos();
            i64::try_from(time.div_euclid(1_000_000)).map_err(|_| Unusable::Corrupt)
        };
        let (start, expiry) = (time("startTime")?, time("expiryTime")?);
        let mut rules = Vec::new();
        for signal in items(document, "signalsToCollect") {
            if let Raw::Object(signal) = signal {
                rules.push(Rule {
                    name: text(signal, "name").into(),
                    samples: whole(signal, "maxSampleCount"),
                    spacing: whole(signal, "minimumSamplingIntervalMs"),
                });
            }
        }
        // The entry of a signal itself applies before a wildcard.
        rules.sort_by_key(|rule| rule.name.matches('*').count());
        let none = Fields::new();
        let object = |fields: &'_ Fields, member: &str| match fields.get(member) {
            Some(Raw::Object(fields)) => Some(fields.clone()),
            _ => None,
        };
        let scheme = object(document, "collectionScheme").unwrap_or_default();
        let trigger = if let Some(timed) = object(&scheme, "timeBasedCollectionScheme") {
            let period = whole(&timed, "periodMs");
            if period < 1 {
                return Err(Unusable::Corrupt);
            }
            Trigger::Time { period, last: -1 }
        } else {
            let event = object(&scheme, "conditionBasedCollectionScheme").unwrap_or(none);
            Trigger::Condition {
                condition: Condition::compile(text(&event, "expression"), kinds)
                    .ok_or(Unusable::Condition)?,
                rising: text(&event, "triggerMode") == "RISING_EDGE",
                interval: whole(&event, "minimumTriggerIntervalMs"),
                after: whole(document, "postTriggerCollectionDuration"),
                met: false,
                last: None,
            }
        };
        Ok(Self {
            start,
            expiry,
            rules,
            trigger,
        })
    }

    fn rule(&self, signal: &str) -> Option<&Rule> {
        self.rules.iter().find(|rule| matches(&rule.name, signal))
    }

    /// Whether this time, with the latest value of every signal, starts an
    /// event, and then the last time at which that event collects.
    fn starts(&mut self, at: i64, latest: &BTreeMap<&str, f64>) -> Option<i64> {
        match &mut self.trigger {
            Trigger::Time { period, last } => {
                let current = (at - self.start) / *period;
                let started = current != *last;
                *last = current;
                started.then(|| self.start + (current + 1) * *period - 1)
            }
            Trigger::Condition {
                condition,
                rising,
                interval,
                after,
                met,
                last,
            } => {
                let before = std::mem::replace(met, condition.met(latest));
                if !*met || (*rising && before) || last.is_some_and(|last| at - last < *interval) {
                    return None;
                }
                *last = Some(at);
                Some(at + *after)
            }
        }
    }

    /// The readings of each event, from readings in the order of their time.
    /// A reading belongs to the newest event that still collects at its time,
    /// so it is collected at most once.
    pub(super) fn collect(mut self, readings: &[Reading]) -> Vec<Vec<Reading>> {
        let mut events: Vec<Vec<Reading>> = Vec::new();
        let mut until = 0;
        let mut latest = BTreeMap::new();
        let mut taken = BTreeMap::new();
        for batch in readings.chunk_by(|a, b| a.at == b.at) {
            let at = batch[0].at;
            if at < self.start || at >= self.expiry {
                continue;
            }
            for reading in batch {
                latest.insert(reading.signal.as_str(), reading.number);
            }
            if let Some(end) = self.starts(at, &latest) {
                events.push(Vec::new());
                until = end;
            }
            let Some(event) = events.last_mut().filter(|_| at <= until) else {
                continue;
            };
            for reading in batch {
                let Some(rule) = self.rule(&reading.signal) else {
                    continue;
                };
                let before = taken.get(reading.signal.as_str());
                if before.is_none_or(|before| at - before >= rule.spacing) {
                    taken.insert(reading.signal.as_str(), at);
                    event.push(reading.clone());
                }
            }
        }
        for event in &mut events {
            // The newest samples of a signal stay.
            let mut counts = BTreeMap::<String, i64>::new();
            event.reverse();
            event.retain(|reading| {
                let samples = self.rule(&reading.signal).map_or(0, |rule| rule.samples);
                let count = counts.entry(reading.signal.clone()).or_default();
                *count += 1;
                samples <= 0 || *count <= samples
            });
            event.reverse();
        }
        events.retain(|event| !event.is_empty());
        events
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn campaign(document: &str) -> Campaign {
        let document = tenka_sim_aws_catalog::raw::json_object(document.as_bytes()).unwrap();
        let kinds = |name: &str| (name == "V.Speed").then_some(Kind::Number);
        let Ok(campaign) = Campaign::read(&document, kinds) else {
            panic!("unusable campaign");
        };
        campaign
    }
    fn speeds(points: &[(i64, &str)]) -> Vec<Reading> {
        let read = |(at, value): &(i64, &str)| {
            reading("V.Speed", *at, "DOUBLE", &Raw::Number((*value).into())).unwrap()
        };
        points.iter().map(read).collect()
    }
    fn times(events: Vec<Vec<Reading>>) -> Vec<Vec<i64>> {
        let times = |event: Vec<Reading>| event.iter().map(|reading| reading.at).collect();
        events.into_iter().map(times).collect()
    }

    #[test]
    fn periods_start_events_and_keep_the_newest_samples() {
        let timed = campaign(
            r#"{"startTime":"1970-01-01T00:00:00Z","expiryTime":"1970-01-01T00:00:30Z",
               "collectionScheme":{"timeBasedCollectionScheme":{"periodMs":10000}},
               "signalsToCollect":[{"name":"V.*","maxSampleCount":1},{"name":"V.Speed","maxSampleCount":2,"minimumSamplingIntervalMs":500}]}"#,
        );
        let points = [
            (0, "1"),
            (400, "2"),
            (900, "3"),
            (9999, "4"),
            (10500, "5"),
            (30000, "6"),
        ];
        assert_eq!(
            times(timed.collect(&speeds(&points))),
            [vec![900, 9999], vec![10500]]
        );
    }

    #[test]
    fn rising_edges_and_the_time_after_a_trigger() {
        let edge = campaign(
            r#"{"startTime":"1970-01-01T00:00:00Z","expiryTime":"9999-12-31T00:00:00Z","postTriggerCollectionDuration":1000,
               "collectionScheme":{"conditionBasedCollectionScheme":{"triggerMode":"RISING_EDGE","minimumTriggerIntervalMs":5000,
               "expression":"$variable.`V.Speed` > 100"}},"signalsToCollect":[{"name":"V.Speed"}]}"#,
        );
        let points = [
            (0, "50"),
            (1000, "120"),
            (1500, "90"),
            (1800, "130"),
            (2500, "1"),
            (7000, "110"),
        ];
        assert_eq!(
            times(edge.collect(&speeds(&points))),
            [vec![1000, 1500, 1800], vec![7000]]
        );
    }

    #[test]
    fn wildcards_and_ranges() {
        for (pattern, name, same) in [
            ("V.*", "V.Speed", true),
            ("*", "V.Speed", true),
            ("V.*d", "V.Speed", true),
            ("V.*x*d", "V.Speed", false),
            ("V.S*S*d", "V.Sd", false),
            ("V.Spee", "V.Speed", false),
            ("V.Sp*peed", "V.Speed", false),
        ] {
            assert_eq!(matches(pattern, name), same, "{pattern}");
        }
        let fits =
            |kind: &str, value: &str| reading("S", 0, kind, &Raw::Number(value.into())).is_some();
        assert!(fits("UINT8", "255") && !fits("UINT8", "256") && !fits("UINT8", "1.0"));
        assert!(fits("UINT64", "9223372036854775807") && !fits("UINT64", "-1"));
        assert!(fits("DOUBLE", "1e3") && !fits("DOUBLE", "1e999") && !fits("INT8_ARRAY", "1"));
    }
}

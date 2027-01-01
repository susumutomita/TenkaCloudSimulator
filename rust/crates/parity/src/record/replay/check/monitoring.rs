//! One plan, group, stream, ingestion batch and alarm per S2-06 team.
//! Bind each generated timestamp to the same source throughout a restart.
use super::{routing::field, *};

#[derive(Default)]
pub(in super::super) struct Observations {
    state: String,
    stamps: BTreeMap<(String, String), (i64, i64)>,
    configured: BTreeMap<String, (String, String)>,
}

impl Observations {
    pub(in super::super) fn select(&mut self, db: &str) {
        self.state.clear();
        self.state.push_str(db);
    }
    fn bind(&mut self, kind: &str, x: i64, y: i64) -> bool {
        *self
            .stamps
            .entry((self.state.clone(), kind.into()))
            .or_insert((x, y))
            == (x, y)
    }
}

fn ms(raw: &str, seconds: bool) -> Result<i64> {
    if !seconds {
        return Ok(raw.parse()?);
    }
    let (whole, fraction) = raw.split_once('.').unwrap_or((raw, ""));
    ensure!(
        fraction.len() <= 3 && fraction.bytes().all(|b| b.is_ascii_digit()),
        "unexpected plan time precision"
    );
    Ok(format!("{whole}{fraction:0<3}").parse()?)
}

// The fixture creates the alarm without data and first evaluates it after
// reopening. The evaluated window must be exactly the preceding UTC minute.
fn window(xml: &str) -> Result<(&str, &str)> {
    let data = field(xml, "StateReasonData")?;
    let instant = |key: &str| -> Result<&str> {
        let (_, suffix) = data
            .split_once(&format!("&#34;{key}&#34;:&#34;"))
            .context("missing alarm window")?;
        Ok(suffix
            .split_once("&#34;")
            .context("invalid alarm window")?
            .0)
    };
    let (start, end) = (instant("Start")?, instant("End")?);
    let evaluated =
        OffsetDateTime::parse(field(xml, "StateUpdatedTimestamp")?, &Rfc3339)?.unix_timestamp();
    let boundary = evaluated.div_euclid(60) * 60;
    ensure!(
        start.len() == 20
            && end.len() == 20
            && start.ends_with(":00Z")
            && end.ends_with(":00Z")
            && date(start)? == (boundary - 60) as f64
            && date(end)? == boundary as f64,
        "not a completed-minute evaluation"
    );
    Ok((start, end))
}

impl Check<'_> {
    fn stamp(&mut self, path: &str, kind: &str, x: i64, y: i64) {
        let path = format!("{path}/{kind}");
        if !self.observations.bind(kind, x, y) {
            self.diff(&path);
        }
        self.time(&path, x as f64 / 1000., y as f64 / 1000.);
    }

    pub(super) fn monitoring_reply(
        &mut self,
        op: &str,
        path: &str,
        x: &str,
        y: &str,
    ) -> Result<String> {
        if op == "cloudwatch:DescribeAlarms" {
            if !x.contains("<AlarmName>") {
                return Ok(x.into());
            }
            let configured = "AlarmConfigurationUpdatedTimestamp";
            let updated = "StateUpdatedTimestamp";
            let transitioned = "StateTransitionedTimestamp";
            let pair = self
                .observations
                .configured
                .get(&self.observations.state)
                .context("missing original alarm")?;
            ensure!(
                field(x, configured)? == pair.0
                    && field(y, configured)? == pair.1
                    && field(x, transitioned)? == pair.0
                    && field(y, transitioned)? == pair.1,
                "alarm creation or transition changed"
            );
            let (left_start, left_end) = window(x)?;
            let (right_start, right_end) = window(y)?;
            let mut mapped = x
                .replace(
                    &format!("&#34;Start&#34;:&#34;{left_start}&#34;"),
                    &format!("&#34;Start&#34;:&#34;{right_start}&#34;"),
                )
                .replace(
                    &format!("&#34;End&#34;:&#34;{left_end}&#34;"),
                    &format!("&#34;End&#34;:&#34;{right_end}&#34;"),
                );
            for key in [configured, updated, transitioned] {
                let (a, b) = (field(x, key)?, field(y, key)?);
                self.time(&format!("{path}/{key}"), date(a)?, date(b)?);
                mapped = mapped.replacen(
                    &format!("<{key}>{a}</{key}>"),
                    &format!("<{key}>{b}</{key}>"),
                    1,
                );
            }
            return Ok(mapped);
        }

        // Substitute only known generated number fields. Client-supplied
        // event timestamps and metric samples remain literal comparisons.
        static GENERATED: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r#""(CreationTime|StatusStartTime|creationTime|lastIngestionTime|ingestionTime)":([0-9]+(?:\.[0-9]+)?)[,}]"#).unwrap()
        });
        let mut mapped = x.to_string();
        let mut right = GENERATED.captures_iter(y);
        let mut delta = Vec::new();
        for left in GENERATED.captures_iter(x) {
            let candidate = right.next().context("missing generated field")?;
            ensure!(left[1] == candidate[1], "different generated fields");
            let kind = match (op, &left[1]) {
                ("autoscaling-plans:DescribeScalingPlans", "CreationTime") => "plan-created",
                ("autoscaling-plans:DescribeScalingPlans", "StatusStartTime") => "plan-status",
                ("logs:DescribeLogGroups", "creationTime") => "group-created",
                ("logs:DescribeLogStreams", "creationTime") => "stream-created",
                ("logs:DescribeLogStreams", "lastIngestionTime")
                | ("logs:GetLogEvents", "ingestionTime") => "ingested",
                _ => anyhow::bail!("unexpected generated timestamp"),
            };
            let seconds = kind.starts_with("plan-");
            self.stamp(
                path,
                kind,
                ms(&left[2], seconds)?,
                ms(&candidate[2], seconds)?,
            );
            delta.push((
                left.get(2).context("time")?.range(),
                candidate[2].to_owned(),
            ));
        }
        ensure!(right.next().is_none(), "extra generated field");
        for (range, value) in delta.into_iter().rev() {
            mapped.replace_range(range, &value);
        }
        Ok(mapped)
    }

    pub(in super::super) fn alarm_row(
        &mut self,
        path: &str,
        x: &[Value],
        y: &[Value],
    ) -> Result<()> {
        let parts = |row: &[Value]| -> Result<(String, String)> {
            let raw = row[3]["text"].as_str().context("alarm document")?;
            let doc: Value = serde_json::from_str(raw)?;
            let at = doc["AlarmConfigurationUpdatedTimestamp"]
                .as_str()
                .context("alarm creation")?;
            ensure!(
                doc["StateTransitionedTimestamp"] == at
                    && doc["StateUpdatedTimestamp"] == at
                    && doc["Generation"] == row[2]["text"],
                "inconsistent initial alarm"
            );
            Ok((raw.to_owned(), at.into()))
        };
        let (a, t) = parts(x)?;
        let (b, u) = parts(y)?;
        self.time(
            &format!("{path}/AlarmConfigurationUpdatedTimestamp"),
            date(&t)?,
            date(&u)?,
        );
        let generation = x[2]["text"].as_str().context("generation")?;
        let other = y[2]["text"].as_str().context("generation")?;
        self.id(
            path,
            generation,
            other,
            HEX.is_match(generation) && HEX.is_match(other),
        );
        let mut mapped = a.replace(
            &format!(r#""Generation":"{generation}""#),
            &format!(r#""Generation":"{other}""#),
        );
        for key in [
            "AlarmConfigurationUpdatedTimestamp",
            "StateUpdatedTimestamp",
            "StateTransitionedTimestamp",
        ] {
            mapped = mapped.replacen(
                &format!(r#""{key}":"{t}""#),
                &format!(r#""{key}":"{u}""#),
                1,
            );
        }
        if mapped != b {
            self.diff(path);
        }
        self.observations
            .configured
            .insert(self.observations.state.clone(), (t, u));
        Ok(())
    }

    pub(in super::super) fn monitoring_cell(
        &mut self,
        table: &str,
        key: &str,
        path: &str,
        x: &Value,
        y: &Value,
    ) -> Result<bool> {
        let kind = match (table, key) {
            ("aws_logs_groups", "created") => "group-created",
            ("aws_logs_streams", "created") => "stream-created",
            ("aws_logs_events", "ingested") => "ingested",
            ("aws_autoscaling_plans", "created") => "plan-created",
            ("aws_autoscaling_plans", "status_start") => "plan-status",
            ("aws_cloudwatch_alarms", "document" | "generation") => return Ok(true), // checked together in alarm_row
            ("aws_logs_groups" | "aws_logs_streams" | "aws_autoscaling_plans", "generation") => {
                let valid = |s: &str| {
                    if table == "aws_autoscaling_plans" {
                        HEX.is_match(s)
                    } else {
                        s.len() == 26
                            && s.bytes()
                                .all(|b| b.is_ascii_uppercase() || matches!(b, b'2'..=b'7'))
                    }
                };
                let (a, b) = (
                    x["text"].as_str().context("generation")?,
                    y["text"].as_str().context("generation")?,
                );
                self.id(path, a, b, valid(a) && valid(b));
                return Ok(true);
            }
            _ => return Ok(false),
        };
        self.stamp(
            path,
            kind,
            x["integer"].as_i64().context("timestamp")?,
            y["integer"].as_i64().context("timestamp")?,
        );
        Ok(true)
    }
}

#[test]
fn a_batch_keeps_its_first_ingestion_time_after_reopen() {
    let mut observations = Observations::default();
    observations.select("one");
    assert!(observations.bind("ingested", 100, 150));
    observations.select("two");
    assert!(observations.bind("ingested", 105, 155));
    observations.select("one");
    assert!(observations.bind("ingested", 100, 150));
    assert!(!observations.bind("ingested", 101, 150));
    assert!(!observations.bind("ingested", 100, 151));
}

#[test]
fn plan_seconds_round_trip_as_integer_millis() -> Result<()> {
    assert_eq!(ms("100", true)?, 100000);
    assert_eq!(ms("100.04", true)?, 100040);
    assert_eq!(ms("100.004", true)?, 100004);
    assert!(ms("100.0001", true).is_err());
    assert!(ms("100.004", false).is_err());
    Ok(())
}

#[test]
fn evaluation_cannot_use_a_different_minute() -> Result<()> {
    let xml = concat!(
        "<StateUpdatedTimestamp>2026-01-01T00:00:13.01Z</StateUpdatedTimestamp>",
        "<StateReasonData>{&#34;Start&#34;:&#34;2025-12-31T23:59:00Z&#34;,",
        "&#34;End&#34;:&#34;2026-01-01T00:00:00Z&#34;}</StateReasonData>"
    );
    assert_eq!(window(xml)?.0, "2025-12-31T23:59:00Z");
    assert!(window(&xml.replace("23:59", "23:58")).is_err());
    assert!(window(&xml.replace("00:00:13", "00:01:13")).is_err());
    assert!(window(&xml.replace("00:00:00Z", "00:00:01Z")).is_err());
    Ok(())
}

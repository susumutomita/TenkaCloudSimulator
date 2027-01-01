use super::*;
use std::{
    sync::atomic::{AtomicI64, AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::Task;

#[derive(Default)]
struct Clock {
    now: AtomicI64,
    sequence: AtomicU8,
}
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.now.load(Relaxed)
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.sequence.fetch_add(1, Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
}

const REGION: &str = "us-east-1";
const NOW: i64 = 2 * MINUTE + 123;
fn sample(at: i64, value: f64, unit: &str) -> Sample {
    Sample {
        name: "CPU".into(),
        dimensions: "{}".into(),
        value,
        unit: unit.into(),
        at,
    }
}
fn config(name: &str) -> AlarmConfig {
    AlarmConfig {
        alarm_name: name.into(),
        alarm_description: "cpu < 2".into(),
        namespace: "Demo".into(),
        metric_name: "CPU".into(),
        dimensions_json: "{}".into(),
        unit: "Count".into(),
        threshold: 1.,
        comparison_operator: "GreaterThanThreshold".into(),
        period: 60,
        evaluation_periods: 1,
        datapoints_to_alarm: 1,
        treat_missing_data: "missing".into(),
        statistic: "Sum".into(),
        actions_enabled: true,
        ..Default::default()
    }
}
#[test]
fn compensation_time_buckets_and_retention() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    put(
        &tx,
        &Clock::default(),
        REGION,
        "Demo",
        &[
            sample(MINUTE, 1e20, "Count"),
            sample(MINUTE, 1., "Count"),
            sample(MINUTE, -1e20, "Count"),
            sample(MINUTE, 7., "Bytes"),
            sample(2 * MINUTE, 0., "Count"),
        ],
        NOW,
    )
    .unwrap();
    let q = Query {
        name: "CPU".into(),
        dimensions: "{}".into(),
        start: MINUTE.into(),
        end: NOW.into(),
        period: 60,
        stats: ["Sum".into(), "SampleCount".into()].into(),
        ..Default::default()
    };
    let points = get(&tx, REGION, "Demo", &q, NOW).unwrap();
    assert_eq!(points.len(), 3);
    assert_eq!(points[0].unit, "Bytes");
    assert_eq!(points[1].timestamp, "1970-01-01T00:01:00Z");
    assert_eq!(points[1].sum, Some(1.));
    assert_eq!(points[1].average, None);
    assert_eq!(points[1].sample_count, Some(3.));
    assert_eq!(points[2].sum, Some(0.));
    assert!(
        get(&tx, REGION, "Demo", &q, NOW + RETENTION)
            .unwrap()
            .is_empty()
    );
    assert_eq!(float(1e6), "1e+06");
    assert_eq!(float(1e-5), "1e-05");
}
#[test]
fn transitions_pagination_and_immutable_observation() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    tx.execute(
        "INSERT OR IGNORE INTO aws_cloudwatch_alarm_settings(id,secret) VALUES(1,?)",
        ["01".repeat(32)],
    )
    .unwrap();
    let host = Clock::default();
    for name in ["cpu", "cpu2"] {
        save_alarm(&tx, &host, REGION, config(name), NOW).unwrap();
    }
    let saved = || document::read(&tx, REGION, "cpu").unwrap().unwrap();
    let initial = saved();
    assert_eq!(initial.state_value, "INSUFFICIENT_DATA");
    let raw = document::encode(&initial).unwrap();
    assert!(raw.contains(r#""Dimensions":null"#));
    assert!(raw.contains(r#""Threshold":1,"#));
    assert!(raw.contains(r#"cpu \u003c 2"#));
    put(
        &tx,
        &Clock::default(),
        REGION,
        "Demo",
        &[sample(MINUTE, 2., "Count"), sample(2 * MINUTE, 0., "Count")],
        NOW,
    )
    .unwrap();
    let alarm = saved();
    assert_eq!(alarm.state_value, "ALARM");
    assert_eq!(alarm.generation, initial.generation);
    let mut query = AlarmDescribe {
        limit: 1,
        ..Default::default()
    };
    let (first, token) = describe_alarms(&tx, &host, REGION, &query, NOW).unwrap();
    assert_eq!(first, std::slice::from_ref(&alarm));
    assert!(!token.is_empty());
    query.token = token;
    let (second, end) = describe_alarms(&tx, &host, REGION, &query, NOW).unwrap();
    assert_eq!(second[0].alarm_name, "cpu2");
    assert!(end.is_empty());
    query.state = "ALARM".into();
    assert_eq!(
        describe_alarms(&tx, &host, REGION, &query, NOW)
            .unwrap_err()
            .0,
        "InvalidNextToken"
    );
    let next = NOW + MINUTE;
    let o = observe_alarm(&tx, REGION, "cpu", next).unwrap();
    assert_eq!(o.value, Some(0.));
    assert_eq!(o.state, "OK");
    assert_eq!(saved(), alarm);
    evaluate_all(&tx, &host, next, false).unwrap();
    assert_eq!(saved().state_value, "OK");
    evaluate_all(&tx, &host, next + MINUTE, false).unwrap();
    assert_eq!(saved().state_value, "INSUFFICIENT_DATA");
    delete_alarm(&tx, REGION, "cpu").unwrap();
    assert_eq!(
        delete_alarm(&tx, REGION, "cpu").unwrap_err().0,
        "ResourceNotFound"
    );
    tx.execute(
        "UPDATE aws_cloudwatch_alarms SET document=json_set(document,'$.StateReasonData','{}')",
        [],
    )
    .unwrap();
    assert!(evaluate_all(&tx, &host, next, false).is_err());
}

use super::criteria::{Verdict, judge};
use super::report::{Alarm, Needed, count};
use tenka_sim_aws_catalog::raw::json_object;

fn verdict(criteria: &str, value: &str) -> Verdict {
    let behavior = format!(r#"{{"name":"b","criteria":{criteria}}}"#);
    judge(
        &json_object(behavior.as_bytes()).unwrap(),
        &json_object(value.as_bytes()).unwrap(),
    )
}

#[test]
fn a_value_is_judged_by_the_operator_of_the_criteria() {
    let set = |operator: &str, listed: &str, value: &str| {
        let criteria = format!(r#"{{"comparisonOperator":"{operator}","value":{listed}}}"#);
        verdict(&criteria, value)
    };
    let (ok, bad) = (Verdict::Normal, Verdict::Breaching);
    for (operator, listed, value, expected) in [
        ("less-than", r#"{"count":5}"#, r#"{"count":5}"#, &bad),
        (
            "less-than-equals",
            r#"{"count":5}"#,
            r#"{"number":5.0}"#,
            &ok,
        ),
        (
            "in-set",
            r#"{"numbers":[1,2.50]}"#,
            r#"{"numbers":[2.5]}"#,
            &ok,
        ),
        (
            "in-set",
            r#"{"strings":["a"]}"#,
            r#"{"strings":["a","b"]}"#,
            &bad,
        ),
        (
            "not-in-port-set",
            r#"{"ports":[22]}"#,
            r#"{"ports":[80]}"#,
            &ok,
        ),
        // Inside means that one listed range contains all of it.
        (
            "in-cidr-set",
            r#"{"cidrs":["10.0.0.0/8"]}"#,
            r#"{"cidrs":["10.1.2.3/16"]}"#,
            &ok,
        ),
        (
            "in-cidr-set",
            r#"{"cidrs":["10.1.0.0/16"]}"#,
            r#"{"cidrs":["10.0.0.0/8"]}"#,
            &bad,
        ),
        (
            "not-in-cidr-set",
            r#"{"cidrs":["10.1.0.0/16"]}"#,
            r#"{"cidrs":["10.0.0.0/8"]}"#,
            &bad,
        ),
        // An address of one family is never inside a range of the other.
        (
            "in-cidr-set",
            r#"{"cidrs":["0.0.0.0/0"]}"#,
            r#"{"cidrs":["::ffff:1.2.3.4"]}"#,
            &bad,
        ),
    ] {
        assert_eq!(
            set(operator, listed, value),
            *expected,
            "{operator} {value}"
        );
    }
    assert_eq!(
        set(
            "in-cidr-set",
            r#"{"cidrs":["10.0.0.0/08"]}"#,
            r#"{"cidrs":["10.0.0.1"]}"#
        ),
        Verdict::Unknown(r#""10.0.0.0/08" is not a CIDR block or IP address"#.into())
    );
    assert_eq!(
        set("in-set", r#"{"ports":[1]}"#, r#"{"ports":[1]}"#),
        Verdict::Unknown(
            "in-set needs strings or numbers in the criteria and in the report".into()
        )
    );
}

#[test]
fn an_alarm_moves_only_after_enough_consecutive_datapoints() {
    let needed = Needed { alarm: 2, clear: 2 };
    let mut alarm = Alarm {
        breaches: 0,
        clears: 0,
        violation: String::new(),
        started: 0,
    };
    let mut events = Vec::new();
    for (at, normal) in [
        false, true, false, false, false, true, false, true, true, true,
    ]
    .into_iter()
    .enumerate()
    {
        let (after, event) = count(&alarm, normal, needed, &format!("v{at}"), at as i64);
        alarm = after;
        events.extend(event.map(|(kind, id)| (at, kind, id, alarm.started)));
    }
    assert_eq!(
        events,
        [
            (3, "in-alarm", "v3".to_owned(), 3),
            (8, "alarm-cleared", "v3".to_owned(), 3)
        ]
    );
    assert!(alarm.violation.is_empty());
}

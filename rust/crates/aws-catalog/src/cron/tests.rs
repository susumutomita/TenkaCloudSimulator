use super::*;
use time::macros::{date, datetime, offset};

#[test]
fn official_examples_and_clock_changes() {
    for (expr, after, want) in [
        (
            "cron(15 10 ? * 6L 2026-2027)",
            datetime!(2026-11-06 12:00 UTC),
            datetime!(2026-11-27 10:15 UTC),
        ),
        (
            "cron(0 8 3W * ? *)",
            datetime!(2026-10-01 00:00 UTC),
            datetime!(2026-10-02 08:00 UTC),
        ),
        (
            "cron(0 8 L * ? *)",
            datetime!(2028-02-01 00:00 UTC),
            datetime!(2028-02-29 08:00 UTC),
        ),
        (
            "cron(0 8 ? * TUE#2 *)",
            datetime!(2026-11-01 00:00 UTC),
            datetime!(2026-11-10 08:00 UTC),
        ),
    ] {
        let schedule = parse(expr).unwrap();
        assert!(schedule.special());
        assert_eq!(schedule.next(after, |_| UtcOffset::UTC), Some(want));
    }
    // America/New_York, UTC instants of the two changes in 2026.
    let zone = |at| {
        if (datetime!(2026-03-08 07:00 UTC)..datetime!(2026-11-01 06:00 UTC)).contains(&at) {
            offset!(-4)
        } else {
            offset!(-5)
        }
    };
    assert_eq!(wall_time(datetime!(2026-03-08 02:30), zone), None);
    assert_eq!(
        parse("cron(30 2 * * ? *)")
            .unwrap()
            .next(datetime!(2026-03-07 12:00 UTC), zone),
        Some(datetime!(2026-03-09 06:30 UTC))
    );
    let fall = parse("cron(30 1 * * ? *)").unwrap();
    for after in [
        datetime!(2026-10-31 12:00 UTC),
        datetime!(2026-11-01 05:31 UTC),
    ] {
        assert_eq!(
            fall.next(after, zone),
            Some(datetime!(2026-11-01 06:30 UTC))
        );
    }
}

#[test]
fn same_month_weekdays_and_boundaries() {
    assert!(
        parse("cron(0 8 1W * ? *)")
            .unwrap()
            .matches_day(date!(2026 - 08 - 03))
    );
    let last = parse("cron(0 8 31W * ? *)").unwrap();
    assert!(last.matches_day(date!(2026 - 05 - 29)));
    assert!(!last.matches_day(date!(2026 - 04 - 30)));
    assert!(
        parse("cron(0 8 ? * L *)")
            .unwrap()
            .matches_day(date!(2026 - 08 - 01))
    );
    let c = parse("cron(0,15-45/15 0/12 ? jan-mar,Dec mon-fri 2199)").unwrap();
    assert_eq!(c.minute_count(), 4);
    assert_eq!(c.clock(), [0, 15, 30, 45, 720, 735, 750, 765]);
    assert!(!c.special());
    assert!(c.matches_day(date!(2199 - 01 - 01)));
    assert_eq!(
        c.next(datetime!(2199-12-31 23:59 UTC), |_| UtcOffset::UTC),
        None
    );
    let once = parse("cron(30 0 1 JAN ? 1970)").unwrap();
    let at = datetime!(1969-12-31 15:30 UTC);
    assert_eq!(
        once.next(at - Duration::seconds(1), |_| offset!(+9)),
        Some(at)
    );
    assert_eq!(once.next(at, |_| offset!(+9)), None);
}

#[test]
fn exact_errors_and_field_precedence() {
    for (expr, want) in [
        ("cron(0 8 ? * 1)", FORM),
        ("cron(0 8 ? *\n1 *)", FORM),
        (
            "cron(+0 12 * * ? *)",
            r#"minutes: value "+0" is not supported"#,
        ),
        ("cron(*/60 12 * * ? *)", r#"minutes: step "60" is invalid"#),
        (
            "cron(0 12 * * * *)",
            "exactly one of day-of-month and day-of-week must be ?",
        ),
        (
            "cron(0 12 ? * fri-mon *)",
            r#"day-of-week: range "fri-mon" is outside 1-7 or reversed"#,
        ),
        (
            "cron(0 12 ? * MON-FRI#2 *)",
            r#"day-of-week: value "FRI#2" is not supported"#,
        ),
        ("cron(0 12 0W * ? *)", "day-of-month: day 0 is outside 1-31"),
        (
            "cron(0 12 ? * 1#6 *)",
            r#"day-of-week: value "1#6" is not supported"#,
        ),
        (
            "cron(0 12 ? 13 ? 1969)",
            r#"month: range "13" is outside 1-12 or reversed"#,
        ),
    ] {
        assert_eq!(parse(expr).unwrap_err(), want);
    }
}

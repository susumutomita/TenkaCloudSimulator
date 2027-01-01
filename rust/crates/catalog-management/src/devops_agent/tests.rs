use super::{frontmatter, investigations, month};
use tenka_sim_aws_catalog::attach::AlarmObservation;
use time::macros::datetime;

fn front(block: &str) -> Option<(String, String)> {
    frontmatter::read(format!("---\n{block}\n---\n# Steps\n").as_bytes())
}

#[test]
fn a_skill_says_its_name_and_its_description() {
    for (block, name, description) in [
        ("name: a\ndescription: b", "a", "b"),
        ("name: 12\ndescription: 0x1f", "12", "0x1f"),
        ("name: 'a'\ndescription: \"  b\\n\"", "a", "b"),
        ("name: a\ndescription: >-\n  b\n  c\n\n  d", "a", "b c\nd"),
        ("name:\ta\ndescription: b # c\ntools: [x, y]", "a", "b"),
        ("name: a\ndescription: !!binary Yg==", "a", "b"),
        ("name: &n a\ndescription: *n", "a", "a"),
        (
            "<<: {name: a, <<: {name: x, description: b}}\nother: 1",
            "a",
            "b",
        ),
        ("%YAML 1.1\n--- \nname: a\ndescription: b", "a", "b"),
        ("name: a\ndescription: b\n...\nname: [", "a", "b"),
        (" name: a\n description: b\nname: c", "a", "b"),
        ("description: b\nname: |+\n  a", "a", "b"),
        (
            " name: 'a'#x\n x: [a,\nb\n]\n description: \"a\nb\"",
            "a",
            "a b",
        ),
    ] {
        let read = front(block).unwrap();
        assert_eq!(read, (name.into(), description.into()), "{block}");
    }
    for block in [
        "",
        "name: a",
        "name: a\ndescription: null",
        "name: a\ndescription: [b]",
        "name: a\nname: b\ndescription: b",
        "name: a\ndescription: b: c",
        "name: a\ndescription: !!int b",
        "name: a\n\t\ndescription: b",
        "name: a\n: x\ndescription: b",
        "name: a\ndescription: b\u{7}",
        "%YAML 1.2\n--- \nname: a\ndescription: b",
        "x: &x {<<: *x}\n<<: *x\nname: a\ndescription: b",
        "- name: a\n- description: b",
        "{name: a, description: b}\n@",
        "name: a\ndescription: |\n",
    ] {
        assert_eq!(front(block), None, "{block}");
    }
    // Aliases of aliases that ask for ten billion merges.
    let mut block = String::from("a0: &a0 {x: 1}\n");
    for at in 1..=10 {
        let all = vec![format!("*a{}", at - 1); 10].join(", ");
        block += &format!("a{at}: &a{at} {{<<: [{all}]}}\n");
    }
    assert_eq!(front(&format!("{block}<<: *a10")), None);
    let late = format!("name: a\ndescription: b\n#{}", "x".repeat(8 << 10));
    assert_eq!(front(&late), None);
}

#[test]
fn a_month_ends_where_the_next_one_starts() {
    let span = |now| month(now).unwrap();
    assert_eq!(
        span(datetime!(2026-12-31 23:59:59 UTC)),
        [
            datetime!(2026-12-01 00:00 UTC),
            datetime!(2027-01-01 00:00 UTC)
        ]
    );
    assert_eq!(
        span(datetime!(2028-02-01 00:00 UTC)),
        [
            datetime!(2028-02-01 00:00 UTC),
            datetime!(2028-03-01 00:00 UTC)
        ]
    );
}

#[test]
fn evidence_keeps_what_was_measured() {
    let seen = AlarmObservation {
        namespace: "A&B".into(),
        metric_name: "Depth".into(),
        unit: "Count".into(),
        statistic: "Average".into(),
        start: 1_798_761_600_000_000_000,
        end: 1_798_761_660_000_000_000,
        sample_count: 2,
        value: Some(1e21),
        comparison_operator: "GreaterThanThreshold".into(),
        state: "ALARM".into(),
        threshold: 7.0,
    };
    let (evidence, finding) = investigations::findings("arn:x", &seen).unwrap();
    assert_eq!(
        evidence,
        r#"{"alarmArn":"arn:x","end":"2027-01-01T00:01:00Z","metricName":"Depth","namespace":"A\u0026B","sampleCount":2,"start":"2027-01-01T00:00:00Z","statistic":"Average","unit":"Count","value":1e+21}"#
    );
    assert_eq!(
        finding,
        r#"{"comparisonOperator":"GreaterThanThreshold","state":"ALARM","threshold":7}"#
    );
}

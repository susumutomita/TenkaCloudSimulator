use super::row::{Cell, Ends, Mutation, Span, TimeRange};
use super::table::{Modification, Table};
use super::*;
use alloc::{vec, vec::Vec};

const NOW: i64 = 1_800_000_000_000_000;

fn cell(family: &str, qualifier: &[u8], stamp: i64) -> Cell {
    Cell {
        family: family.into(),
        qualifier: qualifier.into(),
        stamp,
        value: [].into(),
    }
}

fn table(families: [(&str, table::GcRule); 2]) -> Table {
    let family = |(id, rule): (&str, _)| {
        let gc_rule = Some(rule);
        (id.into(), table::Family { gc_rule })
    };
    Table {
        column_families: families.map(family).into(),
        ..Table::default()
    }
}

#[test]
fn rules_select_old_cells() {
    let versions = |most| table::GcRule {
        max_num_versions: Some(most),
        ..Default::default()
    };
    let age = |text: &str| table::GcRule {
        max_age: Some(table::Age::try_from(String::from(text)).unwrap()),
        ..Default::default()
    };
    let rules = || {
        Some(table::GcRules {
            rules: vec![versions(2), age("1s")],
        })
    };
    let table = table([
        (
            "all",
            table::GcRule {
                intersection: rules(),
                ..Default::default()
            },
        ),
        (
            "any",
            table::GcRule {
                union: rules(),
                ..Default::default()
            },
        ),
    ]);
    // Three new versions and an old one of a column, and an old one of another.
    let row = |family| {
        let ages = [0, 1, 1_000_000, 1_000_001];
        let mut cells: Vec<Cell> = ages.map(|age| cell(family, b"a", NOW - age)).into();
        cells.push(cell(family, b"b", NOW - 1_000_001));
        cells
    };
    let left = |family| {
        let cells = table.live(row(family), NOW);
        cells
            .iter()
            .map(|c| (c.qualifier[0], NOW - c.stamp))
            .collect::<Vec<_>>()
    };
    assert_eq!(
        left("all"),
        [(b'a', 0), (b'a', 1), (b'a', 1_000_000), (b'b', 1_000_001)]
    );
    assert_eq!(left("any"), [(b'a', 0), (b'a', 1)]);
}

#[test]
fn durations_are_written_as_in_the_api() {
    for (given, text) in [
        ("60s", "60s"),
        ("0.001s", "0.001s"),
        ("1.5s", "1.500s"),
        ("1.000001999s", "1.000001s"),
    ] {
        assert_eq!(micros(given).map(seconds).as_deref(), Ok(text));
    }
    for wrong in [
        "",
        "s",
        "1",
        "-1s",
        "+1s",
        "1.s",
        "0s",
        "0.000999s",
        "315576000000.1s",
        "1.0000000001s",
    ] {
        assert!(micros(wrong).is_err(), "{wrong}");
    }
}

#[test]
fn spans_are_sorted_and_merged() {
    let bytes = |text: &str| Some(text.as_bytes().to_vec());
    let open = |from: &str, to: &str| {
        Some(Ends {
            start_open: bytes(from),
            end_open: bytes(to),
            ..Default::default()
        })
    };
    let closed = |from: &str, to: &str| {
        Some(Ends {
            start_closed: bytes(from),
            end_closed: bytes(to),
            ..Default::default()
        })
    };
    let span = |low: &str, high: &str| Span {
        low: low.into(),
        high: bytes(high),
    };
    let of = |keys: &[&str], ranges| {
        Span::of_rows(keys.iter().map(|k| (*k).into()).collect(), ranges).unwrap()
    };
    assert_eq!(of(&[], vec![]), [Span::default()]);
    assert_eq!(
        of(&["b", "a", "b"], vec![]),
        [span("a", "a\0"), span("b", "b\0")]
    );
    assert_eq!(
        of(&["c"], vec![open("c", "e"), closed("a", "b")]),
        [span("a", "b\0"), span("c", "e")]
    );
    // An open range between neighbours has no row, and an end of no bytes is none.
    assert_eq!(of(&[], vec![open("a", "a\0")]), [span("a\0", "a\0")]);
    assert_eq!(
        of(&["x"], vec![open("c", "")]),
        [Span {
            low: "c\0".into(),
            high: None
        }]
    );
    assert!(Span::of_rows(vec![vec![]], vec![]).is_err());
    assert!(Span::of_rows(vec![], vec![open("b", "a")]).is_err());
}

#[test]
fn changes_are_made_in_their_order() {
    let rule = table::GcRule::default;
    let given = table([("f", rule()), ("g", rule())]);
    let cells = [
        cell("f", b"q", 2000),
        cell("f", b"q", 1000),
        cell("g", b"q", 1000),
    ];
    let times = TimeRange {
        start: 1000,
        end: 2000,
    };
    let changes = [
        Mutation::DeleteFromFamily("g".into()),
        Mutation::SetCell(cell("g", b"new", -1)),
        Mutation::DeleteFromColumn {
            family: "f".into(),
            qualifier: b"q".into(),
            times,
        },
        Mutation::SetCell(cell("f", b"a", 0)),
    ];
    assert_eq!(
        given.mutate(&cells, &changes, NOW).unwrap(),
        [
            cell("f", b"a", 0),
            cell("f", b"q", 2000),
            cell("g", b"new", NOW)
        ]
    );
    let refused = given.mutate(&cells, &[Mutation::SetCell(cell("h", b"", 0))], NOW);
    assert_eq!(grpc(&refused.unwrap_err()), 5);

    let modify = |id: &str, drop: bool| Modification {
        id: id.into(),
        create: (!drop).then(Default::default),
        drop: drop.then_some(true),
        ..Default::default()
    };
    let changes = vec![modify("f", true), modify("f", false), modify("g", true)];
    let (changed, dropped) = given.modify("t", changes).unwrap();
    assert_eq!(changed.column_families.keys().collect::<Vec<_>>(), ["f"]);
    assert_eq!(dropped, ["f", "g"]);
}

use super::super::testing::db;
use super::*;
use rusqlite::params;

fn fixture() -> Connection {
    let db = db();
    for (service, region, kind, parent, id, name, seq) in [
        ("s", "r", "k", "", "one", "shared", 3),
        ("s", "r", "k", "", "two", "shared", 2),
        ("s", "r", "k", "", "three", "two", 1),
        ("s", "r", "k", "p", "four", "child", 4),
        ("s", "r2", "k", "", "five", "remote", 5),
        ("other", "r", "k", "", "six", "stranger", 6),
        ("s", "r", "k2", "", "seven", "other", 7),
    ] {
        db.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
            VALUES(?1,?2,?3,?4,?5,?6,'arn:'||?5,'{}','{}',?7,9)",params![service,region,kind,parent,id,name,seq]).unwrap();
    }
    db
}

#[test]
fn lookup_prefers_identity_and_preserves_creation_order() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let lookup = |s| find(&tx, "s", "r", "k", "", s);
    assert_eq!(lookup("two").unwrap().seq, 2);
    assert_eq!(lookup("arn:one").unwrap().generation, 9);
    assert_eq!(
        find_by(&tx, "s", "r", "k", "", "two", "name").unwrap().id,
        "three"
    );
    assert_eq!(
        find_by(&tx, "s", "r", "k", "", "two", "id").unwrap().id,
        "two"
    );
    assert_eq!(
        find_by(&tx, "s", "r", "k", "", "shared", "name")
            .unwrap()
            .seq,
        2
    );
    assert!(
        matches!(find_by(&tx,"s","r","k","","one","arn"),Err(Error::UnknownColumn(s)) if s=="arn")
    );
    assert!(
        matches!(lookup("shared"),Err(Error::Fault(f)) if f.kind=="validation"&&f.message=="The name matches several resources; use the ARN or identifier.")
    );
    assert_eq!(
        find_identity(&tx, "s", "r", "k", "", "arn:two").unwrap().id,
        "two"
    );
    for result in [
        lookup("child"),
        lookup("remote"),
        lookup("other"),
        find_identity(&tx, "s", "r", "k", "", "shared"),
        find_arn(&tx, "s", "arn:six"),
    ] {
        assert!(matches!(
            result,
            Err(Error::Database(rusqlite::Error::QueryReturnedNoRows))
        ));
    }
    assert_eq!(find_arn(&tx, "s", "arn:four").unwrap().parent, "p");
    let sequence = |r: Vec<Row>| r.into_iter().map(|v| v.seq).collect::<Vec<_>>();
    assert_eq!(sequence(list(&tx, "s", "r", "k", "").unwrap()), [1, 2, 3]);
    assert_eq!(
        sequence(list_region(&tx, "s", "r", "k").unwrap()),
        [1, 2, 3, 4]
    );
    assert_eq!(sequence(list_kind(&tx, "s", "k").unwrap()), [1, 2, 3, 4, 5]);
    assert!(list(&tx, "s", "r2", "k", "p").unwrap().is_empty());
    assert_eq!(count_kind(&tx, "s", "r", "k", "").unwrap(), 3);
    assert!(name_taken(&tx, "s", "r", "k", "", "shared").unwrap());
    assert!(!name_taken(&tx, "s", "r", "k", "", "child").unwrap());
}

#[test]
fn decodes_only_first_document_but_all_of_the_tag_object() {
    let db = fixture();
    let set = |doc: &str, tags: &str| {
        db.execute(
            "UPDATE aws_catalog_resources SET document=?,tags=? WHERE id='one'",
            [doc, tags],
        )
        .unwrap()
    };
    let lookup = || find_arn(&db, "s", "arn:one");
    set(
        r#"{"n":1.50,"big":1e999,"k":"\ud800"} trailing"#,
        r#"{"v":"x","nil":null}"#,
    );
    let row = lookup().unwrap();
    assert_eq!(row.document["n"], Raw::Number("1.50".into()));
    assert_eq!(row.document["big"], Raw::Number("1e999".into()));
    assert_eq!(row.document["k"], Raw::String("�".into()));
    assert_eq!(row.tags["nil"], "");
    for invalid in ["", "  ", "null", "[1]", "{"] {
        set(invalid, "{}");
        assert!(matches!(lookup(), Err(Error::Invalid(DOCUMENT))));
    }
    for invalid in ["null", "[]", "{}{}", r#"{"k":2,"k":"valid"}"#] {
        set("{}", invalid);
        assert!(matches!(lookup(), Err(Error::Invalid(TAGS))));
    }
}

#[test]
fn find_scans_every_match_even_after_an_exact_identifier() {
    let db = fixture();
    db.execute(
        "UPDATE aws_catalog_resources SET name='three',tags='null' WHERE id='one'",
        [],
    )
    .unwrap();
    assert!(matches!(
        find(&db, "s", "r", "k", "", "three"),
        Err(Error::Invalid(TAGS))
    ));
    assert!(matches!(
        list_kind(&db, "s", "k"),
        Err(Error::Invalid(TAGS))
    ));
    assert_eq!(
        find_identity(&db, "s", "r", "k", "", "three").unwrap().id,
        "three"
    );
    assert_eq!(count_kind(&db, "s", "r", "k", "").unwrap(), 3);
    assert!(name_taken(&db, "s", "r", "k", "", "three").unwrap());
    let tags: String = db
        .query_row(
            "SELECT tags FROM aws_catalog_resources WHERE id='one'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(tags, "null");
}

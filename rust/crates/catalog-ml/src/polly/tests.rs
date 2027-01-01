use super::*;
const EAST: &str = "us-east-1";
const WEST: &str = "us-west-2";

fn document(alias: &str) -> String {
    format!(
        r#"<lexicon xmlns="http://www.w3.org/2005/01/pronunciation-lexicon" version="1.0" alphabet="ipa" xml:lang="en"><lexeme><grapheme>X</grapheme><alias>{alias}</alias></lexeme></lexicon>"#
    )
}
fn initialize(db: Connection) -> Connection {
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db
}

#[test]
fn replacement_preserves_one_row_and_listing_uses_name_order() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("state.sqlite");
    let mut db = initialize(Connection::open(&path).unwrap());
    let tx = db.transaction().unwrap();
    let original = document("old");
    let next = document("テスト").replace("\"en\"", "\"ja-JP\"");
    put(&tx, EAST, "Zulu", &original, 1).unwrap();
    put(&tx, EAST, "Alpha", &original, 2).unwrap();
    put(&tx, EAST, "Zulu", &next, 3).unwrap();
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(&path).unwrap();
    let rows = list(&db, EAST, "").unwrap();
    assert_eq!(rows.len(), 2);
    assert_eq!(rows[0].0, "Alpha");
    assert_eq!(rows[1].0, "Zulu");
    assert_eq!(
        rows[1].1,
        Attributes {
            alphabet: "ipa".into(),
            language: "ja-JP".into(),
            lexemes: 1,
            size: next.chars().count() as i64,
            modified_ms: 3
        }
    );
    assert_eq!(get(&db, EAST, "Zulu").unwrap(), (next, rows[1].1.clone()));
    assert_eq!(
        arn(EAST, "000000000000", "Zulu"),
        "arn:aws:polly:us-east-1:000000000000:lexicon/Zulu"
    );
    assert!(matches!(
        list(&db, EAST, "invalid"),
        Err(Error::Rejected("InvalidNextTokenException", _))
    ));
    let tx = db.transaction().unwrap();
    delete(&tx, EAST, "Alpha").unwrap();
    assert!(matches!(
        delete(&tx, EAST, "Alpha"),
        Err(Error::Rejected("LexiconNotFoundException", _))
    ));
    assert!(matches!(
        get(&tx, EAST, "Alpha"),
        Err(Error::Rejected("LexiconNotFoundException", _))
    ));
    tx.rollback().unwrap();
    assert_eq!(list(&db, EAST, "").unwrap(), rows);
    let tx = db.transaction().unwrap();
    delete(&tx, EAST, "Alpha").unwrap();
    delete(&tx, EAST, "Zulu").unwrap();
    tx.commit().unwrap();
    drop(db);
    assert!(
        list(&Connection::open(&path).unwrap(), EAST, "")
            .unwrap()
            .is_empty()
    );
}

#[test]
fn rejected_replacements_leave_the_dictionary_intact() {
    let mut db = initialize(Connection::open_in_memory().unwrap());
    let tx = db.transaction().unwrap();
    let original = format!("\u{feff}{}", document(&"é".repeat(100)));
    put(&tx, EAST, "Keep", &original, 1).unwrap();
    let before = get(&tx, EAST, "Keep").unwrap();
    for (bad, code) in [
        (
            document("x").replace("\"en\"", "\"xx-XX\""),
            "UnsupportedPlsLanguageException",
        ),
        (
            document("x").replace("ipa", "bad"),
            "UnsupportedPlsAlphabetException",
        ),
        (document("x") + &document("y"), "InvalidLexiconException"),
        (document("x") + "tail", "InvalidLexiconException"),
        (
            document("x").replace("xml:lang", "lang"),
            "InvalidLexiconException",
        ),
        (document("<b/>"), "InvalidLexiconException"),
        (
            document("x").replace("<grapheme>X</grapheme>", ""),
            "InvalidLexiconException",
        ),
        (
            document(&"é".repeat(101)),
            "MaxLexemeLengthExceededException",
        ),
        ("x".repeat(40001), "LexiconSizeExceededException"),
    ] {
        assert!(
            matches!(put(&tx,EAST,"Keep",&bad,2),Err(Error::Rejected(actual,_)) if actual==code)
        );
        assert_eq!(get(&tx, EAST, "Keep").unwrap(), before);
    }
    let mut exact = document("x");
    exact.push_str(&" ".repeat(40000 - exact.len()));
    put(&tx, EAST, "Edge", &exact, 3).unwrap();
    assert_eq!(get(&tx, EAST, "Edge").unwrap().1.size, 40000);
}

#[test]
fn quota_allows_replacement_and_is_regional() {
    let mut db = initialize(Connection::open_in_memory().unwrap());
    let tx = db.transaction().unwrap();
    let content = document("test");
    for n in 0..100 {
        put(&tx, EAST, &format!("Dict{n}"), &content, n).unwrap();
    }
    assert!(matches!(
        put(&tx, EAST, "Extra", &content, 100),
        Err(Error::Rejected("MaxLexiconsNumberExceededException", _))
    ));
    put(&tx, EAST, "Dict0", &content, 101).unwrap();
    put(&tx, WEST, "Dict0", &content, 102).unwrap();
    assert_eq!(get(&tx, EAST, "Dict0").unwrap().1.modified_ms, 101);
    assert_eq!(get(&tx, WEST, "Dict0").unwrap().1.modified_ms, 102);
    assert_eq!(list(&tx, EAST, "").unwrap().len(), 100);
}

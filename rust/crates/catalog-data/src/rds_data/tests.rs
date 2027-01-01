use super::{
    engine::{Parameters, Record, Table},
    parse::{Column, Statement, Value, statement},
};

fn column(name: &str, kind: &str, primary: bool) -> Column {
    Column {
        name: name.into(),
        kind: kind.into(),
        size: 0,
        not_null: primary,
        primary,
    }
}

fn message(text: &str) -> String {
    statement(text).unwrap_err().fault.message
}

#[test]
fn refusals_name_the_token_that_does_not_fit() {
    assert_eq!(message("SELECT"), "syntax error at end of input");
    assert_eq!(message("SELECT 'a'"), "syntax error at or near 'a'");
    assert_eq!(
        message("SELECT a FROM t OR 1"),
        "syntax error at or near \"OR\""
    );
    assert_eq!(
        message("SELECT \u{7f}"),
        "syntax error at or near \"\\x7f\""
    );
    assert_eq!(message("SELECT 'a''"), "unterminated quoted string");
    assert_eq!(
        message("DROP TABLE t; DROP TABLE t"),
        "Multi-statements aren't supported."
    );
    assert_eq!(
        message("INSERT INTO t VALUES (-9223372036854775809)"),
        "integer -9223372036854775809 is out of range for type bigint"
    );
    assert!(statement("insert into T values (-9223372036854775808, 'it''s');").is_ok());
}

/// The stored columns are read by both releases, so their text is fixed.
#[test]
fn columns_keep_their_stored_form() {
    let Ok(Statement::Create { columns, .. }) =
        statement("CREATE TABLE t (id INT PRIMARY KEY, name VARCHAR(5) NOT NULL, note TEXT)")
    else {
        panic!("a CREATE TABLE");
    };
    assert_eq!(
        serde_json::to_string(&columns).unwrap(),
        r#"[{"name":"id","type":"BIGINT","notNull":true,"primary":true},{"name":"name","type":"VARCHAR","size":5,"notNull":true},{"name":"note","type":"TEXT"}]"#
    );
}

#[test]
fn a_table_is_bounded_and_keeps_its_key() {
    let rows = (1..=999)
        .map(|id| Record {
            id,
            values: vec![Value::Integer(id)],
        })
        .collect();
    let table = Table {
        name: "t",
        columns: vec![column("id", "BIGINT", true)],
        next: i64::MAX,
        rows,
    };
    let insert = |text: &str| {
        let Ok(Statement::Insert { columns, rows, .. }) = statement(text) else {
            panic!("an INSERT");
        };
        table.insert(columns.as_deref(), &rows, &Parameters::new())
    };
    assert_eq!(
        insert("INSERT INTO t VALUES (1000)").unwrap()[0].id,
        i64::MAX
    );
    assert_eq!(
        insert("INSERT INTO t VALUES (7)")
            .unwrap_err()
            .fault
            .message,
        "duplicate key value violates unique constraint on column id"
    );
    assert_eq!(
        insert("INSERT INTO t VALUES (1000), (1001)")
            .unwrap_err()
            .fault
            .message,
        "a table holds at most 1000 rows in the simulator"
    );
}

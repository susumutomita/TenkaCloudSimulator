//! Most expressions are examples of the AWS IoT SQL reference. What a message
//! makes of a rule is seen by no API, so these vectors hold what it is.
use super::*;
use time::OffsetDateTime;

fn zero() -> impl tenka_sim_aws_catalog::generate::Entropy {
    |bytes: &mut [u8]| {
        bytes.fill(0);
        Ok(())
    }
}

fn source(payload: &[u8], v2016: bool) -> Source<'_> {
    Source {
        payload,
        topic: "a/b",
        client: "sensor",
        account: "000000000000",
        now: OffsetDateTime::UNIX_EPOCH + time::Duration::seconds(1),
        v2016,
    }
}

const READING: &str = r#"{"color":{"red":255,"green":0},"temperature":27.50,"n":10.0,"s":"40","list":[1,2,3],"big":12345678901234567890,"value":7,"no":null}"#;

#[test]
fn statements_select_what_the_reference_documents() {
    let twice = (0..5).fold("x".to_owned(), |x, _| format!("concat({x}, {x})"));
    let large = format!(r#"{{"x":["{}"]}}"#, "a".repeat(60_000));
    let huge = format!(
        r#"{{"x":1e400,"y":2e400,"s":"1.{}"}}"#,
        "0".repeat(number::LENGTH)
    );
    let deep = format!("{}{}", "[".repeat(10_000), "]".repeat(10_000));
    for (selected, payload, expected) in [
        ("*, 15 AS speed", r#"{"x":1}"#, r#"{"speed":15,"x":1}"#),
        ("*, 15 AS speed", "", r#"{"speed":15}"#),
        ("*, 15 AS speed", "no JSON", "error"),
        ("* AS message", r#"{"x":1}"#, r#"{"message":{"x":1}}"#),
        (
            "color.red AS color.r, temperature, gone",
            READING,
            r#"{"color":{"r":255},"temperature":27.50}"#,
        ),
        (
            "*, 1 AS a.b, 2 AS a.c.d",
            r#"{"a":{"b":0,"e":3}}"#,
            r#"{"a":{"b":1,"c":{"d":2},"e":3}}"#,
        ),
        ("VALUE color.green", READING, "0"),
        ("value", READING, r#"{"value":7}"#),
        ("VALUE gone", READING, ""),
        (
            "big + 1 AS big, 7 / 2 AS i, 7 / 2.5 AS d, -7 % 4 AS m, s * 2 AS s, 1 / 0 AS z, 'a' + 1 AS t",
            READING,
            r#"{"big":12345678901234567891,"d":2.8,"i":3,"m":-3,"s":80,"t":"a1"}"#,
        ),
        (
            "2 + 3 * 4 - 1 AS a, (2 + 3) * 4 AS b, n / 4 AS c",
            READING,
            r#"{"a":13,"b":20,"c":2}"#,
        ),
        (
            "topic(2) AS d, topic() AS t, topic(9) AS x, clientid() AS c, timestamp() AS ts, accountid() AS a",
            READING,
            r#"{"a":"000000000000","c":"sensor","d":"b","t":"a/b","ts":1000}"#,
        ),
        ("encode(*, 'base64') AS data", "Hi", r#"{"data":"SGk="}"#),
        (
            "decode(p, 'base64').t AS t, decode('SG\nl=', 'base64') AS s, decode('%', 'base64') AS n",
            r#"{"p":"eyJ0IjoyfQ=="}"#,
            r#"{"n":null,"s":"Hi","t":2}"#,
        ),
        (
            "get(list, 1) AS a, get(list, 9) AS b, get('abc', 1) AS c, get(color, 'red') AS d",
            READING,
            r#"{"a":2,"c":"b","d":255}"#,
        ),
        (
            "substring('012345', 2.7, 4) AS a, substring('012345', -3) AS b, length('hi') AS c, isNull(no) AS d, isUndefined(no) AS e",
            READING,
            r#"{"a":"23","b":"012345","c":2,"d":true,"e":false}"#,
        ),
        (
            "concat('a', 1) AS a, concat(list, 4) AS b, upper('é') + trim(' x ') AS c, round(-1.5) AS d, floor(1.9) AS e, abs(-4) AS f",
            READING,
            r#"{"a":"a1","b":[1,2,3,4],"c":"Éx","d":-2,"e":1,"f":4}"#,
        ),
        (
            "99999999999999999999999999999999999 * 99999999999999999999999999999999999 AS a, 1e308 * 10.5 AS b, 0.1 + 0.2 AS c, 1e21 * 1.5 AS d",
            "{}",
            r#"{"c":0.30000000000000004,"d":1.5e+21}"#,
        ),
        (
            "'<' + x AS x",
            r#"{"x":"&\u2028\u0001"}"#,
            r#"{"x":"<&\u2028\u0001"}"#,
        ),
        ("x * 1 AS n, s * 1 AS s", &huge, "{}"),
        (
            "newuuid() AS id",
            "{}",
            r#"{"id":"00000000-0000-4000-8000-000000000000"}"#,
        ),
        (&format!("{twice} AS x"), &large, "error"),
        (
            &format!(
                "replace('{}', '', '{}') AS x",
                "a".repeat(2000),
                "b".repeat(2000)
            ),
            "{}",
            "error",
        ),
        ("VALUE *", &deep, "refused"),
        ("VALUE decode(encode(*, 'base64'), 'base64')", &deep, &deep),
        (
            "VALUE decode(encode(*, 'base64'), 'base64') = 1",
            &deep,
            "false",
        ),
    ] {
        let sql = format!("SELECT {selected} FROM 'a/b'");
        let Ok(statement) = Statement::parse(&sql, V2016) else {
            assert_eq!(expected, "refused", "{sql:.120}");
            continue;
        };
        let mut entropy = zero();
        let mut eval = Eval::new(source(payload.as_bytes(), true), &mut entropy);
        let out = match eval.select(&statement) {
            Ok(Some(out)) => String::from_utf8(out).unwrap(),
            Ok(None) => "skipped".into(),
            Err(_) => "error".into(),
        };
        assert_eq!(out, expected, "{sql:.120}");
    }
}

#[test]
fn only_a_true_condition_selects() {
    for (condition, expected) in [
        ("temperature > 27 AND NOT color.red < s", true),
        ("gone > 27 OR true", false),
        ("s = 40", false),
        ("gone <> 40", false),
        ("40 <> gone", false),
        ("big <> big", false),
        ("n = 10 AND list = list AND color = color", true),
        ("s <> 40 AND no <> no AND list = list", false),
        ("'TrUe'", true),
        ("NOT 'fal\u{17f}e'", true),
        ("1", false),
    ] {
        let sql = format!("SELECT * FROM 'a/b' WHERE {condition}");
        let statement = Statement::parse(&sql, V2016).unwrap();
        let mut entropy = zero();
        let mut eval = Eval::new(source(READING.as_bytes(), true), &mut entropy);
        let selected = eval.select(&statement).unwrap();
        assert_eq!(selected.is_some(), expected, "{condition}");
    }
    let bytes = b"\xff\x00";
    let mut entropy = zero();
    let statement = Statement::parse("SELECT * FROM 'a'", V2015).unwrap();
    let out = Eval::new(source(bytes, false), &mut entropy).select(&statement);
    assert_eq!(out.unwrap().unwrap(), bytes);
}

#[test]
fn what_cannot_run_is_refused() {
    let nested = format!("SELECT {}1{} AS x FROM 'a'", "(".repeat(40), ")".repeat(40));
    let long = format!("SELECT 1{} AS x FROM 'a'", "+1".repeat(300));
    for sql in [
        "",
        "SELECT",
        "SELECT * FROM a",
        "SELECT * FROM 'a/#/b'",
        "SELECT * FROM '$aws/things/x/shadow/update'",
        "SELECT 1 FROM 'a'",
        "SELECT a.b + 1 FROM 'a'",
        "SELECT CASE a WHEN 1 THEN 2 END AS x FROM 'a'",
        "SELECT (SELECT VALUE a FROM b) AS x FROM 'a'",
        "SELECT * FROM 'a' WHERE 1 IN [1]",
        "SELECT {'a': 1} AS x FROM 'a'",
        "SELECT aws_lambda('x', *) AS x FROM 'a'",
        "SELECT topic(1, 2) AS x FROM 'a'",
        "SELECT decode(a, 'proto') AS x FROM 'a'",
        "SET @a = 1 SELECT @a FROM 'a'",
        "SELECT * FROM 'a' LIMIT 1",
        "SELECT * FROM 'a' WHERE topic(",
        &nested,
        &long,
    ] {
        assert!(Statement::parse(sql, V2016).is_err(), "{sql:.80}");
    }
    assert!(Statement::parse("SELECT length('a') AS n FROM 'a'", V2015).is_err());
    for text in ["${", "${a", "${a b}", "${}"] {
        assert!(template(text, V2016, None).is_err(), "{text}");
    }
}

#[test]
fn templates_take_their_values_from_the_message() {
    let mut entropy = zero();
    let mut eval = Eval::new(source(br#"{"id":"a"}"#, false), &mut entropy);
    let mut replaced = |text: &str| template(text, V2015, Some(&mut eval));
    assert_eq!(
        replaced("dev/${upper(id)}/${gone}${1 + 1}").unwrap(),
        "dev/A/2"
    );
    assert!(replaced(&"a".repeat(PARAMETER + 1)).is_err());
}

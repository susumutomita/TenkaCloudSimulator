use super::*;
use serde_json::json;
use std::time::Duration;
use tenka_sim_core::Task;
use tenka_sim_rules::aws::deflate::{Level, compress};
struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(11);
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

fn properties() -> Value {
    json!({"Runtime":"python3.12","Role":"arn:aws:iam::000000000000:role/executor","Handler":"index.handler","Code":{"ZipFile":"def handler(event, context):\n    return None\n"}})
}
fn function(p: &Value) -> Result<Function> {
    compile(&Fixture, "us-east-1", "Demo", "s1", "Role", p)
}
#[test]
fn stack_zip_and_editor() {
    let mut f = function(&properties()).unwrap();
    assert_eq!(f.name, "Demo-Role-4797df200678ab95");
    assert_eq!(f.modified, "1970-01-01T00:00:00.123+0000");
    assert_eq!(f.timeout, 3);
    assert_eq!(f.code.len(), 181);
    assert_eq!(
        crate::sdk::digest_text(&f.code),
        "3334bc49e20e5ee8d3de8e87ec4e2734fb3f2ae0dc8c9ae21fa10153775ac627"
    );
    assert_eq!(saved(&f).unwrap().0, "index.py");
    let original = f.code.clone();
    assert_eq!(
        edit(&Fixture, &mut f, br#"{"Source":"x","RevisionId":"stale"}"#)
            .unwrap_err()
            .0,
        "PreconditionFailedException"
    );
    assert_eq!(f.code, original);
    f.revision = "before".into();
    let edited = edit(
        &Fixture,
        &mut f,
        br#"{"Source":"print(2)","RevisionId":"before"}"#,
    )
    .unwrap();
    assert_eq!(edited, "print(2)");
    assert_eq!(saved(&f).unwrap().1, edited);
    assert_eq!(f.revision, "0b".repeat(16));
}
#[test]
fn bounded_dynamic_blocks_are_readable() {
    let source = "a".repeat(1_048_500);
    let data = compress(source.as_bytes(), Level::Archive);
    assert_eq!(
        crate::sdk::digest_text(&data),
        "24949927dc4bd9ed104f30d4ff6865709c397a345bca5556c0250df52b3cff49"
    );
    let mut f = function(&properties()).unwrap();
    let input = json!({"Source":source,"RevisionId":f.revision});
    edit(&Fixture, &mut f, input.to_string().as_bytes()).unwrap();
    assert_eq!(saved(&f).unwrap().1, source);
}
/// Go forgets half of its window at once, so a match that far back is not always there.
#[test]
fn a_distant_match_is_found_only_where_go_has_it() {
    let mut state = 1_u32;
    let noise = core::iter::repeat_with(|| {
        state = state.wrapping_mul(1_103_515_245).wrapping_add(12_345) & 0x7fff_ffff;
        (state >> 16) as u8
    });
    let source = noise.take(32_700).collect::<Vec<_>>().repeat(5);
    for level in [Level::Archive, Level::Default] {
        assert_eq!(
            crate::sdk::digest_text(&compress(&source, level)),
            "5c6a01bb40fdecd78e358e3a7526bb5d11fee7ec9fd980861257f962be27f2e5"
        );
    }
}
#[test]
fn rejects_unsupported_stack_values() {
    for (key, value, reason) in [
        ("Timeout", json!("61"), "Timeout must be 1–60 seconds."),
        (
            "Environment",
            json!({"Variables":{"a":"x"}}),
            "Invalid function environment key/value.",
        ),
        (
            "LoggingConfig",
            json!({"LogFormat":"JSON"}),
            "LoggingConfig requires a valid LogGroup, and the LogFormat Text.",
        ),
        (
            "Tags",
            json!([{"Key":"a","Value":"x"},{"Key":"a","Value":"y"}]),
            "Invalid or duplicate function tag.",
        ),
        (
            "Code",
            json!({"ZipFile":""}),
            "Inline Python source must be 1–256 KiB.",
        ),
    ] {
        let mut p = properties();
        p[key] = value;
        let err = function(&p).unwrap_err();
        assert_eq!((err.0, err.1.as_str()), ("ValidationError", reason));
    }
}

#[test]
fn encoding_cookie_and_duplicate_fields() {
    for line in [
        "# coding: utf8",
        "\u{feff}# coding: UTF_8",
        "\n# coding:u8",
        "x=1\n# coding:latin1",
        "#\n#\n# coding:latin-1",
    ] {
        assert!(editable(line));
    }
    for line in [
        "# coding: latin-1",
        "\u{feff}# coding: utf8",
        "# first\r# coding: latin-1",
        "# first\r\n# coding=cp1252",
    ] {
        assert!(!editable(line));
    }
    for (body, reason) in [
        (
            r#"{"Source":"","Source":"x"}"#,
            "Duplicate source fields are unsupported.",
        ),
        (
            r#"{"Source":null}"#,
            "Source and RevisionId must be strings.",
        ),
        (r#"{"Source":"x","RevisionId":"r""#, "EOF"),
        (
            r#"{"Source":"x","RevisionId":"r"}{}"#,
            "Supply Source and the current RevisionId in one JSON object.",
        ),
    ] {
        assert_eq!(wire::input(body.as_bytes()).unwrap_err(), reason);
    }
}

#[test]
fn invalid_numeric_tokens_precede_the_string_type_check() {
    for (value, reason) in [
        ("-}", "invalid character '}' in numeric literal"),
        ("- ", "invalid character ' ' in numeric literal"),
        (
            "1.}",
            "invalid character '}' after decimal point in numeric literal",
        ),
        (
            "-0.1e+}",
            "invalid character '}' in exponent of numeric literal",
        ),
        ("1E", "unexpected EOF"),
        ("-", "unexpected EOF"),
        ("2.", "unexpected EOF"),
        (
            "1e999}",
            "json: cannot unmarshal number 1e999 into Go value of type float64",
        ),
        ("1e-999}", "Source and RevisionId must be strings."),
        ("01}", "Source and RevisionId must be strings."),
        ("-0.2E+12}", "Source and RevisionId must be strings."),
    ] {
        let body = format!(r#"{{"Source":{value}"#);
        assert_eq!(wire::input(body.as_bytes()).unwrap_err(), reason, "{value}");
    }
}

#[test]
fn bad_string_token_reports_first_invalid_byte() {
    for (body, reason) in [
        (
            r#"{"Source":"\u00Q0"}"#,
            r"invalid character 'Q' in \u hexadecimal character escape",
        ),
        (
            r#"{"Source":"\u"}"#,
            r#"invalid character '"' in \u hexadecimal character escape"#,
        ),
        (r#"{"Source":"\u123"#, "unexpected EOF"),
        (
            r#"{"RevisionId":"\uD800\u0p"}"#,
            r"invalid character 'p' in \u hexadecimal character escape",
        ),
        (
            r#"{"So\u0!ce":""}"#,
            r"invalid character '!' in \u hexadecimal character escape",
        ),
        (
            r#"{"Source":"\q"}"#,
            r"invalid character 'q' in string escape code",
        ),
        (
            "{\"Source\":\"\x00\"}",
            r"invalid character '\x00' in string literal",
        ),
        (
            "{\"Source\":\"\n\"}",
            r"invalid character '\n' in string literal",
        ),
    ] {
        assert_eq!(wire::input(body.as_bytes()).unwrap_err(), reason, "{body}");
    }
    let (source, _) = wire::input(br#"{"Source":"\\u0Q\uD83D\uDE00","RevisionId":"id"}"#).unwrap();
    assert_eq!(source, r"\u0Q😀");
}

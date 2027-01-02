use super::*;

fn refusal(access: &Access, line: &str) -> Option<String> {
    let args: Vec<_> = line
        .split_whitespace()
        .map(|s| s.as_bytes().to_vec())
        .collect();
    access.refuses(
        command::get(&command::lower(&args[0])).unwrap(),
        &args,
        || false,
    )
}

#[test]
fn ordered_grants_and_key_rules() {
    let access =
        Access::parse("off ON allcommands -@write +MSET allkeys resetkeys ~A* ~B* &*").unwrap();
    assert!(access.on);
    assert_eq!(refusal(&access, "GET A"), None);
    assert_eq!(refusal(&access, "MSET A a B b"), None);
    assert_eq!(
        refusal(&access, "MSET A a b b").as_deref(),
        Some("NOPERM No permissions to access a key")
    );
    assert_eq!(
        refusal(&access, "SET A a").as_deref(),
        Some("NOPERM this user has no permissions to run the 'set' command")
    );
    let access = Access::parse("on +@all nocommands +ping +@geo -other resetchannels").unwrap();
    assert_eq!(refusal(&access, "ping"), None);
    assert!(refusal(&access, "get abc").is_some());
    assert!(Access::parse("on off allchannels").is_ok_and(|a| !a.on));
    assert_eq!(refusal(&Access::full(), "rename first second"), None);
}

#[test]
fn unsupported_rules_are_reported_in_original_case() {
    for rule in ["+@Other", "-command|info", "invalid", "あ"] {
        assert_eq!(
            Access::parse(rule).unwrap_err(),
            format!("the simulator does not evaluate the access rule \"{rule}\"")
        );
    }
}

#[test]
fn byte_patterns_cover_ranges_escapes_and_empty_keys() {
    for (pattern, key, expected) in [
        ("*", "", true),
        ("**", "", false),
        ("", "", true),
        ("?[z-a][^x]", "0ab", true),
        ("[^x]", "x", false),
        ("[A-]", "Z", true),
        (r"[\]]", "]", true),
        (r"\?\*", "?*", true),
        ("\\", "\\", true),
        ("a*b*c", "ab_bb_c", true),
        ("a*b*c", "ab_bb_d", false),
        ("?", "é", false),
        ("??", "é", true),
    ] {
        assert_eq!(
            Matcher::new(pattern.as_bytes()).matches(key.as_bytes(), || false),
            expected,
            "{pattern:?} {key:?}"
        );
    }
    assert!(Matcher::new(b"[\xff]").matches(b"\xff", || false));
}

#[test]
fn cumulative_glob_work_checks_the_deadline_after_4096_steps() {
    let mut matcher = Matcher::new(b"?");
    for _ in 0..2048 {
        assert!(matcher.matches(b"x", || panic!()));
    }
    assert!(!matcher.matches(b"x", || true));
}

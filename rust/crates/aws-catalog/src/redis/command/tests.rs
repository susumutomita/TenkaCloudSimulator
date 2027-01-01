use super::*;

fn args(text: &str) -> Vec<Vec<u8>> {
    text.split_whitespace()
        .map(|s| s.as_bytes().to_vec())
        .collect()
}

#[test]
fn declarations_are_sorted_complete_and_consistent() {
    assert_eq!(COMMANDS.len(), 94);
    assert!(COMMANDS.windows(2).all(|pair| pair[0].name < pair[1].name));
    for c in COMMANDS {
        assert_eq!(get(c.name), Some(c));
        let fixed = c.arity.abs();
        assert!(c.first < fixed && c.last < fixed);
        assert!(c.first == 0 || c.step > 0);
        assert!(
            c.categories
                .iter()
                .all(|cat| super::super::access::CATEGORIES.contains(cat))
        );
        assert!(c.takes(fixed as usize));
        assert!(!c.takes(fixed as usize - 1));
        assert_eq!(c.takes(fixed as usize + 1), c.arity < 0);
        assert_eq!(c.open, matches!(c.name, "auth" | "hello" | "quit"));
        assert_eq!(c.direct, c.open || matches!(c.name, "exec" | "discard"));
        assert_eq!(c.outside.is_empty(), !matches!(c.name, "multi" | "watch"));
    }
    assert!(
        matches!(arity(&args("GeT")),Reply::Error(s) if s=="ERR wrong number of arguments for 'get' command")
    );
}

#[test]
fn positions_and_info_preserve_category_order_and_unknown_entries() {
    let pair = [b"a".as_slice(), b"b".as_slice()];
    for (name, line) in [
        ("rename", "rename a b"),
        ("watch", "watch a b"),
        ("mset", "mset a x b y"),
    ] {
        assert_eq!(get(name).unwrap().keys(&args(line)), pair);
    }
    assert!(get("keys").unwrap().keys(&args("keys *")).is_empty());
    assert!(matches!(list(&args("command count")), Reply::Integer(94)));
    assert!(matches!(list(&args("command info")),Reply::Array(v) if v.len()==94));
    assert!(matches!(list(&args("command count x")), Reply::Error(_)));
    let Reply::Array(items) = list(&args("COMMAND INFO GET unknown")) else {
        panic!()
    };
    let [Reply::Array(fields), Reply::NoneArray] = items.as_slice() else {
        panic!()
    };
    let [
        Reply::Bulk(name),
        Reply::Integer(2),
        Reply::Set(flags),
        Reply::Integer(1),
        Reply::Integer(1),
        Reply::Integer(1),
        Reply::Set(categories),
        Reply::Set(_),
        Reply::Set(_),
        Reply::Array(_),
    ] = fields.as_slice()
    else {
        panic!()
    };
    assert_eq!(name, b"get");
    assert!(
        matches!(flags.as_slice(),[Reply::Status(r),Reply::Status(f)] if r=="readonly" && f=="fast")
    );
    assert!(
        matches!(categories.as_slice(),[Reply::Status(r),Reply::Status(s),Reply::Status(f)] if r=="@read" && s=="@string" && f=="@fast")
    );
}

#[test]
fn integers_and_sums_preserve_missing_vs_empty_and_overflow() {
    for text in ["+1", "-0", "01", "1 ", "", "9223372036854775808"] {
        assert_eq!(int(text.as_bytes()), None);
    }
    for n in [i64::MIN, -1, 0, i64::MAX] {
        assert_eq!(int(n.to_string().as_bytes()), Some(n));
    }
    assert_eq!(sum(None, 9, "invalid").ok(), Some(9));
    assert!(matches!(sum(Some(b""),1,"invalid"),Err(Reply::Error(e)) if e=="invalid"));
    for (n, delta) in [(i64::MIN, -1), (i64::MAX, 1)] {
        assert!(
            matches!(sum(Some(n.to_string().as_bytes()),delta,"invalid"),Err(Reply::Error(e)) if e=="ERR increment or decrement would overflow")
        );
    }
}

#[test]
fn range_is_inclusive_and_negative_indices_count_from_end() {
    assert_eq!(range(b"-7", b"-2", 5).ok(), Some(0..4));
    assert_eq!(range(b"0", b"-6", 5).ok(), Some(0..0));
    assert_eq!(range(b"1", b"9", 5).ok(), Some(1..5));
    assert_eq!(range(b"0", b"-1", 0).ok(), Some(0..0));
    assert_eq!(size(i64::MAX), i32::MAX as usize);
    assert!(matches!(range(b"+1",b"3",5),Err(Reply::Error(e)) if e==NOT_INTEGER));
}

#[test]
fn float_only_accepts_explicit_infinity_or_finite_decimal() {
    for text in ["NaN", "1e999", "1_2", "0x1p2", " 1", "1 "] {
        assert!(float(text.as_bytes()).is_none());
    }
    assert_eq!(float(b"-INF"), Some(f64::NEG_INFINITY));
    assert_eq!(float(b"+Infinity"), Some(f64::INFINITY));
    assert_eq!(float(b"-.2e+1"), Some(-2.0));
}

#[test]
fn go_replaces_each_truncated_byte_separately() {
    assert_eq!(lower(b"AB\xe2\x82"), "ab��");
}

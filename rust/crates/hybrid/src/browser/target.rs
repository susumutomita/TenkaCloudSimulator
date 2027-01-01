//! The path of a request as it is and as net/url reads it.
use percent_encoding::{AsciiSet, CONTROLS, percent_decode_str, utf8_percent_encode};

/// What net/url leaves in a path is unreserved or one of `$&+,/:;=@`.
const PATH: &AsciiSet = &CONTROLS
    .add(b' ')
    .add(b'!')
    .add(b'"')
    .add(b'#')
    .add(b'%')
    .add(b'\'')
    .add(b'(')
    .add(b')')
    .add(b'*')
    .add(b'<')
    .add(b'>')
    .add(b'?')
    .add(b'[')
    .add(b'\\')
    .add(b']')
    .add(b'^')
    .add(b'`')
    .add(b'{')
    .add(b'|')
    .add(b'}');

/// Whether two digits follow each percent sign.
pub fn escapes(path: &str) -> bool {
    path.split('%').skip(1).all(|rest| {
        rest.as_bytes()
            .get(..2)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    })
}

/// The path without its escapes. Nothing if an escape is wrong or if it is not text.
pub fn decoded(path: &str) -> Option<String> {
    let text = percent_decode_str(path).decode_utf8().ok()?;
    escapes(path).then(|| text.into_owned())
}

/// Whether everybody writes this path in the same way (Go: URL.RawPath is empty).
pub fn ordinary(raw: &str, decoded: &str) -> bool {
    utf8_percent_encode(decoded, PATH).to_string() == raw
}

/// The path without repeated separators and dot segments (Go: path.Clean).
pub fn clean(path: &str) -> String {
    let mut parts: Vec<&str> = Vec::new();
    for part in path.split('/') {
        match part {
            "" | "." => {}
            ".." => {
                parts.pop();
            }
            part => parts.push(part),
        }
    }
    format!("/{}", parts.join("/"))
}

/// Whether a path is absolute and names one resource in one way only.
pub fn plain(raw: &str, decoded: &str) -> bool {
    let bare = |path: &str| path.strip_suffix('/').unwrap_or(path).to_owned();
    ordinary(raw, decoded)
        && decoded.starts_with('/')
        && bare(decoded) == bare(&clean(decoded))
        && !decoded.contains(['\\', '%', '\r', '\n', '\0'])
}

#[test]
fn only_one_way_to_write_a_path_is_plain() {
    for (raw, want) in [
        ("/", true),
        ("/a/b@c+d", true),
        ("/a/", true),
        ("/a%20b", true),
        ("/a//b", false),
        ("/a/../b", false),
        ("/a%2Fb", false),
        ("/%61", false),
        ("/a%25b", false),
        ("/a*", false),
    ] {
        assert_eq!(plain(raw, &decoded(raw).unwrap()), want, "{raw}");
    }
    assert!(decoded("/%zz").is_none() && decoded("/%ff").is_none());
}

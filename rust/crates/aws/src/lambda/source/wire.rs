//! Local editor JSON is an ordered token stream. Unknown and repeated
//! field names must be rejected before reading the corresponding value.
use crate::parameters::wire::normalize;

const REQUEST: &str = "Supply Source and the current RevisionId in one JSON object.";
const STRINGS: &str = "Source and RevisionId must be strings.";
type Result<T> = std::result::Result<T, String>;
struct Reader<'a>(&'a [u8]);

fn invalid(b: u8, where_: &str) -> String {
    let shown = match b {
        b'"' => String::from("'\"'"),
        7 => r"'\a'".into(),
        8 => r"'\b'".into(),
        11 => r"'\v'".into(),
        12 => r"'\f'".into(),
        0..=6 | 14..=31 | 127 => format!(r"'\x{b:02x}'"),
        128..=160 | 173 => format!(r"'\u{b:04x}'"),
        _ => format!("{:?}", char::from(b)),
    };
    format!("invalid character {shown}{where_}")
}

// Token reports the first bad byte, even in a truncated Unicode escape.
// Serde may instead locate the error at the end of the four hex digits.
fn string_error(raw: &[u8]) -> String {
    let mut bytes = raw[1..].iter().copied();
    while let Some(b) = bytes.next() {
        match b {
            b'"' => break,
            b'\\' => match bytes.next() {
                Some(b'u') => {
                    for _ in 0..4 {
                        let Some(digit) = bytes.next() else {
                            return "unexpected EOF".into();
                        };
                        if !digit.is_ascii_hexdigit() {
                            return invalid(digit, r" in \u hexadecimal character escape");
                        }
                    }
                }
                Some(b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't') => {}
                Some(c) => return invalid(c, " in string escape code"),
                None => break,
            },
            0..32 => return invalid(b, " in string literal"),
            _ => {}
        }
    }
    "unexpected EOF".into()
}

// A numeric token must parse as a float64 before the editor can reject
// it as a non-string. Leading zero ends the integer part of the token.
fn check_number(raw: &[u8]) -> Result<()> {
    fn digits(raw: &[u8], i: &mut usize, context: &str) -> Result<()> {
        let first = *raw.get(*i).ok_or("unexpected EOF")?;
        if !first.is_ascii_digit() {
            return Err(invalid(first, context));
        }
        while raw.get(*i).is_some_and(u8::is_ascii_digit) {
            *i += 1;
        }
        Ok(())
    }
    let mut i = usize::from(raw[0] == b'-');
    if raw.get(i) == Some(&b'0') {
        i += 1;
    } else {
        digits(raw, &mut i, " in numeric literal")?;
    }
    if raw.get(i) == Some(&b'.') {
        i += 1;
        digits(raw, &mut i, " after decimal point in numeric literal")?;
    }
    if matches!(raw.get(i), Some(b'E' | b'e')) {
        i += 1;
        if matches!(raw.get(i), Some(b'+' | b'-')) {
            i += 1;
        }
        digits(raw, &mut i, " in exponent of numeric literal")?;
    }
    let token = std::str::from_utf8(&raw[..i]).expect("ASCII number");
    if !token.parse::<f64>().is_ok_and(f64::is_finite) {
        return Err(format!(
            "json: cannot unmarshal number {token} into Go value of type float64"
        ));
    }
    Ok(())
}
impl Reader<'_> {
    fn next(&mut self) -> Result<u8> {
        while matches!(self.0.first(), Some(b' ' | b'\r' | b'\n' | b'\t')) {
            self.0 = &self.0[1..];
        }
        self.0.first().copied().ok_or_else(|| "EOF".into())
    }
    fn take(&mut self, expected: u8, context: &str) -> Result<()> {
        let c = self.next()?;
        if c != expected {
            return Err(invalid(c, context));
        }
        self.0 = &self.0[1..];
        Ok(())
    }
    fn string(&mut self) -> Result<String> {
        let mut reader = serde_json::Deserializer::from_slice(self.0).into_iter::<String>();
        let value = reader
            .next()
            .ok_or("EOF")?
            .map_err(|_| string_error(self.0))?;
        self.0 = &self.0[reader.byte_offset()..];
        Ok(value)
    }
    fn value(&mut self) -> Result<String> {
        let b = self.next()?;
        if b == b'"' {
            return self.string();
        }
        if matches!(b, b'n' | b't' | b'f') {
            let literal = match b {
                b'n' => "null",
                b't' => "true",
                _ => "false",
            };
            for (i, expected) in literal.bytes().enumerate() {
                let actual = *self.0.get(i).ok_or("unexpected EOF")?;
                if actual != expected {
                    return Err(invalid(
                        actual,
                        &format!(
                            " in literal {literal} (expecting '{}')",
                            char::from(expected)
                        ),
                    ));
                }
            }
        } else if matches!(b, b'-' | b'0'..=b'9') {
            check_number(self.0)?;
        } else if !matches!(b, b'[' | b'{') {
            return Err(invalid(b, " looking for beginning of value"));
        }
        Err(STRINGS.into())
    }
}

pub(super) fn input(raw: &[u8]) -> Result<(String, String)> {
    if raw.len() > super::MAX_BODY || std::str::from_utf8(raw).is_err() {
        return Err("Use a bounded UTF-8 source request.".into());
    }
    let data = normalize(raw);
    let mut r = Reader(&data);
    r.take(b'{', "")
        .map_err(|_| "Use a source request object.")?;
    let (mut source, mut revision) = (None, None);
    while r.next()? != b'}' {
        let first = source.is_none() && revision.is_none();
        if !first {
            r.take(b',', " after object key:value pair")?;
        }
        let b = r.next()?;
        if b != b'"' {
            return Err(invalid(
                b,
                if first {
                    ""
                } else {
                    " looking for beginning of object key string"
                },
            ));
        }
        let field = match r.string()?.as_str() {
            "Source" => &mut source,
            "RevisionId" => &mut revision,
            _ => return Err("Only Source and RevisionId are supported.".into()),
        };
        if field.is_some() {
            return Err("Duplicate source fields are unsupported.".into());
        }
        r.take(b':', " after object key")?;
        *field = Some(r.value()?);
    }
    r.take(b'}', "")?;
    if r.next().is_ok() {
        return Err(REQUEST.into());
    }
    Ok((
        source.ok_or(REQUEST)?,
        revision
            .filter(|v| (1..=128).contains(&v.len()))
            .ok_or(REQUEST)?,
    ))
}

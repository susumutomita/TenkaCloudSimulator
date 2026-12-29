//! Local editor JSON is an ordered token stream. Unknown and repeated
//! field names must be rejected before reading the corresponding value.
use crate::parameters::wire::normalize;

const REQUEST: &str = "Supply Source and the current RevisionId in one JSON object.";
const STRINGS: &str = "Source and RevisionId must be strings.";
type Result<T> = std::result::Result<T, String>;
struct Reader<'a>(&'a [u8]);

fn invalid(b: u8, where_: &str) -> String {
    let shown = match b {
        b'"' => String::from("'\\\"'"),
        _ => format!("{:?}", char::from(b)),
    };
    format!("invalid character {shown}{where_}")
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
        let value = reader.next().ok_or("EOF")?.map_err(|e| {
            if e.is_eof() {
                return "unexpected EOF".into();
            }
            let b = self
                .0
                .get(e.column().saturating_sub(1))
                .copied()
                .unwrap_or_default();
            let context = if e.to_string().contains("invalid escape") {
                " in string escape code"
            } else {
                " in string literal"
            };
            invalid(b, context)
        })?;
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
        } else if !matches!(b, b'[' | b'{' | b'-' | b'0'..=b'9') {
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

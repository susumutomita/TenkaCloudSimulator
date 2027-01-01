//! Texts.
use super::{
    super::{
        Value,
        ground::{Ground, NODE},
        regex::Span,
        value::{MAX_STRING, R, fits, memory_error, quoted, quoted_char, type_error, value_error},
    },
    Defined,
    Run::{Plain, Texts},
    data::bytes_of,
};
use std::collections::BTreeMap;

pub const ALL: &[Defined] = &[
    ("text.decode", "data ? charset", Plain(decode)),
    ("text.encode", "text ? charset", Plain(encode)),
    (
        "text.find_all",
        "source substr",
        Texts(|ground, a| {
            let found = places(ground, a[0], a[1])?;
            let mut count = Count::new(a[0]);
            ground.list(found.iter().map(|m| count.up_to(m.from)).collect())
        }),
    ),
    (
        "text.replace_all",
        "source substr repl",
        Texts(|ground, a| replaced(a[0], &places(ground, a[0], a[1])?, a[2])),
    ),
    (
        "text.find_all_regex",
        "source regexp",
        Texts(|ground, a| {
            let mut count = Count::new(a[0]);
            let (mut items, mut size) = (Vec::new(), 0);
            for m in ground.search(a[0], a[1], usize::MAX)? {
                let item = Value::map(BTreeMap::from([
                    ("index".into(), count.up_to(m.from)),
                    ("match".into(), Value::text(&a[0][m.from..m.to])),
                ]))?;
                size += item.size();
                fits(size, 0)?;
                ground.charge(10 * NODE)?;
                items.push(item);
            }
            ground.list(items)
        }),
    ),
    (
        "text.match_regex",
        "source regexp",
        Texts(|ground, a| Ok(Value::Bool(!ground.search(a[0], a[1], 1)?.is_empty()))),
    ),
    (
        "text.replace_all_regex",
        "source regexp repl",
        Texts(|ground, a| replaced(a[0], &ground.search(a[0], a[1], usize::MAX)?, a[2])),
    ),
    (
        "text.split",
        "source separator",
        Texts(|ground, a| {
            if a[1].is_empty() {
                return value_error("The separator must not be an empty string");
            }
            let (mut items, mut last) = (Vec::new(), 0);
            for m in places(ground, a[0], a[1])? {
                items.push(Value::text(&a[0][last..m.from]));
                last = m.to;
            }
            items.push(Value::text(&a[0][last..]));
            ground.list(items)
        }),
    ),
    ("text.substring", "source start end", Plain(substring)),
    (
        "text.to_lower",
        "source",
        Texts(|_, a| Value::string(a[0].chars().map(lower).collect::<String>())),
    ),
    (
        "text.to_upper",
        "source",
        Texts(|_, a| Value::string(a[0].chars().map(upper).collect::<String>())),
    ),
    ("text.url_decode", "source", Texts(|_, a| from_url(a[0]))),
    (
        "text.url_encode",
        "source",
        Texts(|_, a| to_url(a[0], "%20")),
    ),
    (
        "text.url_encode_plus",
        "source",
        Texts(|_, a| to_url(a[0], "+")),
    ),
];

/// Counts the characters before ever later places of a text.
struct Count<'a> {
    text: &'a str,
    last: usize,
    characters: usize,
}
impl<'a> Count<'a> {
    fn new(text: &'a str) -> Self {
        Self {
            text,
            last: 0,
            characters: 0,
        }
    }
    fn up_to(&mut self, at: usize) -> Value {
        self.characters += self.text[self.last..at].chars().count();
        self.last = at;
        Value::Int(self.characters as i64)
    }
}

/// The one character that is a letter in small. Some have more in the whole
/// rules of Unicode, which the service does not follow.
fn lower(c: char) -> char {
    if c == '\u{130}' {
        return 'i';
    }
    c.to_lowercase().next().unwrap_or(c)
}
fn upper(c: char) -> char {
    let mut all = c.to_uppercase();
    match (all.next(), all.next()) {
        (Some(one), None) => one,
        // These have one large letter for a pair.
        _ => match u32::from(c) {
            code @ 0x1F80..=0x1FAF => char::from_u32(code | 8).unwrap_or(c),
            code @ (0x1FB3 | 0x1FC3 | 0x1FF3) => char::from_u32(code + 9).unwrap_or(c),
            _ => c,
        },
    }
}

/// Reads UTF-8, with one sign in the place of bytes that are none.
fn lossy(bytes: &[u8]) -> String {
    let mut text = String::with_capacity(bytes.len());
    let mut broken = false;
    for chunk in bytes.utf8_chunks() {
        broken &= chunk.valid().is_empty();
        text += chunk.valid();
        if !chunk.invalid().is_empty() && !broken {
            text.push('\u{FFFD}');
            broken = true;
        }
    }
    text
}

fn decode(ground: &Ground<'_>, a: &[Value]) -> R<Value> {
    let data = bytes_of(ground, &a[0])?;
    let Some(highest) = charset(&a[1])? else {
        return Value::string(lossy(data));
    };
    let character = |b: &u8| {
        if *b > highest {
            '\u{FFFD}'
        } else {
            char::from(*b)
        }
    };
    Value::string(data.iter().map(character).collect::<String>())
}

fn encode(ground: &Ground<'_>, a: &[Value]) -> R<Value> {
    let Value::Text(text) = &a[0] else {
        let kind = a[0].kind();
        return type_error(format!("The text must be a string; got: {kind}"));
    };
    let highest = charset(&a[1])?;
    ground.charge(NODE + 8 * text.len())?;
    let Some(highest) = highest else {
        return Ok(Value::Bytes(text.as_bytes().into()));
    };
    let mut data = Vec::with_capacity(text.len());
    for c in text.chars() {
        match u8::try_from(c) {
            Ok(b) if b <= highest => data.push(b),
            _ => {
                let c = quoted_char(c);
                return value_error(format!("The charset does not have the character {c}"));
            }
        }
    }
    Ok(Value::Bytes(data.into()))
}

/// The highest character of a charset that has a byte for each one. None is for
/// UTF-8.
fn charset(v: &Value) -> R<Option<u8>> {
    let name: &str = match v {
        Value::Text(name) => name,
        Value::Null => "",
        v => {
            let kind = v.kind();
            return type_error(format!("The charset must be a string; got: {kind}"));
        }
    };
    match name.chars().map(upper).collect::<String>().as_str() {
        "" | "UTF-8" | "UTF8" => Ok(None),
        "US-ASCII" | "ASCII" => Ok(Some(0x7F)),
        "ISO-8859-1" | "LATIN1" => Ok(Some(0xFF)),
        _ => value_error(format!(
            "The simulator does not support the charset {}. It has UTF-8, US-ASCII and ISO-8859-1",
            quoted(name, 40)
        )),
    }
}

/// Finds where one text stands in another, one place after another. The search
/// of Knuth, Morris and Pratt reads each text once, whatever they are.
fn places(ground: &Ground<'_>, text: &str, part: &str) -> R<Vec<Span>> {
    ground.charge(16 * (text.len() + part.len()))?;
    if part.is_empty() {
        // It stands before every character and at the end.
        let starts = text.char_indices().map(|(at, _)| at);
        let all = starts.chain([text.len()]);
        return Ok(all.map(|at| Span { from: at, to: at }).collect());
    }
    if part.len() > text.len() {
        return Ok(Vec::new());
    }
    let (text, part) = (text.as_bytes(), part.as_bytes());
    // The length of the longest start of part that ends at each of its bytes.
    let mut starts = vec![0; part.len()];
    let follow = |starts: &[usize], mut same: usize, c: u8| {
        while same > 0 && c != part[same] {
            same = starts[same - 1];
        }
        same + usize::from(c == part[same])
    };
    for i in 1..part.len() {
        starts[i] = follow(&starts, starts[i - 1], part[i]);
    }
    let (mut found, mut same) = (Vec::new(), 0);
    for (i, c) in text.iter().enumerate() {
        same = follow(&starts, same, *c);
        if same == part.len() {
            found.push(Span {
                from: i + 1 - part.len(),
                to: i + 1,
            });
            same = 0;
        }
    }
    Ok(found)
}

/// The text with another one in the place of each span.
fn replaced(text: &str, found: &[Span], by: &str) -> R<Value> {
    let gone: usize = found.iter().map(|m| m.to - m.from).sum();
    if text.len() - gone + found.len() * by.len() > MAX_STRING {
        return memory_error(format!(
            "The string is larger than the limit of {MAX_STRING} bytes"
        ));
    }
    let (mut out, mut last) = (String::new(), 0);
    for m in found {
        out += &text[last..m.from];
        out += by;
        last = m.to;
    }
    Ok(Value::text(&(out + &text[last..])))
}

fn substring(ground: &Ground<'_>, a: &[Value]) -> R<Value> {
    let (Value::Text(text), Value::Int(start), Value::Int(end)) = (&a[0], &a[1], &a[2]) else {
        return type_error(format!(
            "text.substring takes a string and two integers; got: {}, {} and {}",
            a[0].kind(),
            a[1].kind(),
            a[2].kind()
        ));
    };
    ground.charge(NODE + 8 * text.len())?;
    let count = text.chars().count() as i64;
    let clamp = |i: i64| {
        let i = if i < 0 { i.max(-count) + count } else { i };
        i.min(count) as usize
    };
    let (from, to) = (clamp(*start), clamp(*end));
    let part = text.chars().skip(from).take(to.saturating_sub(from));
    Ok(Value::text(&part.collect::<String>()))
}

fn from_url(text: &str) -> R<Value> {
    let mut bytes = Vec::with_capacity(text.len());
    let mut rest = text.bytes();
    while let Some(b) = rest.next() {
        bytes.push(match b {
            b'+' => b' ',
            b'%' => {
                let mut digit = || char::from(rest.next()?).to_digit(16);
                let (Some(high), Some(low)) = (digit(), digit()) else {
                    return value_error(
                        "The text has a % that no two hexadecimal characters follow",
                    );
                };
                (high * 16 + low) as u8
            }
            b => b,
        });
    }
    Value::string(lossy(&bytes))
}

fn to_url(text: &str, space: &str) -> R<Value> {
    let mut out = String::with_capacity(text.len());
    for b in text.bytes() {
        match b {
            b' ' => out += space,
            b'-' | b'_' | b'.' | b'0'..=b'9' | b'a'..=b'z' | b'A'..=b'Z' => {
                out.push(char::from(b));
            }
            b => out += &format!("%{b:02X}"),
        }
    }
    Value::string(out)
}

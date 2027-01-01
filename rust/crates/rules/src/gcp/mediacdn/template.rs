//! Path templates. An operator begins a path segment, and ** is the last one.
use super::check::encoded;
use alloc::{string::String, vec::Vec};
use core::ops::Range;

enum Piece {
    Byte(u8),
    /// One or more bytes of one segment.
    Segment,
    /// Any bytes.
    Rest,
    Open(usize),
    Close(usize),
}

pub struct Template {
    pieces: Vec<Piece>,
    names: Vec<String>,
}

fn is_variable(name: &str) -> bool {
    name.len() <= 64
        && name.starts_with(|c: char| c.is_ascii_alphabetic())
        && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
}

impl Template {
    /// The refusal completes a sentence that begins with the path of the member.
    pub fn new(text: &str) -> Result<Self, &'static str> {
        let bytes = text.as_bytes();
        if bytes.len() > 255 || bytes.first() != Some(&b'/') {
            return Err("must begin with / and have at most 255 characters.");
        }
        let mut pieces = Vec::from([Piece::Byte(b'/')]);
        let mut names: Vec<String> = Vec::new();
        let (mut operators, mut last, mut open, mut begins) = (0, false, None, true);
        let mut i = 1;
        while i < bytes.len() {
            match bytes[i] {
                b'*' => {
                    if !begins || last {
                        return Err(
                            "can have * and ** only at the beginning of a path segment, and ** only as the last operator.",
                        );
                    }
                    operators += 1;
                    begins = false;
                    if bytes.get(i + 1) == Some(&b'*') {
                        last = true;
                        i += 1;
                        pieces.push(Piece::Rest);
                    } else {
                        pieces.push(Piece::Segment);
                    }
                }
                b'{' => {
                    let end = bytes[i..].iter().position(|b| *b == b'}');
                    let inside = end.and_then(|end| text.get(i + 1..i + end));
                    let Some(inside) = inside.filter(|_| open.is_none() && begins && !last) else {
                        return Err(
                            "can have variables in the form {name} or {name=PATTERN}, at the beginning of a path segment and before **.",
                        );
                    };
                    let (name, pattern) = match inside.split_once('=') {
                        Some((name, _)) => (name, true),
                        None => (inside, false),
                    };
                    if !is_variable(name) || names.iter().any(|known| known == name) {
                        return Err(
                            "must give each variable its own name of letters, digits and underscores that begins with a letter.",
                        );
                    }
                    let at = names.len();
                    names.push(name.into());
                    pieces.push(Piece::Open(at));
                    i += name.len() + 1;
                    if pattern {
                        open = Some(at);
                    } else {
                        operators += 1;
                        begins = false;
                        pieces.extend([Piece::Segment, Piece::Close(at)]);
                    }
                }
                b'}' if open.is_some() => {
                    pieces.extend(open.take().map(Piece::Close));
                    begins = false;
                }
                byte if encoded(byte) => {
                    return Err(
                        "must be a path as it is written in a URL, with the operators *, **, {name} and {name=PATTERN}.",
                    );
                }
                byte => {
                    begins = byte == b'/';
                    pieces.push(Piece::Byte(byte));
                }
            }
            i += 1;
        }
        if operators > 10 || open.is_some() {
            return Err("can have at most 10 operators.");
        }
        Ok(Self { pieces, names })
    }

    pub fn names(&self) -> impl Iterator<Item = &str> {
        self.names.iter().map(String::as_str)
    }

    /// The text of each variable, None for a path that does not match. Every
    /// operator has one possible length: the text after it in the segment, or
    /// after ** in the path, is literal.
    pub fn captures<'a>(&self, path: &'a str) -> Option<Vec<(&str, &'a str)>> {
        let bytes = path.as_bytes();
        let mut found: Vec<(&str, &str)> = self.names().map(|name| (name, "")).collect();
        let mut starts = alloc::vec![0; found.len()];
        let mut at = 0;
        for (i, piece) in self.pieces.iter().enumerate() {
            let after = &self.pieces[i + 1..];
            match *piece {
                Piece::Byte(byte) => {
                    if bytes.get(at) != Some(&byte) {
                        return None;
                    }
                    at += 1;
                }
                Piece::Segment => {
                    let rest = bytes.get(at..)?;
                    let length = rest.iter().position(|b| *b == b'/').unwrap_or(rest.len());
                    let segment = after.iter().take_while(|p| !matches!(p, Piece::Byte(b'/')));
                    let length = length.checked_sub(literal(segment))?;
                    if length == 0 {
                        return None;
                    }
                    at += length;
                }
                Piece::Rest => {
                    at += bytes.get(at..)?.len().checked_sub(literal(after.iter()))?;
                }
                Piece::Open(name) => starts[name] = at,
                Piece::Close(name) => found[name].1 = path.get(starts[name]..at)?,
            }
        }
        (at == bytes.len()).then_some(found)
    }
}

fn literal<'a>(pieces: impl Iterator<Item = &'a Piece>) -> usize {
    pieces.filter(|p| matches!(p, Piece::Byte(_))).count()
}

/// Where the variables {name} of a text are, with their braces.
pub fn variables(text: &str) -> Vec<Range<usize>> {
    let (mut out, mut open) = (Vec::new(), None);
    for (i, c) in text.char_indices() {
        match c {
            '{' => open = Some(i),
            '}' => out.extend(open.take().map(|start| start..i + 1)),
            _ => {}
        }
    }
    out
}

/// A text with the value of each variable, which is asked for with its braces.
pub fn fill(text: &str, value: impl Fn(&str) -> String) -> String {
    let (mut out, mut from) = (String::new(), 0);
    for at in variables(text) {
        out.push_str(&text[from..at.start]);
        out.push_str(&value(&text[at.clone()]));
        from = at.end;
    }
    out.push_str(&text[from..]);
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_operator_takes_what_the_literal_text_leaves() {
        let captured = |template: &str, path: &str| {
            let values = Template::new(template).unwrap();
            let values = values.captures(path)?;
            Some(
                values
                    .iter()
                    .map(|(_, v)| String::from(*v))
                    .collect::<Vec<_>>(),
            )
        };
        assert_eq!(
            captured("/{a}/x-y/{b=*/s/*.ts}/{c=**}.m", "/1/x-y/2/s/.3.ts/4/5.m").unwrap(),
            ["1", "2/s/.3.ts", "4/5"]
        );
        assert_eq!(captured("/{a=}/**", "//").unwrap(), [""]);
        for (template, path) in [
            ("/*", "/"),
            ("/*", "/a/b"),
            ("/*.ts", "/.ts"),
            ("/**.ts", "/a.tsx"),
            ("/a", "/b"),
            ("/{a}/b", "/a/b/"),
        ] {
            assert!(captured(template, path).is_none(), "{template} {path}");
        }
        for wrong in [
            "", "a", "/a*", "/**/*", "/{a}/{a}", "/{1}", "/{a", "/a}", "/{a=*", "/ ",
        ] {
            assert!(Template::new(wrong).is_err(), "{wrong}");
        }
    }
}

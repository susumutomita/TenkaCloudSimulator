//! The multipart/form-data body of an upload, read as Go's mime/multipart does.
//! Only a form with its last boundary counts.
use super::files::{FILE_BYTES, Upload};
use super::request::{decode, quote, text};
use super::*;
use std::borrow::Cow;
use tenka_sim_wire::local::{content_type, parameters};

/// The room for the parts of an upload beside its file.
pub(super) const FORM_BYTES: usize = FILE_BYTES + (64 << 10);
/// Go's readers look for the end of a line in this much.
const LINE: usize = 4096;
const HEADERS: usize = 10_000;

/// A fixed list keeps the name of a file that was sent without one independent
/// of the MIME tables of the host.
const EXTENSIONS: &[(&str, &str)] = &[
    ("text/plain", ".txt"),
    ("text/html", ".html"),
    ("text/csv", ".csv"),
    ("application/json", ".json"),
    ("application/pdf", ".pdf"),
    ("image/png", ".png"),
    ("image/jpeg", ".jpg"),
    ("image/gif", ".gif"),
    ("image/webp", ".webp"),
];

pub(super) fn malformed() -> Error {
    invalid("The request body is malformed or incomplete.")
}

struct Part<'a> {
    name: Vec<u8>,
    file: Vec<u8>,
    kind: Vec<u8>,
    content: Result<Cow<'a, [u8]>>,
}

struct Form<'a> {
    data: &'a [u8],
    at: usize,
    /// The body goes on behind the data, which ends at the limit.
    over: bool,
    /// "\r\n--boundary", or "\n--boundary" when the first line ends like that.
    delimiter: Vec<u8>,
    newline: usize,
    parts: usize,
}

fn blanks(bytes: &[u8]) -> &[u8] {
    &bytes[bytes
        .iter()
        .take_while(|b| matches!(b, b' ' | b'\t'))
        .count()..]
}

fn trim(bytes: &[u8]) -> &[u8] {
    let start = blanks(bytes);
    let end = start.iter().rposition(|b| !matches!(b, b' ' | b'\t'));
    &start[..end.map_or(0, |at| at + 1)]
}

impl<'a> Form<'a> {
    fn ended(&self) -> Error {
        if self.over {
            too_large(FORM_BYTES)
        } else {
            malformed()
        }
    }

    fn rest(&self) -> &'a [u8] {
        &self.data[self.at..]
    }

    fn line(&mut self) -> Result<&'a [u8]> {
        let rest = self.rest();
        let window = &rest[..rest.len().min(LINE)];
        let Some(end) = window.iter().position(|b| *b == b'\n') else {
            return Err(if window.len() == LINE {
                malformed()
            } else {
                self.ended()
            });
        };
        self.at += end + 1;
        Ok(&window[..=end])
    }

    /// A header line of any length without its end.
    fn header_line(&mut self) -> Result<&'a [u8]> {
        let rest = self.rest();
        let end = rest
            .iter()
            .position(|b| *b == b'\n')
            .ok_or_else(|| self.ended())?;
        self.at += end + 1;
        Ok(rest[..end].strip_suffix(b"\r").unwrap_or(&rest[..end]))
    }

    /// The first value of each header that matters, by its lower-case name.
    fn headers(&mut self) -> Result<BTreeMap<String, Vec<u8>>> {
        let mut found = BTreeMap::new();
        if matches!(self.rest().first(), Some(b' ' | b'\t')) {
            self.header_line()?;
            return Err(malformed());
        }
        for count in 0.. {
            let line = self.header_line()?;
            if line.is_empty() {
                break;
            }
            if !line.contains(&b':') {
                return Err(malformed());
            }
            let mut field = trim(line).to_vec();
            while matches!(self.rest().first(), Some(b' ' | b'\t')) {
                self.at = self.data.len() - blanks(self.rest()).len();
                field.push(b' ');
                field.extend_from_slice(trim(self.header_line()?));
            }
            let colon = field
                .iter()
                .position(|b| *b == b':')
                .ok_or_else(malformed)?;
            let (name, value) = (&field[..colon], &field[colon + 1..]);
            let token = |b: &u8| b.is_ascii_alphanumeric() || b"!#$%&'*+-.^_`|~ ".contains(b);
            if name.is_empty()
                || !name.iter().all(token)
                || value.iter().any(|b| b.is_ascii_control() && *b != b'\t')
                || count == HEADERS
            {
                return Err(malformed());
            }
            found
                .entry(text(name).to_ascii_lowercase())
                .or_insert_with(|| blanks(value).to_vec());
        }
        Ok(found)
    }

    fn next(&mut self) -> Result<Option<Part<'a>>> {
        let mut expected = false;
        loop {
            let line = self.line()?;
            let newline = &self.delimiter[..self.newline];
            if let Some(rest) = line.strip_prefix(&self.delimiter[self.newline..]) {
                let end = blanks(rest);
                if self.parts == 0 && end == b"\n" && self.newline == 2 {
                    self.delimiter.remove(0);
                    self.newline = 1;
                }
                if end == &self.delimiter[..self.newline] {
                    self.parts += 1;
                    return self.part().map(Some);
                }
                let last = rest.strip_prefix(b"--").map(blanks);
                if last == Some(&self.delimiter[..self.newline]) {
                    return Ok(None);
                }
            } else if !expected && self.parts > 0 && line == newline {
                expected = true;
                continue;
            }
            if expected || self.parts > 0 {
                return Err(malformed());
            }
        }
    }

    fn part(&mut self) -> Result<Part<'a>> {
        let mut headers = self.headers()?;
        let mut header = |name: &str| headers.remove(name).unwrap_or_default();
        let (name, file) = disposition(&header("content-disposition"));
        let encoding = header("content-transfer-encoding");
        let (raw, end) = self.content();
        let content = if encoding.eq_ignore_ascii_case(b"quoted-printable") {
            quoted_printable(raw, end).map(Cow::Owned)
        } else if raw.len() > FILE_BYTES {
            // Nothing behind the limit of a file is read.
            Ok(Cow::Borrowed(&raw[..=FILE_BYTES]))
        } else {
            end.map_or(Ok(Cow::Borrowed(raw)), Err)
        };
        Ok(Part {
            name,
            file,
            kind: header("content-type"),
            content,
        })
    }

    /// The bytes of a part, and the error that came instead of its boundary.
    fn content(&mut self) -> (&'a [u8], Option<Error>) {
        let rest = self.rest();
        let closes = |after: &[u8]| {
            matches!(
                after,
                [] | [b' ' | b'\t' | b'\r' | b'\n', ..] | [b'-', b'-', ..]
            )
        };
        // A part without content may lack the newline before the boundary.
        if rest
            .strip_prefix(&self.delimiter[self.newline..])
            .is_some_and(closes)
        {
            return (&rest[..0], None);
        }
        let mut from = 0;
        while let Some(at) = find(&rest[from..], &self.delimiter) {
            let after = from + at + self.delimiter.len();
            if closes(&rest[after..]) {
                self.at += from + at;
                return (&rest[..from + at], None);
            }
            from = after;
        }
        self.at = self.data.len();
        // What can still become a boundary is not content.
        let open = rest.iter().rposition(|b| *b == self.delimiter[0]);
        let end = open.filter(|at| self.delimiter.starts_with(&rest[*at..]));
        (&rest[..end.unwrap_or(rest.len())], Some(self.ended()))
    }
}

fn find(data: &[u8], wanted: &[u8]) -> Option<usize> {
    data.windows(wanted.len()).position(|w| w == wanted)
}

/// The name of a form field and of its file. A name that is given twice with
/// different values leaves both empty.
fn disposition(value: &[u8]) -> (Vec<u8>, Vec<u8>) {
    let Some((kind, all)) = parameters(value).filter(|(kind, _)| !kind.is_empty()) else {
        return Default::default();
    };
    let single = |key: &str| {
        let mut values = all.iter().filter(|(k, _)| k == key).map(|(_, v)| v);
        let first = values.next();
        values.all(|v| Some(v) == first).then_some(first)
    };
    let (Some(name), Some(plain), Some(extended)) =
        (single("name"), single("filename"), single("filename*"))
    else {
        return Default::default();
    };
    let name = name.filter(|_| kind == "form-data").cloned();
    let file = extended
        .and_then(|v| extended_value(v))
        .or_else(|| plain.cloned());
    (name.unwrap_or_default(), base(file.unwrap_or_default()))
}

/// RFC 2231: charset'language'value with percent escapes.
fn extended_value(value: &[u8]) -> Option<Vec<u8>> {
    let mut parts = value.splitn(3, |b| *b == b'\'');
    let (charset, _, rest) = (parts.next()?, parts.next()?, parts.next()?);
    (charset.eq_ignore_ascii_case(b"utf-8") || charset.eq_ignore_ascii_case(b"us-ascii"))
        .then(|| decode(rest, false))?
}

/// The last element of a path: a form must not say where a file was.
fn base(mut path: Vec<u8>) -> Vec<u8> {
    let given = !path.is_empty();
    while path.last() == Some(&b'/') {
        path.pop();
    }
    if path.is_empty() && given {
        return b"/".to_vec();
    }
    let start = path.iter().rposition(|b| *b == b'/').map_or(0, |at| at + 1);
    path.split_off(start)
}

/// Decodes like mime/quotedprintable: a soft break may lack its CR, and an equals
/// sign without two digits stays as it is.
fn quoted_printable(mut raw: &[u8], mut end: Option<Error>) -> Result<Vec<u8>> {
    let mut out = Vec::new();
    while !raw.is_empty() {
        let window = &raw[..raw.len().min(LINE)];
        let length = match window.iter().position(|b| *b == b'\n') {
            Some(at) => at + 1,
            None if window.len() == LINE => {
                end = Some(malformed());
                LINE
            }
            None => window.len(),
        };
        let (whole, rest) = raw.split_at(length);
        raw = if whole.ends_with(b"\n") { rest } else { &[] };
        let blank = |b: &u8| matches!(b, b'\n' | b'\r' | b' ' | b'\t');
        let kept = whole.iter().rposition(|b| !blank(b)).map_or(0, |at| at + 1);
        let (line, tail) = whole.split_at(kept);
        let mut line = line.to_vec();
        if line.last() == Some(&b'=') {
            line.pop();
            let tail = blanks(tail);
            let last = tail.is_empty() && !line.is_empty() && raw.is_empty() && end.is_none();
            if !tail.starts_with(b"\n") && !tail.starts_with(b"\r\n") && !last {
                (raw, end) = (&[], Some(malformed()));
            }
        } else if whole.ends_with(b"\r\n") {
            line.extend_from_slice(b"\r\n");
        } else if whole.ends_with(b"\n") {
            line.push(b'\n');
        }
        let mut bytes = line.as_slice();
        while let [first, tail @ ..] = bytes {
            if out.len() > FILE_BYTES {
                return Ok(out);
            }
            let digit = |at: usize| tail.get(at).and_then(|b| char::from(*b).to_digit(16));
            bytes = tail;
            out.push(match (first, digit(0), digit(1)) {
                (b'=', Some(high), Some(low)) => {
                    bytes = &tail[2..];
                    (high << 4 | low) as u8
                }
                (b'=', ..) if matches!(tail.first(), None | Some(b'\r' | b'\n')) => {
                    return Err(malformed());
                }
                (b'\t' | b'\r' | b'\n' | b' '..=b'~' | 0x80.., ..) => *first,
                _ => return Err(malformed()),
            });
        }
    }
    if out.len() > FILE_BYTES {
        return Ok(out);
    }
    end.map_or(Ok(out), Err)
}

/// The name and the type to keep for a file.
fn described(name: &[u8], kind: &[u8], content: &[u8]) -> Result<(String, String)> {
    let short = kind.len() <= 255;
    let kind = match kind {
        [] => sniff::content_type(content).to_owned(),
        given => text(given),
    };
    let media = content_type(&kind)
        .filter(|_| short)
        .ok_or_else(|| invalid("The Content-Type of the file is not valid."))?
        .0;
    let name = if name.is_empty() {
        let known = EXTENSIONS.iter().find(|(kind, _)| *kind == media);
        Ok(format!("unnamed{}", known.map_or("", |(_, end)| end)))
    } else {
        String::from_utf8(name.to_vec())
    };
    let forbidden = |c: char| c < ' ' || r#"<>:"|?*\/"#.contains(c);
    name.ok()
        .filter(|name| name.chars().count() <= 500 && !name.contains(forbidden))
        .map(|name| (name, kind))
        .ok_or_else(|| {
            invalid(r#"A file name has at most 500 characters, without control characters and < > : " | ? * \ /."#)
        })
}

/// The boundary of a form. Other parameters need only be well-formed.
fn boundary(media: &[u8]) -> Option<Vec<u8>> {
    let (kind, all) = parameters(media)?;
    let mut values = all
        .iter()
        .filter(|(key, _)| key == "boundary")
        .map(|(_, v)| v);
    let first = values.next()?;
    (matches!(kind.as_str(), "multipart/form-data" | "multipart/mixed")
        && values.all(|v| v == first))
    .then(|| first.clone())
}

pub(super) fn upload(media: &[u8], body: &[u8]) -> Result<Upload> {
    let boundary =
        boundary(media).ok_or_else(|| invalid("Send the file as multipart/form-data."))?;
    if boundary.is_empty() {
        return Err(malformed());
    }
    let over = body.len() > FORM_BYTES;
    let mut data = body[..body.len().min(FORM_BYTES)].to_vec();
    if !over {
        // The last boundary may lack its newline.
        data.extend_from_slice(b"\r\n");
    }
    let mut form = Form {
        data: &data,
        at: 0,
        over,
        delimiter: [b"\r\n--", boundary.as_slice()].concat(),
        newline: 2,
        parts: 0,
    };
    let mut seen = Vec::new();
    let (mut file, mut seconds) = (None, None);
    while let Some(part) = form.next()? {
        let name = part.name;
        if seen.contains(&name) {
            return Err(invalid(format!(
                "The form field {} is repeated.",
                quote(&name)
            )));
        }
        let content = part.content?;
        match name.as_slice() {
            b"file" => {
                if content.len() > FILE_BYTES {
                    return Err(too_large(FILE_BYTES));
                }
                let (name, kind) = described(&part.file, &part.kind, &content)?;
                file = Some((name, kind, content.into_owned()));
            }
            b"expires_in_seconds" => {
                let given = std::str::from_utf8(&content).ok();
                seconds = Some(
                    given
                        .and_then(|s| s.parse::<i64>().ok())
                        .filter(|n| (3600..=7_776_000).contains(n))
                        .ok_or_else(|| {
                            invalid("expires_in_seconds must be an integer from 3600 to 7776000.")
                        })?,
                );
            }
            _ => {
                return Err(invalid(format!(
                    "The form field {} is not supported.",
                    quote(&name)
                )));
            }
        }
        seen.push(name);
    }
    let (filename, mime, content) =
        file.ok_or_else(|| invalid("The form field file is required."))?;
    Ok(Upload {
        filename,
        mime,
        content,
        seconds,
    })
}

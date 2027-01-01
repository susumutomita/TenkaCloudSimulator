//! The parts of a multipart body, one after another (RFC 2046). A line of the
//! data that only begins like a delimiter stays data.

/// The longest line between the parts.
const LINE: usize = 4096;

pub struct Parts<'a> {
    rest: &'a [u8],
    /// Two dashes and the boundary.
    delimiter: Vec<u8>,
    /// How the first delimiter line ends, and so all others.
    newline: &'static [u8],
    begun: bool,
}

pub struct Part<'a> {
    headers: Vec<(String, String)>,
    pub data: &'a [u8],
    /// Whether a delimiter follows. Without one the body was cut off.
    pub complete: bool,
}

/// The next part, the end, or a body that has no form.
pub enum Next<'a> {
    Part(Part<'a>),
    End,
    Broken,
}

fn blank(b: &u8) -> bool {
    matches!(b, b' ' | b'\t')
}

fn trim(line: &[u8]) -> &[u8] {
    let start = line.iter().position(|b| !blank(b)).unwrap_or(line.len());
    let end = line
        .iter()
        .rposition(|b| !blank(b))
        .map_or(start, |i| i + 1);
    &line[start..end]
}

/// A line without its end, and what comes after it.
fn line(rest: &[u8]) -> Option<(&[u8], &[u8])> {
    let end = rest.iter().position(|b| *b == b'\n')?;
    let line = &rest[..end];
    Some((line.strip_suffix(b"\r").unwrap_or(line), &rest[end + 1..]))
}

impl<'a> Parts<'a> {
    pub fn new(body: &'a [u8], boundary: &[u8]) -> Self {
        Self {
            rest: body,
            delimiter: [b"--", boundary].concat(),
            newline: b"\r\n",
            begun: false,
        }
    }

    pub fn next(&mut self) -> Next<'a> {
        let mut separated = false;
        loop {
            let end = self.rest.iter().take(LINE).position(|b| *b == b'\n');
            if end.is_none() && self.rest.len() >= LINE {
                return Next::Broken;
            }
            let (line, rest) = self.rest.split_at(end.map_or(self.rest.len(), |i| i + 1));
            let tail = line.strip_prefix(self.delimiter.as_slice());
            let skip = |tail: &'a [u8]| &tail[tail.iter().take_while(|b| blank(b)).count()..];
            if let Some(last) = tail.and_then(|tail| tail.strip_prefix(b"--")).map(skip)
                && (last.is_empty() || last == self.newline)
            {
                return Next::End;
            }
            if end.is_none() {
                return Next::Broken;
            }
            self.rest = rest;
            if let Some(tail) = tail.map(skip) {
                if !self.begun && tail == b"\n" {
                    self.newline = b"\n";
                }
                if tail == self.newline {
                    self.begun = true;
                    return self.part().map_or(Next::Broken, Next::Part);
                }
            }
            // What comes before the first delimiter belongs to no part. After a part
            // only the end of its last line may come.
            if self.begun && (separated || line != self.newline) {
                return Next::Broken;
            }
            separated = self.begun;
        }
    }

    fn part(&mut self) -> Option<Part<'a>> {
        let headers = self.headers()?;
        // The data ends before the line end of the next delimiter.
        let ends = |tail: &[u8]| match tail {
            [] | [b' ' | b'\t' | b'\r' | b'\n', ..] => true,
            [b'-', after @ ..] => after.first() == Some(&b'-'),
            _ => false,
        };
        let marked = [self.newline, &self.delimiter].concat();
        let end = if self
            .rest
            .strip_prefix(self.delimiter.as_slice())
            .is_some_and(ends)
        {
            Some(0)
        } else {
            self.rest
                .windows(marked.len())
                .enumerate()
                .find_map(|(i, w)| (w == marked && ends(&self.rest[i + w.len()..])).then_some(i))
        };
        // What may be the begin of a delimiter is no data yet when a body is cut off.
        let cut = || {
            let last = self.rest.iter().rposition(|b| *b == marked[0]);
            last.filter(|i| marked.starts_with(&self.rest[*i..]))
                .unwrap_or(self.rest.len())
        };
        let (data, rest) = self.rest.split_at(end.unwrap_or_else(cut));
        self.rest = rest;
        Some(Part {
            headers,
            data,
            complete: end.is_some(),
        })
    }

    fn headers(&mut self) -> Option<Vec<(String, String)>> {
        let mut out = vec![];
        if self.rest.first().is_some_and(blank) {
            return None;
        }
        loop {
            let (first, mut rest) = line(self.rest)?;
            let mut text = trim(first).to_vec();
            if !text.is_empty() {
                // A line that begins with a blank continues the one before.
                while rest.first().is_some_and(blank) {
                    let (more, after) = line(rest)?;
                    text.push(b' ');
                    text.extend_from_slice(trim(more));
                    rest = after;
                }
            }
            self.rest = rest;
            if text.is_empty() {
                return Some(out);
            }
            let colon = text.iter().position(|b| *b == b':')?;
            // A name with a blank before the colon is another name, not a fault.
            let name = str::from_utf8(&text[..colon]).ok()?.to_ascii_lowercase();
            http::HeaderName::try_from(name.replace(' ', "")).ok()?;
            let value = text[colon + 1..].trim_ascii_start();
            http::HeaderValue::from_bytes(value).ok()?;
            let value = String::from_utf8_lossy(value).into_owned();
            out.push((name, value));
        }
    }
}

impl Part<'_> {
    /// The first header of a name, empty when there is none.
    pub fn header(&self, name: &str) -> &str {
        self.headers
            .iter()
            .find(|(n, _)| n == name)
            .map_or("", |(_, value)| value)
    }
}

#[cfg(test)]
#[test]
fn data_keeps_lines_that_only_begin_like_the_delimiter() {
    let data = b"\0\r\n--xy\r\n--x-\r\n--\r\n\xff\r\n";
    for newline in ["\r\n", "\n"] {
        let mut body =
            format!("before\n--x {newline}A: b{newline} c{newline}{newline}").into_bytes();
        body.extend_from_slice(data);
        body.extend_from_slice(
            format!("{newline}--x{newline}{newline}--x-- {newline}after").as_bytes(),
        );
        let mut parts = Parts::new(&body, b"x");
        let Next::Part(first) = parts.next() else {
            panic!("no part");
        };
        assert_eq!((first.header("a"), first.data), ("b c", &data[..]));
        assert!(matches!(
            parts.next(),
            Next::Part(Part {
                data: b"",
                complete: true,
                ..
            })
        ));
        assert!(matches!(parts.next(), Next::End));
    }
    let mut cut = Parts::new(b"--x\r\n\r\ndata", b"x");
    assert!(matches!(
        cut.next(),
        Next::Part(Part {
            complete: false,
            ..
        })
    ));
    for broken in [
        &b""[..],
        b"--x\r\nA: b",
        b"--x\r\n A: b\r\n\r\n",
        b"--x\r\nA b\r\n\r\n",
    ] {
        assert!(matches!(Parts::new(broken, b"x").next(), Next::Broken));
    }
}

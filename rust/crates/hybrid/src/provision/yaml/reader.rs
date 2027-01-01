//! Turns the bytes of a text into UTF-8, part by part. A failure shows only when
//! the scanner needs the part that it is in, so the first failure of a text is the
//! one that Go reports.
use super::{Failed, Problem, Res, Source};

/// How much of the source becomes readable at once.
const PART: usize = 512;

#[derive(Clone, Copy, PartialEq)]
enum Encoding {
    Utf8,
    Utf16 { low: usize },
}

pub(super) struct Reader<'a> {
    source: &'a [u8],
    encoding: Option<Encoding>,
    at: usize,
    end: usize,
    eof: bool,
    pub buffer: Vec<u8>,
    pub pos: usize,
    /// Characters in the buffer from `pos` on.
    pub unread: usize,
    /// Where the last part began. Go forgets what is before it.
    base: usize,
}

impl<'a> Reader<'a> {
    pub fn new(source: &'a [u8]) -> Self {
        Self {
            source,
            encoding: None,
            at: 0,
            end: 0,
            eof: false,
            buffer: Vec::with_capacity(source.len() + 8),
            pos: 0,
            unread: 0,
            base: 0,
        }
    }

    /// Whether the present part begins with a byte order mark. Go looks there, and
    /// not at the present place.
    pub fn is_marked(&self) -> bool {
        self.buffer[self.base..].starts_with("\u{feff}".as_bytes())
    }

    /// The byte `n` places after the present one. It is zero behind the end.
    pub fn at(&self, n: usize) -> u8 {
        self.buffer.get(self.pos + n).copied().unwrap_or(0)
    }

    fn fill(&mut self) {
        let end = self.source.len().min(self.at + PART);
        self.eof |= end == self.end;
        self.end = end;
    }

    fn encoding(&mut self) -> Encoding {
        if let Some(encoding) = self.encoding {
            return encoding;
        }
        while !self.eof && self.end - self.at < 3 {
            self.fill();
        }
        let (encoding, mark) = match &self.source[self.at..self.end] {
            [0xff, 0xfe, ..] => (Encoding::Utf16 { low: 0 }, 2),
            [0xfe, 0xff, ..] => (Encoding::Utf16 { low: 1 }, 2),
            [0xef, 0xbb, 0xbf, ..] => (Encoding::Utf8, 3),
            _ => (Encoding::Utf8, 0),
        };
        self.at += mark;
        self.encoding = Some(encoding);
        encoding
    }

    /// Makes `length` characters readable. Behind the end they are zeros.
    pub fn need(&mut self, length: usize, problem: &mut Problem) -> Res {
        if self.unread >= length {
            return Ok(());
        }
        let encoding = self.encoding();
        self.base = self.pos;
        let mut first = true;
        while self.unread < length {
            if !first || self.at == self.end {
                self.fill();
            }
            first = false;
            while self.at != self.end {
                let next = match encoding {
                    Encoding::Utf8 => self.utf8(),
                    Encoding::Utf16 { low } => self.utf16(low),
                };
                match next.and_then(allowed) {
                    Ok(None) => break,
                    Ok(Some((char, width))) => {
                        self.at += width;
                        let mut bytes = [0; 4];
                        self.buffer
                            .extend_from_slice(char.encode_utf8(&mut bytes).as_bytes());
                        self.unread += 1;
                    }
                    Err(text) => {
                        problem.source = Source::Reader;
                        problem.text = text.into();
                        return Err(Failed);
                    }
                }
            }
            if self.eof {
                self.buffer.push(0);
                self.unread += 1;
                break;
            }
        }
        Ok(())
    }

    /// The next character and its width, or none if the part ends inside it.
    fn utf8(&self) -> Result<Option<(u32, usize)>, &'static str> {
        let rest = &self.source[self.at..self.end];
        let first = u32::from(rest[0]);
        let (width, mut value) = match first {
            0x00..=0x7f => (1, first),
            0xc0..=0xdf => (2, first & 0x1f),
            0xe0..=0xef => (3, first & 0x0f),
            0xf0..=0xf7 => (4, first & 0x07),
            _ => return Err("invalid leading UTF-8 octet"),
        };
        if width > rest.len() {
            return if self.eof {
                Err("incomplete UTF-8 octet sequence")
            } else {
                Ok(None)
            };
        }
        for &octet in &rest[1..width] {
            if octet & 0xc0 != 0x80 {
                return Err("invalid trailing UTF-8 octet");
            }
            value = value << 6 | u32::from(octet & 0x3f);
        }
        if value < [0, 0x80, 0x800, 0x10000][width - 1] {
            return Err("invalid length of a UTF-8 sequence");
        }
        if (0xd800..=0xdfff).contains(&value) || value > 0x10ffff {
            return Err("invalid Unicode character");
        }
        Ok(Some((value, width)))
    }

    fn utf16(&self, low: usize) -> Result<Option<(u32, usize)>, &'static str> {
        let rest = &self.source[self.at..self.end];
        let unit = |at: usize| u32::from(rest[at + low]) | u32::from(rest[at + 1 - low]) << 8;
        let short = |text| if self.eof { Err(text) } else { Ok(None) };
        if rest.len() < 2 {
            return short("incomplete UTF-16 character");
        }
        let value = unit(0);
        match value & 0xfc00 {
            0xdc00 => Err("unexpected low surrogate area"),
            0xd800 if rest.len() < 4 => short("incomplete UTF-16 surrogate pair"),
            0xd800 if unit(2) & 0xfc00 != 0xdc00 => Err("expected low surrogate area"),
            0xd800 => Ok(Some((
                0x10000 + ((value & 0x3ff) << 10) + (unit(2) & 0x3ff),
                4,
            ))),
            _ => Ok(Some((value, 2))),
        }
    }
}

/// Refuses the characters that no YAML text can have.
fn allowed(next: Option<(u32, usize)>) -> Result<Option<(char, usize)>, &'static str> {
    let Some((value, width)) = next else {
        return Ok(None);
    };
    match value {
        0x09 | 0x0a | 0x0d | 0x85 | 0x20..=0x7e | 0xa0..=0xd7ff | 0xe000..=0xfffd | 0x10000.. => {
            char::from_u32(value).map(|char| Some((char, width)))
        }
        _ => None,
    }
    .ok_or("control characters are not allowed")
}

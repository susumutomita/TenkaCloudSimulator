//! Directives, anchors and tags.
use super::{Kind, Mark, Scanner, Token, width};

impl Scanner {
    pub(super) fn directive(&mut self) -> Option<Token> {
        let start = self.mark;
        self.skip();
        self.ensure(1)?;
        let mut name = Vec::new();
        while self.alpha() {
            self.read(&mut name);
            self.ensure(1)?;
        }
        if name.is_empty() {
            return self.fail(start, "could not find expected directive name");
        }
        if !self.blankz(0) {
            return self.fail(start, "found unexpected non-alphabetical character");
        }
        let token = match name.as_slice() {
            b"YAML" => {
                self.skip_blanks()?;
                let major = self.version(start)?;
                if self.at(0) != b'.' {
                    return self.fail(start, "did not find expected digit or '.' character");
                }
                self.skip();
                let minor = self.version(start)?;
                let mut token = self.token(Kind::Version, start);
                token.version = (major, minor);
                token
            }
            b"TAG" => {
                self.skip_blanks()?;
                let handle = self.tag_handle(true, start)?;
                self.ensure(1)?;
                if !self.blank(0) {
                    return self.fail(start, "did not find expected whitespace");
                }
                self.skip_blanks()?;
                let prefix = self.tag_uri(&[], start)?;
                self.ensure(1)?;
                if !self.blankz(0) {
                    return self.fail(start, "did not find expected whitespace or line break");
                }
                let mut token = self.token(Kind::TagDirective, start);
                (token.value, token.suffix) = (handle, prefix);
                token
            }
            _ => return self.fail(start, "found unknown directive name"),
        };
        self.skip_blanks()?;
        if self.at(0) == b'#' {
            self.skip_rest()?;
        }
        self.end_line(start)?;
        Some(token)
    }
    pub(super) fn skip_rest(&mut self) -> Option<()> {
        while !self.breakz(0) {
            self.skip();
            self.ensure(1)?;
        }
        Some(())
    }
    pub(super) fn end_line(&mut self, start: Mark) -> Option<()> {
        if !self.breakz(0) {
            return self.fail(start, "did not find expected comment or line break");
        }
        if self.breaks(0) {
            self.ensure(2)?;
            self.skip_line();
        }
        Some(())
    }
    fn version(&mut self, start: Mark) -> Option<i8> {
        self.ensure(1)?;
        let (mut value, mut length) = (0, 0);
        while self.at(0).is_ascii_digit() {
            length += 1;
            if length > 2 {
                return self.fail(start, "found extremely long version number");
            }
            value = value * 10 + (self.at(0) - b'0') as i8;
            self.skip();
            self.ensure(1)?;
        }
        if length == 0 {
            return self.fail(start, "did not find expected version number");
        }
        Some(value)
    }

    pub(super) fn anchor(&mut self, kind: Kind) -> Option<Token> {
        let start = self.mark;
        self.skip();
        self.ensure(1)?;
        let mut name = Vec::new();
        while self.alpha() {
            self.read(&mut name);
            self.ensure(1)?;
        }
        let mut token = self.token(kind, start);
        if name.is_empty() || !(self.blankz(0) || self.is(0, b"?:,]}%@`")) {
            return self.fail(
                start,
                "did not find expected alphabetic or numeric character",
            );
        }
        token.value = name;
        Some(token)
    }

    pub(super) fn tag(&mut self) -> Option<Token> {
        let start = self.mark;
        self.ensure(2)?;
        let (mut handle, mut suffix) = (Vec::new(), Vec::new());
        if self.at(1) == b'<' {
            self.skip();
            self.skip();
            suffix = self.tag_uri(&[], start)?;
            if self.at(0) != b'>' {
                return self.fail(start, "did not find the expected '>'");
            }
            self.skip();
        } else {
            handle.extend(self.tag_handle(false, start)?);
            if handle.len() > 1 && handle.ends_with(b"!") {
                suffix.extend(self.tag_uri(&[], start)?);
            } else {
                suffix.extend(self.tag_uri(&handle, start)?);
                handle = b"!".to_vec();
                if suffix.is_empty() {
                    std::mem::swap(&mut handle, &mut suffix);
                }
            }
        }
        self.ensure(1)?;
        if !self.blankz(0) {
            return self.fail(start, "did not find expected whitespace or line break");
        }
        let mut token = self.token(Kind::Tag, start);
        (token.value, token.suffix) = (handle, suffix);
        Some(token)
    }
    fn tag_handle(&mut self, directive: bool, start: Mark) -> Option<Vec<u8>> {
        self.ensure(1)?;
        if self.at(0) != b'!' {
            return self.fail(start, "did not find expected '!'");
        }
        let mut handle = Vec::new();
        self.read(&mut handle);
        self.ensure(1)?;
        while self.alpha() {
            self.read(&mut handle);
            self.ensure(1)?;
        }
        if self.at(0) == b'!' {
            self.read(&mut handle);
        } else if directive && handle != b"!" {
            return self.fail(start, "did not find expected '!'");
        }
        Some(handle)
    }
    fn tag_uri(&mut self, head: &[u8], start: Mark) -> Option<Vec<u8>> {
        let mut uri = head.get(1..).unwrap_or_default().to_vec();
        let mut found = !head.is_empty();
        self.ensure(1)?;
        while self.alpha() || self.is(0, b";/?:@&=+$,.!~*'()[]%") {
            if self.at(0) == b'%' {
                self.uri_escapes(start, &mut uri)?;
            } else {
                self.read(&mut uri);
            }
            self.ensure(1)?;
            found = true;
        }
        if !found {
            return self.fail(start, "did not find expected tag URI");
        }
        Some(uri)
    }
    pub(super) fn hex(&self, offset: usize) -> Option<u32> {
        char::from(self.at(offset)).to_digit(16)
    }
    fn uri_escapes(&mut self, start: Mark, uri: &mut Vec<u8>) -> Option<()> {
        let mut left = None;
        while left != Some(0) {
            self.ensure(3)?;
            let (b'%', Some(high), Some(low)) = (self.at(0), self.hex(1), self.hex(2)) else {
                return self.fail(start, "did not find URI escaped octet");
            };
            let octet = (high << 4 | low) as u8;
            let count = match left {
                None => match width(octet) {
                    0 => return self.fail(start, "found an incorrect leading UTF-8 octet"),
                    count => count,
                },
                Some(_) if octet & 0xC0 != 0x80 => {
                    return self.fail(start, "found an incorrect trailing UTF-8 octet");
                }
                Some(count) => count,
            };
            uri.push(octet);
            for _ in 0..3 {
                self.skip();
            }
            left = Some(count - 1);
        }
        Some(())
    }
}

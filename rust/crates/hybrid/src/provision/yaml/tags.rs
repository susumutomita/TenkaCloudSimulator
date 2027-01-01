//! Directives, anchors, aliases and tags.
use super::{
    Mark, Res,
    scanner::{Kind, Scanner},
};

type Found = (Kind, Mark, Mark);

impl Scanner<'_> {
    fn blanks(&mut self) -> Res {
        self.need(1)?;
        while self.is_blank(0) {
            self.skip();
            self.need(1)?;
        }
        Ok(())
    }

    fn word(&mut self, text: &mut Vec<u8>) -> Res {
        self.need(1)?;
        while self.is_alpha() {
            self.read(text);
            self.need(1)?;
        }
        Ok(())
    }

    pub(super) fn directive(&mut self) -> Res<Found> {
        let start = self.mark;
        self.skip();
        let mut name = Vec::new();
        self.word(&mut name)?;
        if name.is_empty() {
            return self.fail(start, "could not find expected directive name");
        }
        if !self.is_blankz(0) {
            return self.fail(start, "found unexpected non-alphabetical character");
        }
        let kind = match name.as_slice() {
            b"YAML" => {
                self.blanks()?;
                let major = self.version(start)?;
                if self.reader.at(0) != b'.' {
                    return self.fail(start, "did not find expected digit or '.' character");
                }
                self.skip();
                Kind::Version(major, self.version(start)?)
            }
            b"TAG" => self.tag_directive(start)?,
            _ => return self.fail(start, "found unknown directive name"),
        };
        let end = self.mark;
        self.blanks()?;
        if self.reader.at(0) == b'#' {
            while !self.is_breakz(0) {
                self.skip();
                self.need(1)?;
            }
        }
        if !self.is_breakz(0) {
            return self.fail(start, "did not find expected comment or line break");
        }
        if self.is_break(0) {
            self.need(2)?;
            self.skip_line();
        }
        Ok((kind, start, end))
    }

    fn version(&mut self, start: Mark) -> Res<u8> {
        self.need(1)?;
        let (mut value, mut length) = (0, 0);
        while self.reader.at(0).is_ascii_digit() {
            length += 1;
            if length > 2 {
                return self.fail(start, "found extremely long version number");
            }
            value = value * 10 + (self.reader.at(0) - b'0');
            self.skip();
            self.need(1)?;
        }
        if length == 0 {
            return self.fail(start, "did not find expected version number");
        }
        Ok(value)
    }

    fn tag_directive(&mut self, start: Mark) -> Res<Kind> {
        self.blanks()?;
        let handle = self.handle(true, start)?;
        self.need(1)?;
        if !self.is_blank(0) {
            return self.fail(start, "did not find expected whitespace");
        }
        self.blanks()?;
        let prefix = self.uri(&[], start)?;
        self.need(1)?;
        if !self.is_blankz(0) {
            return self.fail(start, "did not find expected whitespace or line break");
        }
        Ok(Kind::TagDirective { handle, prefix })
    }

    pub(super) fn anchor(&mut self, defines: bool) -> Res<Found> {
        let start = self.mark;
        self.skip();
        let mut name = Vec::new();
        self.word(&mut name)?;
        let ends = self.is_blankz(0)
            || matches!(
                self.reader.at(0),
                b'?' | b':' | b',' | b']' | b'}' | b'%' | b'@' | b'`'
            );
        if name.is_empty() || !ends {
            return self.fail(
                start,
                "did not find expected alphabetic or numeric character",
            );
        }
        let kind = if defines {
            Kind::Anchor(name)
        } else {
            Kind::Alias(name)
        };
        Ok((kind, start, self.mark))
    }

    pub(super) fn tag(&mut self) -> Res<Found> {
        let start = self.mark;
        self.need(2)?;
        let (mut handle, mut suffix);
        if self.reader.at(1) == b'<' {
            self.skip();
            self.skip();
            handle = Vec::new();
            suffix = self.uri(&[], start)?;
            if self.reader.at(0) != b'>' {
                return self.fail(start, "did not find the expected '>'");
            }
            self.skip();
        } else {
            handle = self.handle(false, start)?;
            if handle.len() > 1 && handle.ends_with(b"!") {
                suffix = self.uri(&[], start)?;
            } else {
                suffix = self.uri(&handle, start)?;
                handle = b"!".to_vec();
                // A lone `!` is a tag by itself.
                if suffix.is_empty() {
                    std::mem::swap(&mut handle, &mut suffix);
                }
            }
        }
        self.need(1)?;
        if !self.is_blankz(0) {
            return self.fail(start, "did not find expected whitespace or line break");
        }
        Ok((Kind::Tag { handle, suffix }, start, self.mark))
    }

    fn handle(&mut self, directive: bool, start: Mark) -> Res<Vec<u8>> {
        self.need(1)?;
        if self.reader.at(0) != b'!' {
            return self.fail(start, "did not find expected '!'");
        }
        let mut handle = Vec::new();
        self.read(&mut handle);
        self.word(&mut handle)?;
        if self.reader.at(0) == b'!' {
            self.read(&mut handle);
        } else if directive && handle != b"!" {
            return self.fail(start, "did not find expected '!'");
        }
        Ok(handle)
    }

    /// Reads the rest of a tag whose first part is `head`.
    fn uri(&mut self, head: &[u8], start: Mark) -> Res<Vec<u8>> {
        let mut found = !head.is_empty();
        let mut text = head.get(1..).unwrap_or_default().to_vec();
        self.need(1)?;
        while self.is_alpha() || b";/?:@&=+$,.!~*'()[]%".contains(&self.reader.at(0)) {
            if self.reader.at(0) == b'%' {
                self.octets(start, &mut text)?;
            } else {
                self.read(&mut text);
            }
            self.need(1)?;
            found = true;
        }
        if !found {
            return self.fail(start, "did not find expected tag URI");
        }
        Ok(text)
    }

    /// Reads the `%XX` of one character.
    fn octets(&mut self, start: Mark, text: &mut Vec<u8>) -> Res {
        let mut left = None;
        while left != Some(0) {
            self.need(3)?;
            let digit = |at| char::from(self.reader.at(at)).to_digit(16);
            let (b'%', Some(high), Some(low)) = (self.reader.at(0), digit(1), digit(2)) else {
                return self.fail(start, "did not find URI escaped octet");
            };
            let octet = (high << 4 | low) as u8;
            let width = match (left, octet) {
                (Some(width), 0x80..=0xbf) => width,
                (Some(_), _) => {
                    return self.fail(start, "found an incorrect trailing UTF-8 octet");
                }
                (None, 0x00..=0x7f) => 1,
                (None, 0xc0..=0xdf) => 2,
                (None, 0xe0..=0xef) => 3,
                (None, 0xf0..=0xf7) => 4,
                _ => return self.fail(start, "found an incorrect leading UTF-8 octet"),
            };
            text.push(octet);
            for _ in 0..3 {
                self.skip();
            }
            left = Some(width - 1);
        }
        Ok(())
    }
}

//! The tokens with a text: block, quoted and plain scalars.
use super::{
    Mark, Res,
    scanner::{Kind, Scanner, Style},
};

type Found = (Kind, Mark, Mark);

/// The end of a line inside a scalar: its first break and those of empty lines.
#[derive(Default)]
struct Breaks {
    first: Vec<u8>,
    more: Vec<u8>,
}

impl Breaks {
    /// One line feed becomes a space. More of them lose one.
    fn fold(&mut self, text: &mut Vec<u8>) {
        if self.first.first() == Some(&b'\n') {
            if self.more.is_empty() {
                text.push(b' ');
            }
        } else {
            text.append(&mut self.first);
        }
        text.append(&mut self.more);
        self.first.clear();
    }
}

fn digit(byte: u8) -> Option<u32> {
    char::from(byte).to_digit(16)
}

impl Scanner<'_> {
    fn chomping(&mut self) -> Option<bool> {
        let keep = match self.reader.at(0) {
            b'+' => true,
            b'-' => false,
            _ => return None,
        };
        self.skip();
        Some(keep)
    }

    fn increment(&mut self, start: Mark) -> Res<Option<isize>> {
        let byte = self.reader.at(0);
        if !byte.is_ascii_digit() {
            return Ok(None);
        }
        if byte == b'0' {
            return self.fail(start, "found an indentation indicator equal to 0");
        }
        self.skip();
        Ok(Some(isize::from(byte - b'0')))
    }

    pub(super) fn block_scalar(&mut self, literal: bool) -> Res<Found> {
        let start = self.mark;
        self.skip();
        self.need(1)?;
        let mut keep = self.chomping();
        self.need(1)?;
        let increment = self.increment(start)?;
        if keep.is_none() && increment.is_some() {
            self.need(1)?;
            keep = self.chomping();
        }
        self.need(1)?;
        while self.is_blank(0) {
            self.skip();
            self.need(1)?;
        }
        if self.reader.at(0) == b'#' {
            self.line_comment(start)?;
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
        let mut indent = increment.map_or(0, |n| self.indent.max(0) + n);
        let (mut text, mut breaks) = (Vec::new(), Breaks::default());
        let mut end = self.block_breaks(&mut indent, &mut breaks.more, start)?;
        self.need(1)?;
        let mut leading_blank = false;
        while self.mark.column == indent && self.reader.at(0) != 0 {
            let blank = self.is_blank(0);
            if !literal && !leading_blank && !blank && breaks.first.first() == Some(&b'\n') {
                breaks.fold(&mut text);
            } else {
                text.append(&mut breaks.first);
                text.append(&mut breaks.more);
            }
            leading_blank = blank;
            while !self.is_breakz(0) {
                self.read(&mut text);
                self.need(1)?;
            }
            self.need(2)?;
            self.read_line(&mut breaks.first);
            end = self.block_breaks(&mut indent, &mut breaks.more, start)?;
        }
        if keep != Some(false) {
            text.append(&mut breaks.first);
        }
        if keep == Some(true) {
            text.append(&mut breaks.more);
        }
        let style = if literal {
            Style::Literal
        } else {
            Style::Folded
        };
        Ok((Kind::Scalar(text, style), start, end))
    }

    /// Reads indentations and empty lines. The first line with a text decides about
    /// an indentation that is still zero.
    fn block_breaks(&mut self, indent: &mut isize, breaks: &mut Vec<u8>, start: Mark) -> Res<Mark> {
        let (mut end, mut most) = (self.mark, 0);
        loop {
            self.need(1)?;
            while (*indent == 0 || self.mark.column < *indent) && self.reader.at(0) == b' ' {
                self.skip();
                self.need(1)?;
            }
            most = most.max(self.mark.column);
            if (*indent == 0 || self.mark.column < *indent) && self.reader.at(0) == b'\t' {
                return self.fail(
                    start,
                    "found a tab character where an indentation space is expected",
                );
            }
            if !self.is_break(0) {
                break;
            }
            self.need(2)?;
            self.read_line(breaks);
            end = self.mark;
        }
        if *indent == 0 {
            *indent = most.max(self.indent + 1).max(1);
        }
        Ok(end)
    }

    pub(super) fn quoted_scalar(&mut self, single: bool) -> Res<Found> {
        let start = self.mark;
        self.skip();
        let (mut text, mut blanks, mut breaks) = (Vec::new(), Vec::new(), Breaks::default());
        let quote = if single { b'\'' } else { b'"' };
        loop {
            self.need(4)?;
            if self.mark.column == 0 && self.document_indicator().is_some() {
                return self.fail(start, "found unexpected document indicator");
            }
            if self.reader.at(0) == 0 {
                return self.fail(start, "found unexpected end of stream");
            }
            let mut folds = false;
            while !self.is_blankz(0) {
                let byte = self.reader.at(0);
                if single && byte == quote && self.reader.at(1) == quote {
                    text.push(quote);
                    self.skip();
                    self.skip();
                } else if byte == quote {
                    break;
                } else if !single && byte == b'\\' && self.is_break(1) {
                    self.need(3)?;
                    self.skip();
                    self.skip_line();
                    folds = true;
                    break;
                } else if !single && byte == b'\\' {
                    self.escape(start, &mut text)?;
                } else {
                    self.read(&mut text);
                }
                self.need(2)?;
            }
            self.need(1)?;
            if self.reader.at(0) == quote {
                break;
            }
            self.scalar_blanks(&mut blanks, &mut breaks, &mut folds, None)?;
            if folds {
                breaks.fold(&mut text);
            } else {
                text.append(&mut blanks);
            }
        }
        self.skip();
        let style = if single {
            Style::SingleQuoted
        } else {
            Style::DoubleQuoted
        };
        Ok((Kind::Scalar(text, style), start, self.mark))
    }

    /// Reads blanks and breaks inside a scalar. Blanks at the end of a line do not
    /// count. `plain` is the indentation that no tab may take the place of.
    fn scalar_blanks(
        &mut self,
        blanks: &mut Vec<u8>,
        breaks: &mut Breaks,
        folds: &mut bool,
        plain: Option<(isize, Mark)>,
    ) -> Res {
        while self.is_blank(0) || self.is_break(0) {
            if self.is_blank(0) {
                if let Some((indent, start)) = plain
                    && *folds
                    && self.mark.column < indent
                    && self.reader.at(0) == b'\t'
                {
                    return self.fail(start, "found a tab character that violates indentation");
                }
                if *folds {
                    self.skip();
                } else {
                    self.read(blanks);
                }
            } else {
                self.need(2)?;
                if *folds {
                    self.read_line(&mut breaks.more);
                } else {
                    blanks.clear();
                    self.read_line(&mut breaks.first);
                    *folds = true;
                }
            }
            self.need(1)?;
        }
        Ok(())
    }

    fn escape(&mut self, start: Mark, text: &mut Vec<u8>) -> Res {
        let mut digits = 0;
        match self.reader.at(1) {
            b'0' => text.push(0),
            b'a' => text.push(0x07),
            b'b' => text.push(0x08),
            b't' | b'\t' => text.push(b'\t'),
            b'n' => text.push(b'\n'),
            b'v' => text.push(0x0b),
            b'f' => text.push(0x0c),
            b'r' => text.push(b'\r'),
            b'e' => text.push(0x1b),
            byte @ (b' ' | b'"' | b'\'' | b'\\') => text.push(byte),
            b'N' => text.extend("\u{85}".as_bytes()),
            b'_' => text.extend("\u{a0}".as_bytes()),
            b'L' => text.extend("\u{2028}".as_bytes()),
            b'P' => text.extend("\u{2029}".as_bytes()),
            b'x' => digits = 2,
            b'u' => digits = 4,
            b'U' => digits = 8,
            _ => return self.fail(start, "found unknown escape character"),
        }
        self.skip();
        self.skip();
        if digits == 0 {
            return Ok(());
        }
        self.need(digits)?;
        let mut value = 0;
        for at in 0..digits {
            let Some(digit) = digit(self.reader.at(at)) else {
                return self.fail(start, "did not find expected hexdecimal number");
            };
            value = value << 4 | digit;
        }
        let Some(char) = char::from_u32(value) else {
            return self.fail(start, "found invalid Unicode character escape code");
        };
        text.extend(char.encode_utf8(&mut [0; 4]).as_bytes());
        for _ in 0..digits {
            self.skip();
        }
        Ok(())
    }

    pub(super) fn plain_scalar(&mut self) -> Res<Found> {
        let (start, mut end) = (self.mark, self.mark);
        let indent = self.indent + 1;
        let (mut text, mut blanks, mut breaks) = (Vec::new(), Vec::new(), Breaks::default());
        let mut folds = false;
        loop {
            self.need(4)?;
            if self.mark.column == 0 && self.document_indicator().is_some()
                || self.reader.at(0) == b'#'
            {
                break;
            }
            while !self.is_blankz(0) {
                let byte = self.reader.at(0);
                if byte == b':' && self.is_blankz(1)
                    || self.flow_level > 0
                        && matches!(byte, b',' | b'?' | b'[' | b']' | b'{' | b'}')
                {
                    break;
                }
                if folds {
                    breaks.fold(&mut text);
                    folds = false;
                } else {
                    text.append(&mut blanks);
                }
                self.read(&mut text);
                end = self.mark;
                self.need(2)?;
            }
            if !(self.is_blank(0) || self.is_break(0)) {
                break;
            }
            self.need(1)?;
            self.scalar_blanks(&mut blanks, &mut breaks, &mut folds, Some((indent, start)))?;
            if self.flow_level == 0 && self.mark.column < indent {
                break;
            }
        }
        if folds {
            self.simple_key_allowed = true;
        }
        Ok((Kind::Scalar(text, Style::Plain), start, end))
    }
}

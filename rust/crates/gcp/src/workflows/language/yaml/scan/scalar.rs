//! Scalars and comments.
use super::{Comment, Kind, Mark, Scanner, Token};

impl Scanner {
    fn scalar(&self, start: Mark, end: Mark, value: Vec<u8>, plain: bool) -> Token {
        let mut token = self.token(Kind::Scalar, start);
        (token.end, token.value, token.plain) = (end, value, plain);
        token
    }

    /// The signs after | or >, as how to treat the last line breaks and the indentation.
    fn block_header(&mut self, start: Mark) -> Option<(i8, i64)> {
        let (mut chomping, mut increment) = (0, 0);
        self.ensure(1)?;
        for _ in 0..2 {
            match self.at(0) {
                b'+' | b'-' if chomping == 0 => {
                    chomping = if self.at(0) == b'+' { 1 } else { -1 };
                }
                b'0' if increment == 0 => {
                    return self.fail(start, "found an indentation indicator equal to 0");
                }
                digit @ b'1'..=b'9' if increment == 0 => increment = i64::from(digit - b'0'),
                _ => break,
            }
            self.skip();
            self.ensure(1)?;
        }
        Some((chomping, increment))
    }

    pub(super) fn block_scalar(&mut self, literal: bool) -> Option<Token> {
        let start = self.mark;
        self.skip();
        let (chomping, increment) = self.block_header(start)?;
        self.skip_blanks()?;
        if self.at(0) == b'#' {
            self.line_comment(start)?;
            self.skip_rest()?;
        }
        self.end_line(start)?;
        let mut end = self.mark;
        let mut indent = match increment {
            0 => 0,
            more => self.indent.max(0) + more,
        };
        let (mut text, mut leading, mut trailing) = (Vec::new(), Vec::new(), Vec::new());
        self.block_breaks(&mut indent, &mut trailing, start, &mut end)?;
        self.ensure(1)?;
        let mut blank_before = false;
        while self.mark.column == indent && self.at(0) != 0 {
            let blank = self.blank(0);
            if !literal && !blank_before && !blank && leading.first() == Some(&b'\n') {
                if trailing.is_empty() {
                    text.push(b' ');
                }
            } else {
                text.append(&mut leading);
            }
            leading.clear();
            text.append(&mut trailing);
            blank_before = blank;
            while !self.breakz(0) {
                self.read(&mut text);
                self.ensure(1)?;
            }
            self.ensure(2)?;
            self.read_line(&mut leading);
            self.block_breaks(&mut indent, &mut trailing, start, &mut end)?;
        }
        if chomping != -1 {
            text.append(&mut leading);
        }
        if chomping == 1 {
            text.append(&mut trailing);
        }
        Some(self.scalar(start, end, text, false))
    }
    fn block_breaks(
        &mut self,
        indent: &mut i64,
        breaks: &mut Vec<u8>,
        start: Mark,
        end: &mut Mark,
    ) -> Option<()> {
        *end = self.mark;
        let mut most = 0;
        loop {
            self.ensure(1)?;
            while (*indent == 0 || self.mark.column < *indent) && self.at(0) == b' ' {
                self.skip();
                self.ensure(1)?;
            }
            most = most.max(self.mark.column);
            if (*indent == 0 || self.mark.column < *indent) && self.at(0) == b'\t' {
                return self.fail(
                    start,
                    "found a tab character where an indentation space is expected",
                );
            }
            if !self.breaks(0) {
                break;
            }
            self.ensure(2)?;
            self.read_line(breaks);
            *end = self.mark;
        }
        if *indent == 0 {
            *indent = most.max(self.indent + 1).max(1);
        }
        Some(())
    }

    pub(super) fn quoted_scalar(&mut self, single: bool) -> Option<Token> {
        let quote = if single { b'\'' } else { b'"' };
        let start = self.mark;
        self.skip();
        let mut text = Vec::new();
        loop {
            self.ensure(4)?;
            if self.indicator() {
                return self.fail(start, "found unexpected document indicator");
            }
            if self.at(0) == 0 {
                return self.fail(start, "found unexpected end of stream");
            }
            let mut broken = false;
            while !self.blankz(0) {
                if single && self.at(0) == quote && self.at(1) == quote {
                    text.push(quote);
                    self.skip();
                    self.skip();
                } else if self.at(0) == quote {
                    break;
                } else if !single && self.at(0) == b'\\' {
                    if self.breaks(1) {
                        self.ensure(3)?;
                        self.skip();
                        self.skip_line();
                        broken = true;
                        break;
                    }
                    self.escape(start, &mut text)?;
                } else {
                    self.read(&mut text);
                }
                self.ensure(2)?;
            }
            self.ensure(1)?;
            if self.at(0) == quote {
                break;
            }
            let (mut spaces, mut leading, mut trailing) = (Vec::new(), Vec::new(), Vec::new());
            while self.blank(0) || self.breaks(0) {
                if self.blank(0) {
                    if broken {
                        self.skip();
                    } else {
                        self.read(&mut spaces);
                    }
                } else {
                    self.ensure(2)?;
                    if broken {
                        self.read_line(&mut trailing);
                    } else {
                        spaces.clear();
                        self.read_line(&mut leading);
                        broken = true;
                    }
                }
                self.ensure(1)?;
            }
            join(&mut text, broken, &mut leading, &mut trailing, &mut spaces);
        }
        self.skip();
        Some(self.scalar(start, self.mark, text, false))
    }
    fn escape(&mut self, start: Mark, text: &mut Vec<u8>) -> Option<()> {
        let mut digits = 0;
        let c = match self.at(1) {
            b'0' => '\0',
            b'a' => '\x07',
            b'b' => '\x08',
            b't' | b'\t' => '\t',
            b'n' => '\n',
            b'v' => '\x0B',
            b'f' => '\x0C',
            b'r' => '\r',
            b'e' => '\x1B',
            same @ (b' ' | b'"' | b'\'' | b'\\') => char::from(same),
            b'N' => '\u{85}',
            b'_' => '\u{A0}',
            b'L' => '\u{2028}',
            b'P' => '\u{2029}',
            long @ (b'x' | b'u' | b'U') => {
                digits = match long {
                    b'x' => 2,
                    b'u' => 4,
                    _ => 8,
                };
                '\0'
            }
            _ => return self.fail(start, "found unknown escape character"),
        };
        self.skip();
        self.skip();
        if digits == 0 {
            text.extend(c.encode_utf8(&mut [0; 4]).as_bytes());
            return Some(());
        }
        self.ensure(digits)?;
        let mut value = 0u64;
        for k in 0..digits {
            let Some(digit) = self.hex(k) else {
                return self.fail(start, "did not find expected hexdecimal number");
            };
            value = value << 4 | u64::from(digit);
        }
        let Some(c) = u32::try_from(value).ok().and_then(char::from_u32) else {
            return self.fail(start, "found invalid Unicode character escape code");
        };
        text.extend(c.encode_utf8(&mut [0; 4]).as_bytes());
        for _ in 0..digits {
            self.skip();
        }
        Some(())
    }

    pub(super) fn plain_scalar(&mut self) -> Option<Token> {
        let (mut text, mut spaces) = (Vec::new(), Vec::new());
        let (mut leading, mut trailing) = (Vec::new(), Vec::new());
        let mut broken = false;
        let indent = self.indent + 1;
        let start = self.mark;
        let mut end = self.mark;
        loop {
            self.ensure(4)?;
            if self.indicator() || self.at(0) == b'#' {
                break;
            }
            while !self.blankz(0) {
                if self.at(0) == b':' && self.blankz(1) || self.flow > 0 && self.is(0, b",?[]{}") {
                    break;
                }
                if broken || !spaces.is_empty() {
                    join(&mut text, broken, &mut leading, &mut trailing, &mut spaces);
                    broken = false;
                }
                self.read(&mut text);
                end = self.mark;
                self.ensure(2)?;
            }
            if !(self.blank(0) || self.breaks(0)) {
                break;
            }
            self.ensure(1)?;
            while self.blank(0) || self.breaks(0) {
                if self.blank(0) {
                    if broken && self.mark.column < indent && self.at(0) == b'\t' {
                        return self.fail(start, "found a tab character that violates indentation");
                    }
                    if broken {
                        self.skip();
                    } else {
                        self.read(&mut spaces);
                    }
                } else {
                    self.ensure(2)?;
                    if broken {
                        self.read_line(&mut trailing);
                    } else {
                        spaces.clear();
                        self.read_line(&mut leading);
                        broken = true;
                    }
                }
                self.ensure(1)?;
            }
            if self.flow == 0 && self.mark.column < indent {
                break;
            }
        }
        if broken {
            self.simple_allowed = true;
        }
        Some(self.scalar(start, end, text, true))
    }

    /// Reads a comment after a token on its line.
    pub(super) fn line_comment(&mut self, token: Mark) -> Option<()> {
        if self.newlines > 0 {
            return Some(());
        }
        let mut peek = 0;
        while peek < 512 && self.ensure(peek + 1).is_some() && self.blank(peek) {
            peek += 1;
        }
        if peek == 512 || self.at(peek) != b'#' {
            return Some(());
        }
        let (start, text) = self.comment_text(peek)?;
        self.comments.push(Comment {
            token,
            start,
            line: text,
            ..Comment::default()
        });
        Some(())
    }
    /// Reads from a # so many bytes ahead to the end of its line.
    fn comment_text(&mut self, peek: usize) -> Option<(Mark, Vec<u8>)> {
        let seen = self.mark.index + peek as i64;
        let (mut start, mut text) = (Mark::default(), Vec::new());
        loop {
            self.ensure(1)?;
            if self.breakz(0) {
                if self.mark.index >= seen || self.at(0) == 0 {
                    return Some((start, text));
                }
                self.ensure(2)?;
                self.skip_line();
            } else if self.mark.index >= seen {
                if text.is_empty() {
                    start = self.mark;
                }
                self.read(&mut text);
            } else {
                self.skip();
            }
        }
    }

    /// Reads comments on lines of their own.
    pub(super) fn block_comments(&mut self, mut scan: Mark) -> Option<()> {
        let count = self.tokens.len();
        let Some(mut last) = self.tokens.last() else {
            return Some(());
        };
        if last.kind == Kind::FlowEntry && count > 1 {
            last = &self.tokens[count - 2];
        }
        let after_value = last.kind == Kind::Value;
        let mut token = last.start;
        let mut start = Mark::default();
        let mut indent = self.indent.max(0);
        let mut recent_empty = false;
        let mut first_empty = self.newlines <= 1;
        let (mut line, mut column) = (self.mark.line, self.mark.column);
        let mut text = Vec::new();
        let mut foot_line = -1;
        if scan.line > 0 {
            foot_line = self.mark.line - self.newlines + 1;
            if self.newlines == 0 && self.mark.column > 1 {
                foot_line += 1;
            }
        }
        let mut peek = 0;
        while peek < 512 {
            if self.ensure(peek + 1).is_none() {
                break;
            }
            column += 1;
            if self.blank(peek) {
                peek += 1;
                continue;
            }
            let here = Mark {
                index: self.mark.index + peek as i64,
                line,
                column,
            };
            let close = self.flow > 0 && self.is(peek, b"]}");
            if close || self.breakz(peek) {
                if close || !recent_empty {
                    let dedented = start.column - 1 < indent;
                    if close || first_empty && (start.line == foot_line && !after_value || dedented)
                    {
                        if !text.is_empty() {
                            self.comments.push(Comment {
                                scan,
                                token: if dedented { start } else { token },
                                start,
                                end: here,
                                foot: std::mem::take(&mut text),
                                ..Comment::default()
                            });
                            (scan, token) = (here, here);
                        }
                    } else if !text.is_empty() && self.at(peek) != 0 {
                        text.push(b'\n');
                    }
                }
                if !self.breaks(peek) {
                    break;
                }
                first_empty = false;
                recent_empty = true;
                column = 0;
                line += 1;
                peek += 1;
                continue;
            }
            if !text.is_empty() && column - 1 < indent && column != start.column {
                self.comments.push(Comment {
                    scan,
                    token,
                    start,
                    end: here,
                    foot: std::mem::take(&mut text),
                    ..Comment::default()
                });
                (scan, token) = (here, here);
            }
            if self.at(peek) != b'#' {
                break;
            }
            if text.is_empty() {
                start = here;
            } else {
                text.push(b'\n');
            }
            recent_empty = false;
            text.extend(self.comment_text(peek)?.1);
            // The byte after this one is looked at next, as in Go.
            peek = 1;
            column = 0;
            line = self.mark.line;
            indent = self.indent.max(0);
        }
        if !text.is_empty() {
            let end = Mark {
                index: self.mark.index + peek as i64 - 1,
                line,
                column,
            };
            self.comments.push(Comment {
                scan,
                token: start,
                start,
                end,
                head: text,
                ..Comment::default()
            });
        }
        Some(())
    }
}

/// Puts what stands between two words into a text. One line break is a space.
fn join(
    text: &mut Vec<u8>,
    broken: bool,
    leading: &mut Vec<u8>,
    trailing: &mut Vec<u8>,
    spaces: &mut Vec<u8>,
) {
    if !broken {
        text.append(spaces);
        return;
    }
    if leading.first() != Some(&b'\n') {
        text.append(leading);
    } else if trailing.is_empty() {
        text.push(b' ');
    }
    text.append(trailing);
    leading.clear();
}

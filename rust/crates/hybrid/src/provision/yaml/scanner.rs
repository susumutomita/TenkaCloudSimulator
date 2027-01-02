//! Divides a text into tokens. This and its neighbours follow the scanner of
//! go.yaml.in/yaml/v3, a port of libyaml, step by step: what a text means, which
//! texts are refused and the line of a failure depend on the order of the steps.
mod keys;

use super::{Failed, Mark, Problem, Res, Source, comments::Comment, reader::Reader};
use std::collections::BTreeMap;

/// How deep flow collections and indentations can go in Go.
const DEPTH: usize = 10_000;

/// How a text writes a value.
#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub enum Style {
    #[default]
    Plain,
    DoubleQuoted,
    SingleQuoted,
    Literal,
    Folded,
    /// A list or a mapping in brackets.
    Flow,
}

#[derive(Clone, Debug, PartialEq)]
pub(super) enum Kind {
    StreamStart,
    StreamEnd,
    Version(u8, u8),
    TagDirective { handle: Vec<u8>, prefix: Vec<u8> },
    DocumentStart,
    DocumentEnd,
    BlockSequenceStart,
    BlockMappingStart,
    BlockEnd,
    FlowSequenceStart,
    FlowSequenceEnd,
    FlowMappingStart,
    FlowMappingEnd,
    BlockEntry,
    FlowEntry,
    Key,
    Value,
    Alias(Vec<u8>),
    Anchor(Vec<u8>),
    Tag { handle: Vec<u8>, suffix: Vec<u8> },
    Scalar(Vec<u8>, Style),
}

#[derive(Clone)]
pub(super) struct Token {
    pub kind: Kind,
    pub start: Mark,
    pub end: Mark,
}

/// A place where a key without `?` can begin. Only the colon after it tells.
#[derive(Clone, Copy, Default)]
struct SimpleKey {
    possible: bool,
    required: bool,
    token: usize,
    mark: Mark,
}

pub(super) struct Scanner<'a> {
    pub reader: Reader<'a>,
    pub problem: Problem,
    pub mark: Mark,
    /// Line breaks since the last character that is no blank.
    pub newlines: isize,
    pub tokens: Vec<Token>,
    head: usize,
    parsed: usize,
    available: bool,
    started: bool,
    pub indent: isize,
    indents: Vec<isize>,
    pub simple_key_allowed: bool,
    simple_keys: Vec<SimpleKey>,
    simple_keys_by_token: BTreeMap<usize, usize>,
    pub flow_level: usize,
    pub comments: Vec<Comment>,
    pub comments_head: usize,
}

impl<'a> Scanner<'a> {
    pub fn new(source: &'a [u8]) -> Self {
        Self {
            reader: Reader::new(source),
            problem: Problem::default(),
            mark: Mark::default(),
            newlines: 0,
            tokens: Vec::new(),
            head: 0,
            parsed: 0,
            available: false,
            started: false,
            indent: 0,
            indents: Vec::new(),
            simple_key_allowed: false,
            simple_keys: Vec::new(),
            simple_keys_by_token: BTreeMap::new(),
            flow_level: 0,
            comments: Vec::new(),
            comments_head: 0,
        }
    }

    pub fn need(&mut self, length: usize) -> Res {
        self.reader.need(length, &mut self.problem)
    }

    pub fn fail<T>(&mut self, context: Mark, text: impl Into<String>) -> Res<T> {
        self.problem = Problem {
            source: Source::Scanner,
            context: context.line,
            line: self.mark.line,
            text: text.into(),
        };
        Err(Failed)
    }

    pub fn is_blank(&self, n: usize) -> bool {
        matches!(self.reader.at(n), b' ' | b'\t')
    }

    pub fn is_break(&self, n: usize) -> bool {
        match self.reader.at(n) {
            b'\r' | b'\n' => true,
            0xc2 => self.reader.at(n + 1) == 0x85,
            0xe2 => self.reader.at(n + 1) == 0x80 && matches!(self.reader.at(n + 2), 0xa8 | 0xa9),
            _ => false,
        }
    }

    pub fn is_breakz(&self, n: usize) -> bool {
        self.reader.at(n) == 0 || self.is_break(n)
    }

    pub fn is_blankz(&self, n: usize) -> bool {
        self.is_blank(n) || self.is_breakz(n)
    }

    pub fn is_alpha(&self) -> bool {
        matches!(self.reader.at(0), b'0'..=b'9' | b'A'..=b'Z' | b'a'..=b'z' | b'_' | b'-')
    }

    fn width(&self) -> usize {
        match self.reader.at(0) {
            0x00..=0x7f => 1,
            0xc0..=0xdf => 2,
            0xe0..=0xef => 3,
            _ => 4,
        }
    }

    pub fn skip(&mut self) {
        if !self.is_blank(0) {
            self.newlines = 0;
        }
        self.advance(self.width());
    }

    fn advance(&mut self, width: usize) {
        self.mark.index += 1;
        self.mark.column += 1;
        self.reader.unread = self.reader.unread.saturating_sub(1);
        self.reader.pos += width;
    }

    pub fn read(&mut self, text: &mut Vec<u8>) {
        if !self.is_blank(0) {
            self.newlines = 0;
        }
        let (pos, width) = (self.reader.pos, self.width());
        text.extend_from_slice(&self.reader.buffer[pos..pos + width]);
        self.advance(width);
    }

    pub fn skip_line(&mut self) {
        self.read_line(&mut Vec::new());
    }

    /// Every line break becomes a line feed, except for the two that Unicode calls
    /// separators.
    pub fn read_line(&mut self, text: &mut Vec<u8>) {
        if !self.is_break(0) {
            return;
        }
        match self.reader.at(0) {
            b'\r' if self.reader.at(1) == b'\n' => {
                text.push(b'\n');
                self.advance(1);
                self.advance(1);
            }
            0xe2 => {
                text.extend([0xe2, 0x80, self.reader.at(2)]);
                self.advance(3);
            }
            _ => {
                text.push(b'\n');
                self.advance(self.width());
            }
        }
        self.mark.column = 0;
        self.mark.line += 1;
        self.newlines += 1;
    }

    /// The next token, after reading as far ahead as its meaning needs.
    pub fn peek(&mut self) -> Res<&Token> {
        if !self.available {
            self.fetch_more()?;
        }
        Ok(&self.tokens[self.head])
    }

    pub fn skip_token(&mut self) {
        self.available = false;
        self.parsed += 1;
        self.head += 1;
        if self.head > 4096 {
            self.tokens.drain(..self.head - 8);
            self.head = 8;
        }
    }

    /// Without a place, which a token that is gone does not have, this is the last one.
    fn insert(&mut self, at: Option<usize>, kind: Kind, start: Mark, end: Mark) {
        let token = Token { kind, start, end };
        match at {
            Some(at) => self.tokens.insert(self.head + at, token),
            None => self.tokens.push(token),
        }
    }

    fn fetch_more(&mut self) -> Res {
        loop {
            // A comment belongs to one of two tokens, so look two tokens ahead.
            if self.head + 2 < self.tokens.len() {
                match self.simple_keys_by_token.get(&self.parsed).copied() {
                    None => break,
                    Some(key) if !self.is_valid(key)? => break,
                    Some(_) => {}
                }
            }
            self.fetch_next()?;
        }
        self.available = true;
        Ok(())
    }

    fn fetch_next(&mut self) -> Res {
        self.need(1)?;
        if !self.started {
            self.started = true;
            self.indent = -1;
            self.simple_keys.push(SimpleKey::default());
            self.simple_key_allowed = true;
            self.insert(None, Kind::StreamStart, self.mark, self.mark);
            return Ok(());
        }
        let scan = self.mark;
        self.skip_to_token()?;
        self.unroll(self.mark.column, scan);
        self.need(4)?;
        let (first, at_start) = (self.reader.at(0), self.mark.column == 0);
        if first == 0 {
            return self.stream_end();
        }
        if at_start && first == b'%' {
            self.end_block()?;
            let (kind, start, end) = self.directive()?;
            self.insert(None, kind, start, end);
            return Ok(());
        }
        if let Some(kind) = at_start.then(|| self.document_indicator()).flatten() {
            self.end_block()?;
            let start = self.mark;
            for _ in 0..3 {
                self.skip();
            }
            self.insert(None, kind, start, self.mark);
            return Ok(());
        }
        // A comment after one of these belongs to the token before it.
        let separator = if self.flow_level == 0 { b':' } else { b',' };
        let comment = match self.tokens.last() {
            Some(last) if first == separator => last.start,
            _ => self.mark,
        };
        self.fetch(first)?;
        if !matches!(self.tokens.last(), Some(last) if last.kind == Kind::BlockEntry) {
            self.line_comment(comment)?;
        }
        Ok(())
    }

    /// `---` or `...` with a blank after it.
    pub fn document_indicator(&self) -> Option<Kind> {
        let first = self.reader.at(0);
        let same = first == self.reader.at(1) && first == self.reader.at(2) && self.is_blankz(3);
        match first {
            b'-' if same => Some(Kind::DocumentStart),
            b'.' if same => Some(Kind::DocumentEnd),
            _ => None,
        }
    }

    fn fetch(&mut self, first: u8) -> Res {
        let flow = self.flow_level > 0;
        match first {
            b'[' => self.flow_start(Kind::FlowSequenceStart),
            b'{' => self.flow_start(Kind::FlowMappingStart),
            b']' => self.flow_end(Kind::FlowSequenceEnd),
            b'}' => self.flow_end(Kind::FlowMappingEnd),
            b',' => {
                self.remove_simple_key()?;
                self.simple_key_allowed = true;
                self.indicator(Kind::FlowEntry);
                Ok(())
            }
            b'-' if self.is_blankz(1) => {
                if !flow {
                    self.start_block(
                        Kind::BlockSequenceStart,
                        "block sequence entries are not allowed in this context",
                    )?;
                }
                self.remove_simple_key()?;
                self.simple_key_allowed = true;
                self.indicator(Kind::BlockEntry);
                Ok(())
            }
            b'?' if flow || self.is_blankz(1) => {
                if !flow {
                    self.start_block(
                        Kind::BlockMappingStart,
                        "mapping keys are not allowed in this context",
                    )?;
                }
                self.remove_simple_key()?;
                self.simple_key_allowed = !flow;
                self.indicator(Kind::Key);
                Ok(())
            }
            b':' if flow || self.is_blankz(1) => self.value(),
            b'*' | b'&' => {
                self.save_simple_key()?;
                self.simple_key_allowed = false;
                let (kind, start, end) = self.anchor(first == b'&')?;
                self.insert(None, kind, start, end);
                Ok(())
            }
            b'!' => {
                self.save_simple_key()?;
                self.simple_key_allowed = false;
                let (kind, start, end) = self.tag()?;
                self.insert(None, kind, start, end);
                Ok(())
            }
            b'|' | b'>' if !flow => {
                self.remove_simple_key()?;
                self.simple_key_allowed = true;
                let (kind, start, end) = self.block_scalar(first == b'|')?;
                self.insert(None, kind, start, end);
                Ok(())
            }
            b'\'' | b'"' => {
                self.save_simple_key()?;
                self.simple_key_allowed = false;
                let (kind, start, end) = self.quoted_scalar(first == b'\'')?;
                self.insert(None, kind, start, end);
                Ok(())
            }
            _ if self.starts_plain(first) => {
                self.save_simple_key()?;
                self.simple_key_allowed = false;
                let (kind, start, end) = self.plain_scalar()?;
                self.insert(None, kind, start, end);
                Ok(())
            }
            _ => self.fail(self.mark, "found character that cannot start any token"),
        }
    }

    fn starts_plain(&self, first: u8) -> bool {
        match first {
            b'-' => !self.is_blank(1),
            b'?' | b':' => self.flow_level == 0 && !self.is_blankz(1),
            b',' | b'[' | b']' | b'{' | b'}' | b'#' | b'&' | b'*' | b'!' | b'|' | b'>' | b'\''
            | b'"' | b'%' | b'@' | b'`' => false,
            _ => !self.is_blankz(0),
        }
    }

    fn indicator(&mut self, kind: Kind) {
        let start = self.mark;
        self.skip();
        self.insert(None, kind, start, self.mark);
    }

    fn start_block(&mut self, kind: Kind, refusal: &'static str) -> Res {
        if !self.simple_key_allowed {
            return self.fail(self.mark, refusal);
        }
        self.roll(self.mark.column, None, kind, self.mark)
    }

    fn flow_start(&mut self, kind: Kind) -> Res {
        self.save_simple_key()?;
        self.simple_keys.push(SimpleKey {
            token: self.parsed + (self.tokens.len() - self.head),
            mark: self.mark,
            ..SimpleKey::default()
        });
        self.flow_level += 1;
        if self.flow_level > DEPTH {
            return self.fail(self.mark, format!("exceeded max depth of {DEPTH}"));
        }
        self.simple_key_allowed = true;
        self.indicator(kind);
        Ok(())
    }

    fn flow_end(&mut self, kind: Kind) -> Res {
        self.remove_simple_key()?;
        if self.flow_level > 0 {
            self.flow_level -= 1;
            if let Some(last) = self.simple_keys.pop() {
                self.simple_keys_by_token.remove(&last.token);
            }
        }
        self.simple_key_allowed = false;
        self.indicator(kind);
        Ok(())
    }

    fn value(&mut self) -> Res {
        let last = self.simple_keys.len() - 1;
        if self.is_valid(last)? {
            let key = self.simple_keys[last];
            let at = key.token.checked_sub(self.parsed);
            self.insert(at, Kind::Key, key.mark, key.mark);
            self.roll(
                key.mark.column,
                Some(key.token),
                Kind::BlockMappingStart,
                key.mark,
            )?;
            self.simple_keys[last].possible = false;
            self.simple_keys_by_token.remove(&key.token);
            self.simple_key_allowed = false;
        } else {
            if self.flow_level == 0 {
                self.start_block(
                    Kind::BlockMappingStart,
                    "mapping values are not allowed in this context",
                )?;
            }
            self.simple_key_allowed = self.flow_level == 0;
        }
        self.indicator(Kind::Value);
        Ok(())
    }

    fn stream_end(&mut self) -> Res {
        if self.mark.column != 0 {
            self.mark.column = 0;
            self.mark.line += 1;
        }
        self.end_block()?;
        self.insert(None, Kind::StreamEnd, self.mark, self.mark);
        Ok(())
    }

    fn end_block(&mut self) -> Res {
        self.unroll(-1, self.mark);
        self.remove_simple_key()?;
        self.simple_key_allowed = false;
        Ok(())
    }
}

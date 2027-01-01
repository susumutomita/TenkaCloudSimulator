//! The characters and tokens of YAML. This follows scannerc.go and readerc.go
//! of go.yaml.in/yaml/v3, so that authors read the same errors at the same lines.
//! Copyright (c) 2011-2019 Canonical Ltd, (c) 2006-2010 Kirill Simonov, MIT.
use std::collections::BTreeMap;

#[derive(Clone, Copy, Default)]
pub(super) struct Mark {
    pub index: i64,
    pub line: i64,
    pub column: i64,
}

#[derive(Clone, Copy, PartialEq)]
pub(super) enum Kind {
    StreamStart,
    StreamEnd,
    Version,
    TagDirective,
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
    Alias,
    Anchor,
    Tag,
    Scalar,
}

#[derive(Clone)]
pub(super) struct Token {
    pub kind: Kind,
    pub start: Mark,
    pub end: Mark,
    /// The text of a scalar or an anchor, or the handle of a tag.
    pub value: Vec<u8>,
    /// The rest of a tag, or the prefix of a tag directive.
    pub suffix: Vec<u8>,
    pub plain: bool,
    pub version: (i8, i8),
}

/// A key that can turn out to be one when its colon comes.
#[derive(Clone, Copy, Default)]
struct Simple {
    possible: bool,
    required: bool,
    token: usize,
    mark: Mark,
}

/// Comments have no meaning, but the parser looks further because of them.
#[derive(Default)]
pub(super) struct Comment {
    scan: Mark,
    pub token: Mark,
    start: Mark,
    end: Mark,
    pub head: Vec<u8>,
    pub line: Vec<u8>,
    pub foot: Vec<u8>,
}

/// Why the source is not YAML.
pub(super) struct Problem {
    pub text: String,
    pub line: i64,
}

const CHUNK: usize = 512;
const DEEPEST: usize = 10_000;

#[derive(Default)]
pub(super) struct Scanner {
    text: Vec<u8>,
    end: usize,
    pos: usize,
    /// Where the buffer began when it was last filled.
    base: usize,
    unread: usize,
    /// What is decoded, and what is read. A character that is not allowed is
    /// noticed when its chunk is decoded.
    decoded: usize,
    filled: usize,
    over: bool,
    forbidden: usize,

    pub error: Option<Problem>,
    mark: Mark,
    newlines: i64,
    pub comments: Vec<Comment>,
    started: bool,
    pub ended: bool,
    flow: usize,
    pub tokens: Vec<Token>,
    pub head: usize,
    room: usize,
    pub available: bool,
    pub parsed: usize,
    indent: i64,
    indents: Vec<i64>,
    simple_allowed: bool,
    simples: Vec<Simple>,
    by_token: BTreeMap<usize, usize>,
}

fn width(byte: u8) -> usize {
    match byte {
        0xF0..=0xF7 => 4,
        0xE0..=0xEF => 3,
        0xC0..=0xDF => 2,
        0x80.. => 0,
        _ => 1,
    }
}

fn allowed(c: char) -> bool {
    matches!(c, '\t' | '\n' | '\r' | ' '..='~' | '\u{85}' | '\u{A0}'..='\u{FFFD}' | '\u{10000}'..)
}

impl Scanner {
    pub fn new(source: &str) -> Self {
        let text = source.strip_prefix('\u{FEFF}').unwrap_or(source);
        let forbidden = text.char_indices().find(|(_, c)| !allowed(*c));
        let bom = source.len() - text.len();
        Self {
            end: text.len(),
            filled: text.len().min(CHUNK - bom),
            over: source.len() < 3,
            forbidden: forbidden.map_or(usize::MAX, |(at, _)| at),
            text: text.as_bytes().to_vec(),
            room: 16,
            ..Self::default()
        }
    }
    fn fail<T>(&mut self, context: Mark, text: impl Into<String>) -> Option<T> {
        // The line of the context counts unless it is the first.
        let line = if context.line != 0 {
            context.line
        } else {
            self.mark.line
        };
        self.error = Some(Problem {
            text: text.into(),
            line: if line == 0 { 0 } else { line + 1 },
        });
        None
    }
    fn boundary(&self) -> usize {
        let mut at = self.filled;
        while at < self.end && self.text[at] & 0xC0 == 0x80 {
            at -= 1;
        }
        at
    }
    /// Makes sure that so many characters are in the buffer, zeros after the end.
    fn ensure(&mut self, count: usize) -> Option<()> {
        if self.unread >= count {
            return Some(());
        }
        self.base = self.pos;
        while self.unread < count {
            if self.decoded == self.boundary() && !self.over {
                let next = (self.decoded + CHUNK).min(self.end);
                self.over = next == self.filled;
                self.filled = next;
            }
            let to = self.boundary();
            if self.forbidden < to {
                self.error = Some(Problem {
                    text: "control characters are not allowed".into(),
                    line: 0,
                });
                return None;
            }
            let starts = |b: &&u8| **b & 0xC0 != 0x80;
            self.unread += self.text[self.decoded..to].iter().filter(starts).count();
            self.decoded = to;
            if self.over {
                self.unread += 1;
                break;
            }
        }
        Some(())
    }
    fn at(&self, offset: usize) -> u8 {
        self.text.get(self.pos + offset).copied().unwrap_or(0)
    }
    fn is(&self, offset: usize, any: &[u8]) -> bool {
        any.contains(&self.at(offset))
    }
    fn blank(&self, offset: usize) -> bool {
        self.is(offset, b" \t")
    }
    fn breaks(&self, offset: usize) -> bool {
        match self.at(offset) {
            b'\r' | b'\n' => true,
            0xC2 => self.at(offset + 1) == 0x85,
            0xE2 => self.at(offset + 1) == 0x80 && matches!(self.at(offset + 2), 0xA8 | 0xA9),
            _ => false,
        }
    }
    fn breakz(&self, offset: usize) -> bool {
        self.at(offset) == 0 || self.breaks(offset)
    }
    fn blankz(&self, offset: usize) -> bool {
        self.blank(offset) || self.breakz(offset)
    }
    fn alpha(&self) -> bool {
        self.at(0).is_ascii_alphanumeric() || self.is(0, b"_-")
    }
    fn indicator(&self) -> bool {
        let three = [self.at(0), self.at(1), self.at(2)];
        self.mark.column == 0 && (three == *b"---" || three == *b"...") && self.blankz(3)
    }
    fn skip(&mut self) {
        if !self.blank(0) {
            self.newlines = 0;
        }
        self.mark.index += 1;
        self.mark.column += 1;
        self.unread = self.unread.saturating_sub(1);
        self.pos += width(self.at(0)).max(1);
    }
    fn skip_line(&mut self) {
        let mut nothing = Vec::new();
        self.read_line(&mut nothing);
    }
    fn read(&mut self, to: &mut Vec<u8>) {
        let from = self.pos;
        self.skip();
        to.extend_from_slice(self.text.get(from..self.pos).unwrap_or_default());
    }
    fn read_line(&mut self, to: &mut Vec<u8>) {
        if !self.breaks(0) {
            return;
        }
        let bytes = match self.at(0) {
            b'\r' if self.at(1) == b'\n' => {
                self.mark.index += 1;
                self.unread = self.unread.saturating_sub(1);
                2
            }
            first => width(first),
        };
        if bytes == 3 {
            to.extend_from_slice(&self.text[self.pos..self.pos + 3]);
        } else {
            to.push(b'\n');
        }
        self.pos += bytes;
        self.mark.index += 1;
        self.mark.column = 0;
        self.mark.line += 1;
        self.unread = self.unread.saturating_sub(1);
        self.newlines += 1;
    }
    fn skip_blanks(&mut self) -> Option<()> {
        self.ensure(1)?;
        while self.blank(0) {
            self.skip();
            self.ensure(1)?;
        }
        Some(())
    }

    fn insert(&mut self, at: Option<usize>, token: Token) {
        if self.head > 0 && self.tokens.len() == self.room {
            self.tokens.drain(..self.head);
            self.head = 0;
        } else if self.tokens.len() == self.room {
            self.room *= 2;
        }
        let at = at.map_or(self.tokens.len(), |at| {
            (self.head + at).min(self.tokens.len())
        });
        self.tokens.insert(at, token);
    }
    fn token(&self, kind: Kind, start: Mark) -> Token {
        Token {
            kind,
            start,
            end: self.mark,
            value: Vec::new(),
            suffix: Vec::new(),
            plain: false,
            version: (0, 0),
        }
    }
    /// Adds a token of so many characters.
    fn sign(&mut self, kind: Kind, count: usize) {
        let start = self.mark;
        for _ in 0..count {
            self.skip();
        }
        let token = self.token(kind, start);
        self.insert(None, token);
    }

    pub fn fetch_more(&mut self) -> Option<()> {
        loop {
            if self.head + 2 < self.tokens.len() {
                let Some(key) = self.by_token.get(&self.parsed).copied() else {
                    break;
                };
                if !self.valid(key)? {
                    break;
                }
            }
            self.fetch_next()?;
        }
        self.available = true;
        Some(())
    }

    fn fetch_next(&mut self) -> Option<()> {
        self.ensure(1)?;
        if !self.started {
            self.indent = -1;
            self.simples.push(Simple::default());
            self.simple_allowed = true;
            self.started = true;
            self.sign(Kind::StreamStart, 0);
            return Some(());
        }
        let before = self.mark;
        self.next_token()?;
        self.unroll(self.mark.column, before);
        self.ensure(4)?;
        if self.at(0) == 0 {
            if self.mark.column != 0 {
                self.mark.column = 0;
                self.mark.line += 1;
            }
            self.end_block()?;
            self.sign(Kind::StreamEnd, 0);
            return Some(());
        }
        if self.mark.column == 0 && self.at(0) == b'%' {
            self.end_block()?;
            let token = self.directive()?;
            self.insert(None, token);
            return Some(());
        }
        if self.indicator() {
            self.end_block()?;
            let kind = if self.at(0) == b'-' {
                Kind::DocumentStart
            } else {
                Kind::DocumentEnd
            };
            self.sign(kind, 3);
            return Some(());
        }
        let mut comment = self.mark;
        if let Some(last) = self.tokens.last()
            && self.at(0) == if self.flow == 0 { b':' } else { b',' }
        {
            comment = last.start;
        }
        self.fetch_token()?;
        if self
            .tokens
            .last()
            .is_some_and(|t| t.kind == Kind::BlockEntry)
        {
            return Some(());
        }
        self.line_comment(comment)
    }

    fn fetch_token(&mut self) -> Option<()> {
        let flow = self.flow > 0;
        match self.at(0) {
            b'[' | b'{' => {
                self.save_simple()?;
                self.simples.push(Simple {
                    token: self.parsed + (self.tokens.len() - self.head),
                    mark: self.mark,
                    ..Simple::default()
                });
                self.flow += 1;
                if self.flow > DEEPEST {
                    return self.fail(self.mark, format!("exceeded max depth of {DEEPEST}"));
                }
                self.simple_allowed = true;
                let list = self.at(0) == b'[';
                self.sign(
                    if list {
                        Kind::FlowSequenceStart
                    } else {
                        Kind::FlowMappingStart
                    },
                    1,
                );
            }
            b']' | b'}' => {
                self.remove_simple()?;
                if flow {
                    self.flow -= 1;
                    if let Some(key) = self.simples.pop() {
                        self.by_token.remove(&key.token);
                    }
                }
                self.simple_allowed = false;
                let list = self.at(0) == b']';
                self.sign(
                    if list {
                        Kind::FlowSequenceEnd
                    } else {
                        Kind::FlowMappingEnd
                    },
                    1,
                );
            }
            b',' => {
                self.remove_simple()?;
                self.simple_allowed = true;
                self.sign(Kind::FlowEntry, 1);
            }
            b'-' if self.blankz(1) => {
                if !flow {
                    if !self.simple_allowed {
                        return self.fail(
                            self.mark,
                            "block sequence entries are not allowed in this context",
                        );
                    }
                    self.roll(None, Kind::BlockSequenceStart, self.mark)?;
                }
                self.remove_simple()?;
                self.simple_allowed = true;
                self.sign(Kind::BlockEntry, 1);
            }
            b'?' if flow || self.blankz(1) => {
                if !flow {
                    if !self.simple_allowed {
                        return self
                            .fail(self.mark, "mapping keys are not allowed in this context");
                    }
                    self.roll(None, Kind::BlockMappingStart, self.mark)?;
                }
                self.remove_simple()?;
                self.simple_allowed = !flow;
                self.sign(Kind::Key, 1);
            }
            b':' if flow || self.blankz(1) => self.fetch_value()?,
            first @ (b'*' | b'&') => {
                self.save_simple()?;
                self.simple_allowed = false;
                let token = self.anchor(if first == b'*' {
                    Kind::Alias
                } else {
                    Kind::Anchor
                })?;
                self.insert(None, token);
            }
            b'!' => {
                self.save_simple()?;
                self.simple_allowed = false;
                let token = self.tag()?;
                self.insert(None, token);
            }
            first @ (b'|' | b'>') if !flow => {
                self.remove_simple()?;
                self.simple_allowed = true;
                let token = self.block_scalar(first == b'|')?;
                self.insert(None, token);
            }
            first @ (b'\'' | b'"') => {
                self.save_simple()?;
                self.simple_allowed = false;
                let token = self.quoted_scalar(first == b'\'')?;
                self.insert(None, token);
            }
            first => {
                let plain = !(self.blankz(0) || b"-?:,[]{}#&*!|>'\"%@`".contains(&first))
                    || first == b'-' && !self.blank(1)
                    || !flow && matches!(first, b'?' | b':') && !self.blankz(1);
                if !plain {
                    return self.fail(self.mark, "found character that cannot start any token");
                }
                self.save_simple()?;
                self.simple_allowed = false;
                let token = self.plain_scalar()?;
                self.insert(None, token);
            }
        }
        Some(())
    }

    fn fetch_value(&mut self) -> Option<()> {
        let last = self.simples.len() - 1;
        if self.valid(last)? {
            let key = self.simples[last];
            let mut token = self.token(Kind::Key, key.mark);
            token.end = key.mark;
            let at = key.token.checked_sub(self.parsed);
            self.insert(at, token);
            self.roll(at, Kind::BlockMappingStart, key.mark)?;
            self.simples[last].possible = false;
            self.by_token.remove(&key.token);
            self.simple_allowed = false;
        } else {
            if self.flow == 0 {
                if !self.simple_allowed {
                    return self.fail(self.mark, "mapping values are not allowed in this context");
                }
                self.roll(None, Kind::BlockMappingStart, self.mark)?;
            }
            self.simple_allowed = self.flow == 0;
        }
        self.sign(Kind::Value, 1);
        Some(())
    }

    fn valid(&mut self, key: usize) -> Option<bool> {
        let Some(key) = self.simples.get_mut(key).filter(|k| k.possible) else {
            return Some(false);
        };
        if key.mark.line < self.mark.line || key.mark.index + 1024 < self.mark.index {
            if key.required {
                let mark = key.mark;
                return self.fail(mark, "could not find expected ':'");
            }
            key.possible = false;
            return Some(false);
        }
        Some(true)
    }
    fn save_simple(&mut self) -> Option<()> {
        if !self.simple_allowed {
            return Some(());
        }
        let key = Simple {
            possible: true,
            required: self.flow == 0 && self.indent == self.mark.column,
            token: self.parsed + (self.tokens.len() - self.head),
            mark: self.mark,
        };
        self.remove_simple()?;
        let last = self.simples.len() - 1;
        self.simples[last] = key;
        self.by_token.insert(key.token, last);
        Some(())
    }
    fn remove_simple(&mut self) -> Option<()> {
        let Some(key) = self.simples.last_mut().filter(|k| k.possible) else {
            return Some(());
        };
        if key.required {
            let mark = key.mark;
            return self.fail(mark, "could not find expected ':'");
        }
        key.possible = false;
        self.by_token.remove(&key.token);
        Some(())
    }
    fn end_block(&mut self) -> Option<()> {
        self.unroll(-1, self.mark);
        self.remove_simple()?;
        self.simple_allowed = false;
        Some(())
    }

    /// Begins a list or a map when its first entry stands further right.
    fn roll(&mut self, at: Option<usize>, kind: Kind, mark: Mark) -> Option<()> {
        if self.flow > 0 || self.indent >= mark.column {
            return Some(());
        }
        self.indents.push(self.indent);
        self.indent = mark.column;
        if self.indents.len() > DEEPEST {
            let key = self.simples.last().map_or(mark, |k| k.mark);
            return self.fail(key, format!("exceeded max depth of {DEEPEST}"));
        }
        let mut token = self.token(kind, mark);
        token.end = mark;
        self.insert(at, token);
        Some(())
    }
    /// Ends the lists and maps that stand further right.
    fn unroll(&mut self, column: i64, before: Mark) {
        if self.flow > 0 {
            return;
        }
        let mut mark = before;
        mark.index -= 1;
        while self.indent > column {
            let mut stop = mark.index;
            for comment in self.comments.iter().rev() {
                if comment.end.index < stop {
                    break;
                }
                if comment.start.column == self.indent + 1 {
                    mark = comment.start;
                }
                stop = comment.scan.index;
            }
            let mut token = self.token(Kind::BlockEnd, mark);
            token.end = mark;
            self.insert(None, token);
            self.indent = self.indents.pop().unwrap_or(-1);
        }
    }

    fn next_token(&mut self) -> Option<()> {
        let before = self.mark;
        loop {
            self.ensure(1)?;
            let first = self.text.get(self.base..self.base + 3);
            if self.mark.column == 0 && first == Some(&[0xEF, 0xBB, 0xBF]) {
                self.skip();
            }
            self.ensure(1)?;
            while self.at(0) == b' '
                || (self.flow > 0 || !self.simple_allowed) && self.at(0) == b'\t'
            {
                self.skip();
                self.ensure(1)?;
            }
            let breaks = self.breaks(0);
            if let [.., a, b] = self.tokens.as_slice()
                && a.kind == Kind::BlockSequenceStart
                && b.kind == Kind::BlockEntry
                && let Some(comment) = self.comments.last_mut()
                && !comment.line.is_empty()
                && !breaks
            {
                comment.head = std::mem::take(&mut comment.line);
                if comment.start.line == self.mark.line - 1 {
                    comment.token = self.mark;
                }
            }
            if self.at(0) == b'#' {
                self.block_comments(before)?;
            }
            if !self.breaks(0) {
                return Some(());
            }
            self.ensure(2)?;
            self.skip_line();
            if self.flow == 0 {
                self.simple_allowed = true;
            }
        }
    }

    fn directive(&mut self) -> Option<Token> {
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
    fn skip_rest(&mut self) -> Option<()> {
        while !self.breakz(0) {
            self.skip();
            self.ensure(1)?;
        }
        Some(())
    }
    fn end_line(&mut self, start: Mark) -> Option<()> {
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

    fn anchor(&mut self, kind: Kind) -> Option<Token> {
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

    fn tag(&mut self) -> Option<Token> {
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
    fn hex(&self, offset: usize) -> Option<u32> {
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

mod scalar;

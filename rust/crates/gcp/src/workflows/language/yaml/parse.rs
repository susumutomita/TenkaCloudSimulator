//! The events of YAML. This follows parserc.go of go.yaml.in/yaml/v3.
//! Copyright (c) 2011-2019 Canonical Ltd, (c) 2006-2010 Kirill Simonov, MIT.
use super::scan::{Kind, Mark, Problem, Scanner, Token};

#[derive(Clone, Copy, PartialEq)]
pub(super) enum What {
    Nothing,
    StreamStart,
    StreamEnd,
    DocumentStart,
    DocumentEnd,
    Alias,
    Scalar,
    SequenceStart,
    SequenceEnd,
    MappingStart,
    MappingEnd,
}

pub(super) struct Event {
    pub what: What,
    pub start: Mark,
    pub anchor: Option<Vec<u8>>,
    pub tag: Vec<u8>,
    pub value: Vec<u8>,
    /// Without quotes, and not a block.
    pub plain: bool,
}

#[derive(Clone, Copy, Default)]
enum State {
    #[default]
    StreamStart,
    ImplicitDocumentStart,
    DocumentStart,
    DocumentContent,
    DocumentEnd,
    BlockNode,
    BlockSequenceFirst,
    BlockSequence,
    IndentlessSequence,
    BlockMappingFirst,
    BlockMappingKey,
    BlockMappingValue,
    FlowSequenceFirst,
    FlowSequence,
    FlowPairKey,
    FlowPairValue,
    FlowPairEnd,
    FlowMappingFirst,
    FlowMappingKey,
    FlowMappingValue,
    FlowMappingEmptyValue,
    End,
}

pub(super) struct Parser {
    scanner: Scanner,
    state: State,
    states: Vec<State>,
    marks: Vec<Mark>,
    tags: Vec<(Vec<u8>, Vec<u8>)>,
    seen: usize,
    head: Vec<u8>,
}

const STANDARD: &[u8] = b"tag:yaml.org,2002:";

fn event(what: What, start: Mark) -> Event {
    Event {
        what,
        start,
        anchor: None,
        tag: Vec::new(),
        value: Vec::new(),
        plain: true,
    }
}

impl Parser {
    pub fn new(source: &str) -> Self {
        Self {
            scanner: Scanner::new(source),
            state: State::default(),
            states: Vec::new(),
            marks: Vec::new(),
            tags: Vec::new(),
            seen: 0,
            head: Vec::new(),
        }
    }
    pub fn next(&mut self) -> Result<Event, Problem> {
        let made = if self.scanner.ended || matches!(self.state, State::End) {
            Some(event(What::Nothing, Mark::default()))
        } else {
            self.step()
        };
        match (self.scanner.error.take(), made) {
            (None, Some(event)) => Ok(event),
            (Some(problem), _) => Err(problem),
            (None, None) => Err(Problem {
                text: "unknown problem parsing YAML content".into(),
                line: 0,
            }),
        }
    }
    fn fail<T>(&mut self, context: Mark, text: &str, problem: Mark) -> Option<T> {
        // The package counts these lines from zero.
        self.scanner.error = Some(Problem {
            text: text.into(),
            line: if context.line != 0 {
                context.line
            } else {
                problem.line
            },
        });
        None
    }
    fn peek(&mut self) -> Option<Token> {
        if !self.scanner.available {
            self.scanner.fetch_more()?;
        }
        let token = self.scanner.tokens.get(self.scanner.head)?.clone();
        while let Some(comment) = self.scanner.comments.get_mut(self.seen)
            && token.start.index >= comment.token.index
        {
            if !comment.head.is_empty() {
                if token.kind == Kind::BlockEnd {
                    break;
                }
                if !self.head.is_empty() {
                    self.head.push(b'\n');
                }
                self.head.append(&mut comment.head);
            }
            *comment = Default::default();
            self.seen += 1;
        }
        Some(token)
    }
    fn skip(&mut self) {
        let scanner = &mut self.scanner;
        scanner.available = false;
        scanner.parsed += 1;
        scanner.ended = scanner
            .tokens
            .get(scanner.head)
            .is_some_and(|t| t.kind == Kind::StreamEnd);
        scanner.head += 1;
    }
    fn after(&mut self) -> Option<Token> {
        self.skip();
        self.peek()
    }
    fn back(&mut self) {
        self.state = self.states.pop().unwrap_or(State::End);
    }
    /// An event that takes all comments that were read.
    fn commented(&mut self, event: Event) -> Option<Event> {
        self.head.clear();
        Some(event)
    }
    fn empty(&mut self, state: State, mark: Mark) -> Option<Event> {
        self.state = state;
        Some(event(What::Scalar, mark))
    }
    fn node_then(&mut self, state: State, block: bool, indentless: bool) -> Option<Event> {
        self.states.push(state);
        self.node(block, indentless)
    }

    fn step(&mut self) -> Option<Event> {
        match self.state {
            State::StreamStart => {
                let token = self.peek()?;
                self.state = State::ImplicitDocumentStart;
                self.skip();
                Some(event(What::StreamStart, token.start))
            }
            State::ImplicitDocumentStart => self.document_start(true),
            State::DocumentStart => self.document_start(false),
            State::DocumentContent => {
                let token = self.peek()?;
                if matches!(
                    token.kind,
                    Kind::Version
                        | Kind::TagDirective
                        | Kind::DocumentStart
                        | Kind::DocumentEnd
                        | Kind::StreamEnd
                ) {
                    self.back();
                    return Some(event(What::Scalar, token.start));
                }
                self.node(true, false)
            }
            State::DocumentEnd => {
                let token = self.peek()?;
                if token.kind == Kind::DocumentEnd {
                    self.skip();
                }
                self.tags.clear();
                self.state = State::DocumentStart;
                self.commented(event(What::DocumentEnd, token.start))
            }
            State::BlockNode => self.node(true, false),
            State::BlockSequenceFirst | State::BlockSequence => self.block_sequence(),
            State::IndentlessSequence => self.indentless_sequence(),
            State::BlockMappingFirst | State::BlockMappingKey => self.block_mapping_key(),
            State::BlockMappingValue => {
                let token = self.peek()?;
                if token.kind != Kind::Value {
                    return self.empty(State::BlockMappingKey, token.start);
                }
                match self.after()?.kind {
                    Kind::Key | Kind::Value | Kind::BlockEnd => {
                        self.empty(State::BlockMappingKey, token.end)
                    }
                    _ => self.node_then(State::BlockMappingKey, true, true),
                }
            }
            State::FlowSequenceFirst | State::FlowSequence => self.flow_sequence(),
            State::FlowPairKey => {
                let token = self.peek()?;
                match token.kind {
                    Kind::Value | Kind::FlowEntry | Kind::FlowSequenceEnd => {
                        self.skip();
                        self.empty(State::FlowPairValue, token.end)
                    }
                    _ => self.node_then(State::FlowPairValue, false, false),
                }
            }
            State::FlowPairValue => {
                let token = self.peek()?;
                if token.kind == Kind::Value {
                    let next = self.after()?;
                    if !matches!(next.kind, Kind::FlowEntry | Kind::FlowSequenceEnd) {
                        return self.node_then(State::FlowPairEnd, false, false);
                    }
                }
                self.empty(State::FlowPairEnd, token.start)
            }
            State::FlowPairEnd => {
                let token = self.peek()?;
                self.state = State::FlowSequence;
                Some(event(What::MappingEnd, token.start))
            }
            State::FlowMappingFirst | State::FlowMappingKey => self.flow_mapping_key(),
            State::FlowMappingValue => {
                let mut token = self.peek()?;
                if token.kind == Kind::Value {
                    token = self.after()?;
                    if !matches!(token.kind, Kind::FlowEntry | Kind::FlowMappingEnd) {
                        return self.node_then(State::FlowMappingKey, false, false);
                    }
                }
                self.empty(State::FlowMappingKey, token.start)
            }
            State::FlowMappingEmptyValue => {
                let token = self.peek()?;
                self.empty(State::FlowMappingKey, token.start)
            }
            State::End => Some(event(What::Nothing, Mark::default())),
        }
    }

    fn document_start(&mut self, implicit: bool) -> Option<Event> {
        let mut token = self.peek()?;
        while !implicit && token.kind == Kind::DocumentEnd {
            token = self.after()?;
        }
        if token.kind == Kind::StreamEnd {
            self.state = State::End;
            self.skip();
            return Some(event(What::StreamEnd, token.start));
        }
        let bare = implicit
            && !matches!(
                token.kind,
                Kind::Version | Kind::TagDirective | Kind::DocumentStart
            );
        self.directives()?;
        if bare {
            self.states.push(State::DocumentEnd);
            // The comments before an empty line belong to the document.
            let head = &self.head;
            for i in (1..head.len()).rev() {
                if head[i] == b'\n' && (i == head.len() - 1 || head[i - 1] == b'\n') {
                    self.head.drain(..=i);
                    break;
                }
            }
            self.state = State::BlockNode;
            return Some(event(What::DocumentStart, token.start));
        }
        let next = self.peek()?;
        if next.kind != Kind::DocumentStart {
            return self.fail(
                Mark::default(),
                "did not find expected <document start>",
                next.start,
            );
        }
        self.states.push(State::DocumentEnd);
        self.state = State::DocumentContent;
        self.skip();
        Some(event(What::DocumentStart, token.start))
    }

    fn directives(&mut self) -> Option<()> {
        let mut versioned = false;
        let mut token = self.peek()?;
        while matches!(token.kind, Kind::Version | Kind::TagDirective) {
            let nowhere = Mark::default();
            if token.kind == Kind::Version {
                if versioned {
                    return self.fail(nowhere, "found duplicate %YAML directive", token.start);
                }
                if token.version != (1, 1) {
                    return self.fail(nowhere, "found incompatible YAML document", token.start);
                }
                versioned = true;
            } else {
                if self.tags.iter().any(|(handle, _)| *handle == token.value) {
                    return self.fail(nowhere, "found duplicate %TAG directive", token.start);
                }
                self.tags.push((token.value, token.suffix));
            }
            token = self.after()?;
        }
        for (handle, prefix) in [(&b"!"[..], &b"!"[..]), (b"!!", STANDARD)] {
            if !self.tags.iter().any(|(known, _)| known == handle) {
                self.tags.push((handle.to_vec(), prefix.to_vec()));
            }
        }
        Some(())
    }

    fn node(&mut self, block: bool, indentless: bool) -> Option<Event> {
        let mut token = self.peek()?;
        if token.kind == Kind::Alias {
            self.back();
            self.skip();
            let mut alias = event(What::Alias, token.start);
            alias.anchor = Some(token.value);
            return self.commented(alias);
        }
        let start = token.start;
        let (mut anchor, mut tag) = (None, None);
        for _ in 0..2 {
            match token.kind {
                Kind::Anchor if anchor.is_none() => anchor = Some(token.value),
                Kind::Tag if tag.is_none() => tag = Some((token.value, token.suffix, token.start)),
                _ => break,
            }
            token = self.after()?;
        }
        let tag = match tag {
            None => Vec::new(),
            Some((handle, suffix, _)) if handle.is_empty() => suffix,
            Some((handle, suffix, mark)) => {
                let known = self.tags.iter().find(|(known, _)| *known == handle);
                let full = known.map(|(_, prefix)| [prefix.as_slice(), &suffix].concat());
                match full.filter(|tag| !tag.is_empty()) {
                    Some(tag) => tag,
                    None => return self.fail(start, "found undefined tag handle", mark),
                }
            }
        };
        let marked = anchor.as_ref().is_some_and(|a| !a.is_empty()) || !tag.is_empty();
        let mut made = event(What::SequenceStart, start);
        (made.anchor, made.tag) = (anchor, tag);
        match token.kind {
            Kind::BlockEntry if indentless => self.state = State::IndentlessSequence,
            Kind::Scalar => {
                self.back();
                self.skip();
                (made.what, made.value, made.plain) = (What::Scalar, token.value, token.plain);
                return self.commented(made);
            }
            Kind::FlowSequenceStart => {
                self.state = State::FlowSequenceFirst;
                return self.commented(made);
            }
            Kind::FlowMappingStart => {
                self.state = State::FlowMappingFirst;
                made.what = What::MappingStart;
                return self.commented(made);
            }
            Kind::BlockSequenceStart if block => self.state = State::BlockSequenceFirst,
            Kind::BlockMappingStart if block => {
                self.state = State::BlockMappingFirst;
                made.what = What::MappingStart;
            }
            _ if marked => {
                self.back();
                made.what = What::Scalar;
            }
            _ => return self.fail(start, "did not find expected node content", token.start),
        }
        Some(made)
    }

    /// Skips the dash of an entry. A comment before a list or a map that
    /// begins behind it belongs to the entry.
    fn entry(&mut self) -> Option<Token> {
        let before = self.head.len();
        self.skip();
        if before > 0
            && let Some(Kind::BlockSequenceStart | Kind::BlockMappingStart) =
                self.peek().map(|t| t.kind)
        {
            let rest = self.head.get(before + 1..).unwrap_or_default().to_vec();
            self.head = rest;
        }
        self.peek()
    }
    fn block_sequence(&mut self) -> Option<Event> {
        if matches!(self.state, State::BlockSequenceFirst) {
            let token = self.peek()?;
            self.marks.push(token.start);
            self.skip();
        }
        let token = self.peek()?;
        match token.kind {
            Kind::BlockEntry => match self.entry()?.kind {
                Kind::BlockEntry | Kind::BlockEnd => self.empty(State::BlockSequence, token.end),
                _ => self.node_then(State::BlockSequence, true, false),
            },
            Kind::BlockEnd => {
                self.back();
                self.marks.pop();
                self.skip();
                Some(event(What::SequenceEnd, token.start))
            }
            _ => {
                let context = self.marks.pop().unwrap_or_default();
                self.fail(context, "did not find expected '-' indicator", token.start)
            }
        }
    }
    fn indentless_sequence(&mut self) -> Option<Event> {
        let token = self.peek()?;
        if token.kind != Kind::BlockEntry {
            self.back();
            return Some(event(What::SequenceEnd, token.start));
        }
        match self.entry()?.kind {
            Kind::BlockEntry | Kind::Key | Kind::Value | Kind::BlockEnd => {
                self.empty(State::IndentlessSequence, token.end)
            }
            _ => self.node_then(State::IndentlessSequence, true, false),
        }
    }
    fn block_mapping_key(&mut self) -> Option<Event> {
        if matches!(self.state, State::BlockMappingFirst) {
            let token = self.peek()?;
            self.marks.push(token.start);
            self.skip();
        }
        let token = self.peek()?;
        match token.kind {
            Kind::Key => match self.after()?.kind {
                Kind::Key | Kind::Value | Kind::BlockEnd => {
                    self.empty(State::BlockMappingValue, token.end)
                }
                _ => self.node_then(State::BlockMappingValue, true, true),
            },
            Kind::BlockEnd => {
                self.back();
                self.marks.pop();
                self.skip();
                self.commented(event(What::MappingEnd, token.start))
            }
            _ => {
                let context = self.marks.pop().unwrap_or_default();
                self.fail(context, "did not find expected key", token.start)
            }
        }
    }
    fn flow_sequence(&mut self) -> Option<Event> {
        let first = matches!(self.state, State::FlowSequenceFirst);
        if first {
            let token = self.peek()?;
            self.marks.push(token.start);
            self.skip();
        }
        let mut token = self.peek()?;
        if token.kind != Kind::FlowSequenceEnd {
            if !first {
                if token.kind != Kind::FlowEntry {
                    let context = self.marks.pop().unwrap_or_default();
                    return self.fail(context, "did not find expected ',' or ']'", token.start);
                }
                token = self.after()?;
            }
            if token.kind == Kind::Key {
                self.state = State::FlowPairKey;
                self.skip();
                return Some(event(What::MappingStart, token.start));
            }
            if token.kind != Kind::FlowSequenceEnd {
                return self.node_then(State::FlowSequence, false, false);
            }
        }
        self.back();
        self.marks.pop();
        self.skip();
        self.commented(event(What::SequenceEnd, token.start))
    }
    fn flow_mapping_key(&mut self) -> Option<Event> {
        let first = matches!(self.state, State::FlowMappingFirst);
        if first {
            let token = self.peek()?;
            self.marks.push(token.start);
            self.skip();
        }
        let mut token = self.peek()?;
        if token.kind != Kind::FlowMappingEnd {
            if !first {
                if token.kind != Kind::FlowEntry {
                    let context = self.marks.pop().unwrap_or_default();
                    return self.fail(context, "did not find expected ',' or '}'", token.start);
                }
                token = self.after()?;
            }
            if token.kind == Kind::Key {
                token = self.after()?;
                return match token.kind {
                    Kind::Value | Kind::FlowEntry | Kind::FlowMappingEnd => {
                        self.empty(State::FlowMappingValue, token.start)
                    }
                    _ => self.node_then(State::FlowMappingValue, false, false),
                };
            }
            if token.kind != Kind::FlowMappingEnd {
                return self.node_then(State::FlowMappingEmptyValue, false, false);
            }
        }
        self.back();
        self.marks.pop();
        self.skip();
        self.commented(event(What::MappingEnd, token.start))
    }
}

//! Turns tokens into events. A state names what comes next, as in libyaml.
mod flow;

use super::{
    Failed, Mark, Problem, Res, Source,
    scanner::{Kind, Scanner, Style, Token},
};

#[derive(Clone, Copy, PartialEq)]
enum State {
    StreamStart,
    ImplicitDocument,
    Document,
    Content,
    DocumentEnd,
    BlockNode,
    BlockEntry { first: bool },
    IndentlessEntry,
    BlockKey { first: bool },
    BlockValue,
    FlowEntry { first: bool },
    FlowPairKey,
    FlowPairValue,
    FlowPairEnd,
    FlowKey { first: bool },
    FlowValue { empty: bool },
    End,
}

/// What stands before a value. Both are empty if it has none.
#[derive(Default)]
pub(super) struct Properties {
    pub anchor: Vec<u8>,
    pub tag: Vec<u8>,
}

pub(super) enum Event {
    StreamStart,
    StreamEnd,
    DocumentStart,
    DocumentEnd,
    Alias(Vec<u8>),
    Scalar(Properties, Vec<u8>, Style),
    Sequence(Properties, Style),
    Mapping(Properties, Style),
    /// The end of a list or of a mapping.
    Close,
}

/// An event and the line that it begins on, counted from zero.
type Found = (Event, isize);

pub(super) struct Parser<'a> {
    scanner: Scanner<'a>,
    state: State,
    states: Vec<State>,
    marks: Vec<Mark>,
    tags: Vec<(Vec<u8>, Vec<u8>)>,
    head_comment: Vec<u8>,
}

fn empty(mark: Mark) -> Found {
    let event = Event::Scalar(Properties::default(), Vec::new(), Style::Plain);
    (event, mark.line)
}

impl<'a> Parser<'a> {
    pub fn new(source: &'a [u8]) -> Self {
        Self {
            scanner: Scanner::new(source),
            state: State::StreamStart,
            states: Vec::new(),
            marks: Vec::new(),
            tags: Vec::new(),
            head_comment: Vec::new(),
        }
    }

    pub fn problem(&self) -> &Problem {
        &self.scanner.problem
    }

    pub fn fail<T>(&mut self, context: Option<Mark>, text: &str, mark: Mark) -> Res<T> {
        let problem = &mut self.scanner.problem;
        problem.source = Source::Parser;
        problem.text = text.into();
        problem.line = mark.line;
        if let Some(context) = context {
            problem.context = context.line;
        }
        Err(Failed)
    }

    fn peek(&mut self) -> Res<Token> {
        let token = self.scanner.peek()?.clone();
        let Scanner {
            comments,
            comments_head,
            ..
        } = &mut self.scanner;
        while let Some(comment) = comments.get_mut(*comments_head)
            && token.start.index >= comment.token.index
        {
            if !comment.head.is_empty() {
                // It belongs to what follows the end of the block.
                if token.kind == Kind::BlockEnd {
                    break;
                }
                if !self.head_comment.is_empty() {
                    self.head_comment.push(b'\n');
                }
                self.head_comment.append(&mut comment.head);
            }
            *comment = Default::default();
            *comments_head += 1;
        }
        Ok(token)
    }

    fn next_token(&mut self) -> Res<Token> {
        self.scanner.skip_token();
        self.peek()
    }

    fn leave(&mut self) {
        self.state = self.states.pop().unwrap_or(State::End);
    }

    /// Keeps the place where a collection begins for a failure inside it.
    fn enter(&mut self, first: bool) -> Res<Token> {
        let token = self.peek()?;
        if !first {
            return Ok(token);
        }
        self.marks.push(token.start);
        self.next_token()
    }

    fn close(&mut self, token: &Token, comments: bool) -> Res<Found> {
        self.leave();
        self.marks.pop();
        if comments {
            self.head_comment.clear();
        }
        self.scanner.skip_token();
        Ok((Event::Close, token.start.line))
    }

    fn fail_inside<T>(&mut self, text: &str, mark: Mark) -> Res<T> {
        let context = self.marks.pop();
        self.fail(context, text, mark)
    }

    pub fn next(&mut self) -> Res<Found> {
        let found = match self.state {
            State::StreamStart => {
                let token = self.peek()?;
                self.state = State::ImplicitDocument;
                self.scanner.skip_token();
                Ok((Event::StreamStart, token.start.line))
            }
            State::ImplicitDocument => self.document_start(true),
            State::Document => self.document_start(false),
            State::Content => self.content(),
            State::DocumentEnd => {
                let token = self.peek()?;
                if token.kind == Kind::DocumentEnd {
                    self.scanner.skip_token();
                }
                self.tags.clear();
                self.state = State::Document;
                self.head_comment.clear();
                Ok((Event::DocumentEnd, token.start.line))
            }
            State::BlockNode => self.node(true, false),
            State::BlockEntry { first } => self.block_entry(first),
            State::IndentlessEntry => self.indentless_entry(),
            State::BlockKey { first } => self.block_key(first),
            State::BlockValue => self.block_value(),
            State::FlowEntry { first } => self.flow_entry(first),
            State::FlowPairKey => self.flow_pair_key(),
            State::FlowPairValue => self.flow_pair_value(),
            State::FlowPairEnd => {
                let token = self.peek()?;
                self.state = State::FlowEntry { first: false };
                Ok((Event::Close, token.start.line))
            }
            State::FlowKey { first } => self.flow_key(first),
            State::FlowValue { empty } => self.flow_value(empty),
            State::End => Ok((Event::StreamEnd, 0)),
        }?;
        // A step may go on after a failure. The text is refused all the same.
        if self.scanner.problem.source != Source::None {
            return Err(Failed);
        }
        Ok(found)
    }

    fn document_start(&mut self, implicit: bool) -> Res<Found> {
        let mut token = self.peek()?;
        while !implicit && token.kind == Kind::DocumentEnd {
            token = self.next_token()?;
        }
        let line = token.start.line;
        if token.kind == Kind::StreamEnd {
            self.state = State::End;
            self.scanner.skip_token();
            return Ok((Event::StreamEnd, line));
        }
        let explicit = matches!(
            token.kind,
            Kind::Version(..) | Kind::TagDirective { .. } | Kind::DocumentStart
        );
        token = self.directives()?;
        if implicit && !explicit {
            self.states.push(State::DocumentEnd);
            self.state = State::BlockNode;
            self.split_header();
            return Ok((Event::DocumentStart, line));
        }
        if token.kind != Kind::DocumentStart {
            return self.fail(None, "did not find expected <document start>", token.start);
        }
        self.states.push(State::DocumentEnd);
        self.state = State::Content;
        self.scanner.skip_token();
        Ok((Event::DocumentStart, line))
    }

    /// The part of a comment before its last empty line belongs to the document.
    fn split_header(&mut self) {
        let text = &self.head_comment;
        let last = text.len().saturating_sub(1);
        let cut = (1..=last)
            .rev()
            .find(|&i| text[i] == b'\n' && (i == last || text[i - 1] == b'\n'));
        if let Some(cut) = cut {
            self.head_comment.drain(..=cut);
        }
    }

    fn directives(&mut self) -> Res<Token> {
        let mut version = false;
        let mut token = self.peek()?;
        loop {
            match token.kind {
                Kind::Version(..) if version => {
                    return self.fail(None, "found duplicate %YAML directive", token.start);
                }
                Kind::Version(1, 1) => version = true,
                Kind::Version(..) => {
                    return self.fail(None, "found incompatible YAML document", token.start);
                }
                Kind::TagDirective { handle, prefix } => {
                    if self.tags.iter().any(|(known, _)| *known == handle) {
                        return self.fail(None, "found duplicate %TAG directive", token.start);
                    }
                    self.tags.push((handle, prefix));
                }
                _ => break,
            }
            token = self.next_token()?;
        }
        for (handle, prefix) in [("!", "!"), ("!!", "tag:yaml.org,2002:")] {
            if !self
                .tags
                .iter()
                .any(|(known, _)| known == handle.as_bytes())
            {
                self.tags.push((handle.into(), prefix.into()));
            }
        }
        Ok(token)
    }

    fn content(&mut self) -> Res<Found> {
        let token = self.peek()?;
        if matches!(
            token.kind,
            Kind::Version(..)
                | Kind::TagDirective { .. }
                | Kind::DocumentStart
                | Kind::DocumentEnd
                | Kind::StreamEnd
        ) {
            self.leave();
            return Ok(empty(token.start));
        }
        self.node(true, false)
    }

    fn node(&mut self, block: bool, indentless: bool) -> Res<Found> {
        let mut token = self.peek()?;
        let start = token.start;
        if let Kind::Alias(name) = token.kind {
            self.leave();
            self.head_comment.clear();
            self.scanner.skip_token();
            return Ok((Event::Alias(name), start.line));
        }
        let mut properties = Properties::default();
        let mut tag = None;
        loop {
            match token.kind {
                Kind::Anchor(name) if properties.anchor.is_empty() => properties.anchor = name,
                Kind::Tag { handle, suffix } if tag.is_none() => {
                    tag = Some((handle, suffix, token.start));
                }
                _ => break,
            }
            token = self.next_token()?;
        }
        if let Some((handle, suffix, mark)) = tag {
            properties.tag = if handle.is_empty() {
                suffix
            } else {
                let prefix = self.tags.iter().find(|(known, _)| *known == handle);
                prefix.map_or_else(Vec::new, |(_, prefix)| [&prefix[..], &suffix].concat())
            };
            if properties.tag.is_empty() && !handle.is_empty() {
                return self.fail(Some(start), "found undefined tag handle", mark);
            }
        }
        let collection = |first| (first, start.line);
        match token.kind {
            Kind::BlockEntry if indentless => {
                self.state = State::IndentlessEntry;
                Ok(collection(Event::Sequence(properties, Style::Plain)))
            }
            Kind::Scalar(text, style) => {
                self.leave();
                self.head_comment.clear();
                self.scanner.skip_token();
                Ok((Event::Scalar(properties, text, style), start.line))
            }
            Kind::FlowSequenceStart => {
                self.state = State::FlowEntry { first: true };
                self.head_comment.clear();
                Ok(collection(Event::Sequence(properties, Style::Flow)))
            }
            Kind::FlowMappingStart => {
                self.state = State::FlowKey { first: true };
                self.head_comment.clear();
                Ok(collection(Event::Mapping(properties, Style::Flow)))
            }
            Kind::BlockSequenceStart if block => {
                self.state = State::BlockEntry { first: true };
                Ok(collection(Event::Sequence(properties, Style::Plain)))
            }
            Kind::BlockMappingStart if block => {
                self.state = State::BlockKey { first: true };
                Ok(collection(Event::Mapping(properties, Style::Plain)))
            }
            _ if !properties.anchor.is_empty() || !properties.tag.is_empty() => {
                self.leave();
                let event = Event::Scalar(properties, Vec::new(), Style::Plain);
                Ok((event, start.line))
            }
            _ => self.fail(
                Some(start),
                "did not find expected node content",
                token.start,
            ),
        }
    }

    /// Goes on with a value, or with an empty one if `ends` says that none follows.
    fn value(&mut self, then: State, ends: bool, mark: Mark, indentless: bool) -> Res<Found> {
        if ends {
            self.state = then;
            return Ok(empty(mark));
        }
        self.states.push(then);
        self.node(true, indentless)
    }

    /// The token after the `-` of a list. Go looks at it twice if a comment stands
    /// before the `-`, and ignores the first failure.
    fn after_entry(&mut self) -> Res<Token> {
        let commented = !self.head_comment.is_empty();
        let length = self.head_comment.len();
        self.scanner.skip_token();
        if commented
            && let Ok(token) = self.peek()
            && matches!(
                token.kind,
                Kind::BlockSequenceStart | Kind::BlockMappingStart
            )
        {
            let all = self.head_comment.len() == length;
            self.head_comment.drain(..length + usize::from(!all));
        }
        self.peek()
    }

    fn block_entry(&mut self, first: bool) -> Res<Found> {
        let token = self.enter(first)?;
        match token.kind {
            Kind::BlockEntry => {
                let next = self.after_entry()?.kind;
                let ends = matches!(next, Kind::BlockEntry | Kind::BlockEnd);
                self.value(State::BlockEntry { first: false }, ends, token.end, false)
            }
            Kind::BlockEnd => self.close(&token, false),
            _ => self.fail_inside("did not find expected '-' indicator", token.start),
        }
    }

    fn indentless_entry(&mut self) -> Res<Found> {
        let token = self.peek()?;
        if token.kind != Kind::BlockEntry {
            self.leave();
            return Ok((Event::Close, token.start.line));
        }
        let next = self.after_entry()?.kind;
        let ends = matches!(
            next,
            Kind::BlockEntry | Kind::Key | Kind::Value | Kind::BlockEnd
        );
        self.value(State::IndentlessEntry, ends, token.end, false)
    }

    fn block_key(&mut self, first: bool) -> Res<Found> {
        let token = self.enter(first)?;
        match token.kind {
            Kind::Key => {
                let next = self.next_token()?.kind;
                let ends = matches!(next, Kind::Key | Kind::Value | Kind::BlockEnd);
                self.value(State::BlockValue, ends, token.end, true)
            }
            Kind::BlockEnd => self.close(&token, true),
            _ => self.fail_inside("did not find expected key", token.start),
        }
    }

    fn block_value(&mut self) -> Res<Found> {
        let token = self.peek()?;
        let then = State::BlockKey { first: false };
        if token.kind != Kind::Value {
            self.state = then;
            return Ok(empty(token.start));
        }
        let next = self.next_token()?.kind;
        let ends = matches!(next, Kind::Key | Kind::Value | Kind::BlockEnd);
        self.value(then, ends, token.end, true)
    }
}

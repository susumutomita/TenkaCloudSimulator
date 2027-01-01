//! The name and the description in the frontmatter of a skill. It is YAML with
//! the tags, merges and aliases that Go's yaml package takes.
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig},
};
use std::collections::{BTreeMap, BTreeSet};
use yaml_rust2::{
    parser::{Event, Parser, Tag},
    scanner::{Scanner, TScalarStyle, TokenType},
};

/// The part of a file in which the frontmatter has to end.
pub(super) const BYTES: usize = 8 << 10;
/// Aliases of aliases can ask for far more work than a file has lines.
const VISITS: usize = 100_000;
/// The characters to scan for one file, as each repair needs a new scan.
const SCANNED: usize = 32 << 20;
/// The tokens that Go's package reads after the first document before it stops.
const AHEAD: usize = 3;
const OFFICIAL: &str = "tag:yaml.org,2002:";

/// The name and the description of the block between `---` lines at the start
/// of a file, if it has both.
pub(super) fn read(body: &[u8]) -> Option<(String, String)> {
    let head = String::from_utf8_lossy(&body[..body.len().min(BYTES)]).replace("\r\n", "\n");
    let rest = head.strip_prefix("---\n")?;
    let block = match rest.split_once("\n---\n") {
        Some((block, _)) => block,
        None => rest.strip_suffix("\n---")?,
    };
    let mut front = Front::default();
    let tree = Tree::read(block)?;
    front.take(&tree, 0, &mut Vec::new())?;
    let name = front.name.filter(|name| !name.is_empty())?;
    let description = front.description.filter(|text| !text.is_empty())?;
    Some((name, description.trim().into()))
}

enum Node {
    Scalar {
        text: String,
        /// The short form of its tag.
        tag: Option<String>,
        plain: bool,
    },
    Sequence(Vec<usize>),
    Mapping(Vec<usize>),
    Alias(usize),
}

/// The first document of a block. Its first node is the root.
struct Tree {
    nodes: Vec<Node>,
}

fn printable(c: char) -> bool {
    matches!(c, '\t' | '\n' | ' '..='~' | '\u{a0}'..='\u{fffd}' | '\u{10000}'..)
}

/// The ends of the lines in a quoted text that starts at `start`.
fn breaks(text: &[char], start: usize) -> Vec<usize> {
    let quote = text.get(start).copied();
    let (mut ends, mut escaped) = (Vec::new(), false);
    for (at, c) in text.iter().enumerate().skip(start + 1) {
        if *c == '\n' {
            ends.push(at + 1);
        }
        if Some(*c) == quote && !escaped {
            break;
        }
        escaped = *c == '\\' && quote == Some('"') && !escaped;
    }
    ends
}

/// Change white space that Go's package takes and the parser here refuses. None
/// of it is a part of a value.
fn eased(block: &str) -> String {
    let mut text = block.chars().collect::<Vec<_>>();
    let mut work = SCANNED;
    while let Some(left) = work.checked_sub(text.len()) {
        work = left;
        let mut scanner = Scanner::new(text.iter().copied());
        scanner.by_ref().for_each(drop);
        let Some(error) = scanner.get_error() else {
            break;
        };
        let at = error.marker().index().min(text.len());
        let tab = match error.info() {
            "':' must be followed by a valid YAML whitespace" => at.checked_sub(1),
            "tab cannot be used as indentation" => Some(at),
            "comments must be separated from other tokens by whitespace"
            | "invalid indentation in flow construct"
            | "invalid indentation" => {
                text.insert(at, ' ');
                continue;
            }
            "invalid indentation in quoted scalar" => {
                let indent = error.marker().col().max(1);
                let ends = breaks(&text, at);
                if ends.len() * indent > work {
                    break;
                }
                let mut from = 0;
                let mut wider = Vec::with_capacity(text.len() + ends.len() * indent);
                for end in ends {
                    wider.extend_from_slice(&text[from..end]);
                    wider.extend(std::iter::repeat_n(' ', indent));
                    from = end;
                }
                wider.extend_from_slice(&text[from..]);
                text = wider;
                continue;
            }
            _ => break,
        };
        match tab.and_then(|at| text.get_mut(at)) {
            Some(tab) if *tab == '\t' => *tab = ' ',
            _ => break,
        }
    }
    text.into_iter().collect()
}

/// The token in front of some lines of a block collection.
#[derive(Clone, Copy)]
enum Before {
    Plain,
    Quoted,
    /// A block scalar or a part of a flow collection.
    Open,
    Other,
}

/// Whether an empty line or a comment between two tokens has a tab in its
/// indentation where Go's package refuses it.
fn tabbed(lines: &[&str], before: Before) -> bool {
    let indent = |line: &str| line.len() - line.trim_start().len();
    let idle = |line: &str| matches!(line.trim_start().chars().next(), None | Some('#'));
    // A quoted text ends on the last line with a quote.
    let text = |line: &&str| !idle(line) || line.contains(['"', '\'']);
    let lines = match before {
        Before::Open => return false,
        Before::Quoted => &lines[lines.iter().rposition(text).map_or(0, |at| at + 1)..],
        Before::Plain | Before::Other => lines,
    };
    lines.iter().any(|line| match before {
        Before::Plain => idle(line) && line.starts_with('\t'),
        _ => idle(line) && line[..indent(line)].contains('\t'),
    })
}

fn upto(block: &str, chars: usize) -> &str {
    let end = block.char_indices().nth(chars);
    &block[..end.map_or(block.len(), |(at, _)| at)]
}

/// The part of a block that holds its first document. Nothing for a block that
/// breaks a rule of Go's package which the parser here does not have: version
/// 1.1 only, no value without a key, and no tabs in front of a token.
fn document(block: &str) -> Option<&str> {
    let lines = block.split_inclusive('\n').collect::<Vec<_>>();
    let (mut content, mut flows) = (false, 0);
    let (mut from, mut before) = (0, Before::Other);
    // Whether a key waits for its value, for each open collection.
    let mut keys = Vec::new();
    let (mut end, mut ahead) = (None, AHEAD);
    let mut scanner = Scanner::new(block.chars());
    for token in scanner.by_ref() {
        let line = token.0.line();
        let between = lines.get(from..line.saturating_sub(1)).unwrap_or_default();
        if tabbed(between, before) {
            return None;
        }
        (from, before) = (line, Before::Other);
        if end.is_some() {
            ahead -= 1;
            if ahead == 0 {
                break;
            }
        }
        match token.1 {
            TokenType::Scalar(TScalarStyle::Plain, _) => {
                before = if end.is_some() {
                    Before::Open
                } else {
                    Before::Plain
                };
            }
            TokenType::Scalar(TScalarStyle::Literal | TScalarStyle::Folded, _) => {
                before = Before::Open;
            }
            TokenType::Scalar(..) => before = Before::Quoted,
            _ if end.is_some() => {}
            TokenType::StreamStart(_) => {
                from = 0;
                continue;
            }
            TokenType::VersionDirective(..) | TokenType::TagDirective(..) if content => break,
            TokenType::VersionDirective(1, 1) | TokenType::TagDirective(..) => continue,
            TokenType::VersionDirective(..) => return None,
            TokenType::BlockMappingStart | TokenType::BlockSequenceStart => keys.push(false),
            TokenType::FlowMappingStart | TokenType::FlowSequenceStart => {
                keys.push(false);
                flows += 1;
            }
            TokenType::BlockEnd => {
                keys.pop();
                end = keys.is_empty().then(|| token.0.index());
            }
            TokenType::FlowMappingEnd | TokenType::FlowSequenceEnd => {
                keys.pop();
                flows -= 1;
                end = keys.is_empty().then(|| token.0.index() + 1);
            }
            TokenType::Key => {
                if let Some(key) = keys.last_mut() {
                    *key = true;
                }
            }
            TokenType::Value => match keys.last_mut() {
                Some(key) if *key => *key = false,
                _ => return None,
            },
            TokenType::DocumentEnd if content => break,
            TokenType::DocumentEnd => return None,
            _ => {}
        }
        content = true;
        if flows > 0 {
            before = Before::Open;
        }
    }
    match end {
        Some(end) => scanner.get_error().is_none().then(|| upto(block, end)),
        None => Some(block),
    }
}

fn last_line(text: &str) -> &str {
    text.rsplit('\n').next().unwrap_or_default()
}

/// Whether the break after the last line of a document became a part of the
/// block scalar that ends there.
fn added(scalar: &str, line: &str) -> bool {
    let line = line.trim_start_matches(' ');
    scalar.strip_suffix('\n').is_some_and(|text| match line {
        "" => text.is_empty() || text.ends_with('\n'),
        _ => last_line(text) == line,
    })
}

fn short(tag: Tag) -> Option<String> {
    let tag = tag.handle + &tag.suffix;
    let tag = match tag.strip_prefix(OFFICIAL) {
        Some(name) => format!("!!{name}"),
        None => tag,
    };
    (!tag.is_empty() && tag != "!").then_some(tag)
}

impl Tree {
    /// Nothing for a block that is no YAML or holds no document.
    fn read(block: &str) -> Option<Self> {
        // All of them are line breaks in YAML 1.1.
        let block = block
            .trim_start_matches('\u{feff}')
            .replace(['\r', '\u{85}', '\u{2028}', '\u{2029}'], "\n");
        let block = eased(&block);
        if !block.chars().all(printable) {
            return None;
        }
        let document = document(&block)?;
        // The parser here ends a block scalar in another way at the end of a
        // file than in front of a line.
        let bare = (!document.ends_with('\n')).then(|| last_line(document));
        let ended = format!("{document}{}...\n", bare.map_or("", |_| "\n"));
        let mut parser = Parser::new_from_str(&ended);
        let mut tail = None;
        let mut nodes = Vec::new();
        let mut open: Vec<usize> = Vec::new();
        let mut anchors = BTreeMap::new();
        loop {
            let mut long = false;
            let (node, anchor, opens) = match parser.next_token().ok()?.0 {
                Event::Scalar(text, style, anchor, tag) => {
                    long = matches!(style, TScalarStyle::Literal | TScalarStyle::Folded);
                    let node = Node::Scalar {
                        text,
                        tag: tag.and_then(short),
                        plain: style == TScalarStyle::Plain,
                    };
                    (node, anchor, false)
                }
                Event::SequenceStart(anchor, _) => (Node::Sequence(Vec::new()), anchor, true),
                Event::MappingStart(anchor, _) => (Node::Mapping(Vec::new()), anchor, true),
                Event::Alias(anchor) => (Node::Alias(*anchors.get(&anchor)?), 0, false),
                Event::SequenceEnd | Event::MappingEnd => {
                    open.pop();
                    continue;
                }
                Event::DocumentEnd | Event::StreamEnd => break,
                Event::Nothing | Event::StreamStart | Event::DocumentStart => continue,
            };
            let at = nodes.len();
            nodes.push(node);
            tail = long.then_some(at);
            if let Some(holder) = open.last()
                && let Node::Sequence(items) | Node::Mapping(items) = &mut nodes[*holder]
            {
                items.push(at);
            }
            if anchor > 0 {
                anchors.insert(anchor, at);
            }
            if opens {
                open.push(at);
            }
        }
        if let Some(Node::Scalar { text, .. }) = tail.and_then(|at| nodes.get_mut(at))
            && bare.is_some_and(|line| added(text, line))
        {
            text.pop();
        }
        (!nodes.is_empty()).then_some(Self { nodes })
    }

    fn target(&self, at: usize) -> usize {
        match self.nodes[at] {
            Node::Alias(at) => at,
            _ => at,
        }
    }

    /// The text of a scalar for a text field, which has none for null.
    fn text(&self, at: usize) -> Option<Option<String>> {
        let Node::Scalar { text, tag, plain } = &self.nodes[self.target(at)] else {
            return None;
        };
        let null = matches!(text.as_str(), "" | "~" | "null" | "Null" | "NULL");
        let fits = match tag.as_deref() {
            None => return Some((!(*plain && null)).then(|| text.clone())),
            Some("!!null") => return null.then_some(None),
            Some("!!binary") => return Some(Some(decoded(text)?)),
            Some("!!bool") => matches!(
                text.as_str(),
                "true" | "True" | "TRUE" | "false" | "False" | "FALSE"
            ),
            Some("!!int") => integer(text).is_some(),
            Some("!!float") => integer(text).is_some_and(|whole| whole) || float(text),
            Some("!!timestamp") => timestamp(text).is_some(),
            Some(_) => true,
        };
        fits.then(|| Some(text.clone()))
    }

    /// The key that takes in the fields of another mapping.
    fn merges(&self, at: usize) -> bool {
        matches!(&self.nodes[at], Node::Scalar { text, tag, plain }
        if text == "<<" && match tag.as_deref() {
            None => *plain,
            Some(tag) => tag == "!!merge",
        })
    }

    /// Whether two keys of a mapping are the same one.
    fn same(&self, a: usize, b: usize) -> bool {
        match (&self.nodes[a], &self.nodes[b]) {
            (Node::Scalar { text: a, .. }, Node::Scalar { text: b, .. }) => a == b,
            (Node::Alias(a), Node::Alias(b)) => a == b,
            (Node::Sequence(_), Node::Sequence(_)) | (Node::Mapping(_), Node::Mapping(_)) => true,
            _ => false,
        }
    }
}

#[derive(Default)]
struct Front {
    name: Option<String>,
    description: Option<String>,
    /// The keys that a mapping further out has, once a merge is taken in.
    taken: Option<BTreeSet<String>>,
    visits: usize,
}

impl Front {
    /// Take the fields of a mapping. Nothing when it is none, or when a key or
    /// a value has another type.
    fn take(&mut self, tree: &Tree, at: usize, within: &mut Vec<usize>) -> Option<()> {
        let at = tree.target(at);
        let Node::Mapping(items) = &tree.nodes[at] else {
            return None;
        };
        self.visits += items.len() + 1;
        if within.contains(&at) || self.visits > VISITS {
            return None;
        }
        let pairs = items.as_chunks::<2>().0;
        for (place, [key, _]) in pairs.iter().enumerate() {
            if pairs[..place]
                .iter()
                .any(|[other, _]| tree.same(*other, *key))
            {
                return None;
            }
        }
        let (mut merged, mut own) = (None, BTreeSet::new());
        for [key, value] in pairs {
            if tree.merges(*key) {
                merged = Some(*value);
                continue;
            }
            let Some(key) = tree.text(*key)? else {
                continue;
            };
            if self
                .taken
                .as_mut()
                .is_some_and(|taken| !taken.insert(key.clone()))
            {
                continue;
            }
            let field = match key.as_str() {
                "name" => &mut self.name,
                "description" => &mut self.description,
                _ => {
                    own.insert(key);
                    continue;
                }
            };
            if !own.insert(key) {
                return None;
            }
            if let Some(text) = tree.text(*value)? {
                *field = Some(text);
            }
        }
        let Some(merged) = merged else {
            return Some(());
        };
        let outermost = self.taken.is_none();
        self.taken.get_or_insert(own);
        within.push(at);
        match &tree.nodes[merged] {
            Node::Sequence(parts) => {
                for part in parts {
                    self.take(tree, *part, within)?;
                }
            }
            _ => self.take(tree, merged, within)?,
        }
        within.pop();
        if outermost {
            self.taken = None;
        }
        Some(())
    }
}

fn decoded(text: &str) -> Option<String> {
    let engine = GeneralPurpose::new(
        &alphabet::STANDARD,
        GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
    );
    let data = engine.decode(text.replace(['\r', '\n'], "")).ok()?;
    let mut out = String::new();
    for chunk in data.utf8_chunks() {
        out.push_str(chunk.valid());
        out.extend(chunk.invalid().iter().map(|_| char::REPLACEMENT_CHARACTER));
    }
    Some(out)
}

/// Whether a text is an integer, and whether it is a signed one.
fn integer(text: &str) -> Option<bool> {
    let text = text.replace('_', "");
    let (negative, digits) = match text.strip_prefix(['+', '-']) {
        Some(digits) => (text.starts_with('-'), digits),
        None => (false, text.as_str()),
    };
    let signed = digits.len() < text.len();
    let lower = digits.to_ascii_lowercase();
    let (radix, digits) = match lower.as_bytes() {
        [b'0', b'x', ..] => (16, &lower[2..]),
        [b'0', b'b', ..] => (2, &lower[2..]),
        [b'0', b'o', ..] => (8, &lower[2..]),
        [b'0', _, ..] => (8, &lower[1..]),
        _ => (10, lower.as_str()),
    };
    if !digits.chars().all(|c| c.is_digit(radix)) {
        return None;
    }
    let size = u64::from_str_radix(digits, radix).ok()?;
    let largest = i64::MAX as u64 + u64::from(negative);
    match size <= largest {
        true => Some(true),
        false => (!signed).then_some(false),
    }
}

fn float(text: &str) -> bool {
    let unsigned = text.strip_prefix(['+', '-']).unwrap_or(text);
    if matches!(unsigned, ".inf" | ".Inf" | ".INF") || matches!(text, ".nan" | ".NaN" | ".NAN") {
        return true;
    }
    let text = match text.starts_with('.') {
        true => text.into(),
        false => text.replace('_', ""),
    };
    text.bytes()
        .all(|b| b.is_ascii_digit() || matches!(b, b'.' | b'+' | b'-' | b'e' | b'E'))
        && text.parse::<f64>().is_ok_and(f64::is_finite)
}

/// A number of one to so many digits.
fn digits(text: &str, longest: usize) -> Option<u16> {
    let right = text.len() <= longest && text.bytes().all(|b| b.is_ascii_digit());
    right.then(|| text.parse().ok())?
}

/// The date of a timestamp, with or without a time of the day.
fn timestamp(text: &str) -> Option<time::Date> {
    let (date, clock) = match text.find(['T', 't', ' ']) {
        Some(at) => (&text[..at], Some(text[at..].split_at(1))),
        None => (text, None),
    };
    let mut parts = date.splitn(3, '-');
    let year = digits(parts.next().filter(|year| year.len() == 4)?, 4)?;
    let month = u8::try_from(digits(parts.next()?, 2)?).ok()?;
    let day = u8::try_from(digits(parts.next()?, 2)?).ok()?;
    let month = time::Month::try_from(month).ok()?;
    let date = time::Date::from_calendar_date(year.into(), month, day).ok()?;
    let clock = match clock {
        None => return Some(date),
        Some((" ", clock)) => clock,
        Some((_, zoned)) => unzoned(zoned)?,
    };
    let clock = match clock.split_once(['.', ',']) {
        Some((clock, part)) => {
            (!part.is_empty() && part.bytes().all(|b| b.is_ascii_digit())).then_some(clock)?
        }
        None => clock,
    };
    let mut parts = clock.splitn(3, ':');
    let mut below = |limit: u16| Some(digits(parts.next()?, 2)? < limit);
    (below(24)? && below(60)? && below(60)?).then_some(date)
}

/// A time of the day without its zone, such as `Z` or `+09:00`.
fn unzoned(text: &str) -> Option<&str> {
    if let Some(clock) = text.strip_suffix('Z') {
        return Some(clock);
    }
    let (clock, zone) = text.split_at_checked(text.len().checked_sub(6)?)?;
    let (hours, minutes) = zone.strip_prefix(['+', '-'])?.split_once(':')?;
    (digits(hours, 2)? <= 24 && digits(minutes, 2)? < 60).then_some(clock)
}

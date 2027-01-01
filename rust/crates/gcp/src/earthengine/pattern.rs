//! RE2 expressions for the names of bands, read by the rules of Go's
//! regexp/syntax. A name has only ASCII letters, digits, hyphens and
//! underscores, so a class is kept as the ASCII characters in it.
use regex::Regex;
use std::{collections::BTreeMap, sync::Mutex};

/// The most bytes of an expression, and the most instructions of its program.
/// A repetition multiplies those, and a match can run all of them for every
/// byte of a name.
pub const MOST_BYTES: usize = 200;
pub const MOST_STEPS: usize = 2000;
const MOST_COPIES: usize = 1000;

/// A bit for each ASCII character.
type Class = u128;

#[derive(Clone, Copy, PartialEq)]
enum Edge {
    Start,
    End,
    Word,
    NoWord,
}

#[derive(Clone, Copy, PartialEq)]
enum Many {
    Star,
    Plus,
    Quest,
}

#[derive(Clone, PartialEq)]
enum Node {
    Empty,
    Class(Class),
    Edge(Edge),
    Group(Box<Node>),
    Many(Many, bool, Box<Node>),
    Times {
        min: usize,
        max: Option<usize>,
        lazy: bool,
        of: Box<Node>,
    },
    All(Vec<Node>),
    Either(Vec<Node>),
}

/// The characters that fit, in either case when fold is set.
fn class(fits: impl Fn(u32) -> bool, fold: bool) -> Class {
    let mut out = (0..128).filter(|c| fits(*c)).fold(0, |out, c| out | 1 << c);
    if fold {
        out |= (out >> 65 & 0x3ff_ffff) << 97 | (out >> 97 & 0x3ff_ffff) << 65;
        // The long s and the Kelvin sign are letters of these in another case.
        for (sign, letters) in [(0x17f, *b"sS"), (0x212a, *b"kK")] {
            if fits(sign) {
                out |= letters.iter().fold(0, |out, c| out | 1 << c);
            }
        }
    }
    out
}

fn ascii(fits: fn(&u8) -> bool, fold: bool) -> Class {
    class(|c| u8::try_from(c).is_ok_and(|c| fits(&c)), fold)
}

fn is_word(c: &u8) -> bool {
    c.is_ascii_alphanumeric() || *c == b'_'
}

/// The classes that were asked for. There are only as many as names of
/// categories and scripts, and making one takes long.
static PROPERTIES: Mutex<BTreeMap<(String, bool), Class>> = Mutex::new(BTreeMap::new());

/// A Unicode category or script by its name, without regard to case, hyphens,
/// underscores and spaces.
fn property(name: &str, fold: bool) -> Option<Class> {
    let mut name = name.replace(['_', '-', ' '], "");
    name.make_ascii_lowercase();
    let key = (name, fold);
    let mut known = PROPERTIES
        .lock()
        .unwrap_or_else(|broken| broken.into_inner());
    if let Some(class) = known.get(&key) {
        return Some(*class);
    }
    let name = &key.0;
    // The regex crate knows more names: a prefix, and the codes of scripts,
    // which have four letters.
    let four = [
        "ahom", "cham", "kawi", "lisu", "mark", "miao", "modi", "newa", "thai", "toto",
    ];
    if !name.bytes().all(|b| b.is_ascii_alphabetic())
        || name.starts_with("is")
        || name.len() == 4 && !four.contains(&name.as_str())
    {
        return None;
    }
    let table = ["gc", "sc"]
        .iter()
        .find_map(|kind| Regex::new(&format!(r"\p{{{kind}={name}}}")).ok())?;
    let fits = |c| char::from_u32(c).is_some_and(|c| table.is_match(c.encode_utf8(&mut [0; 4])));
    let class = class(fits, fold);
    known.insert(key, class);
    Some(class)
}

fn posix(name: &str, fold: bool) -> Option<Class> {
    let fits: fn(&u8) -> bool = match name {
        "alnum" => u8::is_ascii_alphanumeric,
        "alpha" => u8::is_ascii_alphabetic,
        "ascii" => u8::is_ascii,
        "blank" => |c| matches!(c, b'\t' | b' '),
        "cntrl" => u8::is_ascii_control,
        "digit" => u8::is_ascii_digit,
        "graph" => u8::is_ascii_graphic,
        "lower" => u8::is_ascii_lowercase,
        "print" => |c| matches!(c, b' '..=b'~'),
        "punct" => u8::is_ascii_punctuation,
        "space" => |c| matches!(c, b'\t'..=b'\r' | b' '),
        "upper" => u8::is_ascii_uppercase,
        "word" => is_word,
        "xdigit" => u8::is_ascii_hexdigit,
        _ => return None,
    };
    Some(ascii(fits, fold))
}

#[derive(Clone, Copy, Default)]
struct Flags {
    fold: bool,
    lazy: bool,
}

struct Parser<'a> {
    rest: &'a str,
    flags: Flags,
}

impl<'a> Parser<'a> {
    fn eat(&mut self, text: &str) -> bool {
        let rest = self.rest.strip_prefix(text);
        self.rest = rest.unwrap_or(self.rest);
        rest.is_some()
    }

    fn next(&mut self) -> Option<char> {
        let mut chars = self.rest.chars();
        let c = chars.next()?;
        self.rest = chars.as_str();
        Some(c)
    }

    /// The text up to end, which is read too.
    fn until(&mut self, end: &str) -> Option<&'a str> {
        let (text, rest) = self.rest.split_once(end)?;
        self.rest = rest;
        Some(text)
    }

    fn literal(&self, c: u32) -> Node {
        Node::Class(class(|other| other == c, self.flags.fold))
    }

    /// Everything up to a closing parenthesis or the end.
    fn either(&mut self) -> Option<Node> {
        let (mut branches, mut items) = (vec![], vec![]);
        let mut repeated = false;
        while !self.rest.is_empty() && !self.rest.starts_with(')') {
            let twice = std::mem::take(&mut repeated);
            let before = self.rest;
            match self.next()? {
                '|' => branches.push(all(std::mem::take(&mut items))),
                '(' => items.extend(self.group()?),
                '^' => items.push(Node::Edge(Edge::Start)),
                '$' => items.push(Node::Edge(Edge::End)),
                '.' => items.push(Node::Class(Class::MAX)),
                '[' => items.push(Node::Class(self.class()?)),
                '\\' => self.escaped(&mut items)?,
                c @ ('*' | '+' | '?' | '{') => {
                    let (min, max) = match c {
                        '*' => (0, None),
                        '+' => (1, None),
                        '?' => (0, Some(1)),
                        _ => match self.count() {
                            Some(count) => count?,
                            None => {
                                self.rest = &before[1..];
                                items.push(self.literal(c.into()));
                                continue;
                            }
                        },
                    };
                    let lazy = self.flags.lazy != self.eat("?");
                    if twice {
                        return None;
                    }
                    let of = items.pop()?;
                    items.push(times(min, max, lazy, of)?);
                    repeated = true;
                }
                c => items.push(self.literal(c.into())),
            }
        }
        branches.push(all(items));
        Some(alternatives(merged(branches)))
    }

    /// What follows an opening parenthesis. Flags alone make no node.
    fn group(&mut self) -> Option<Option<Node>> {
        let outer = self.flags;
        let mut captures = true;
        if self.eat("?P<") || self.eat("?<") {
            let name = self.until(">")?;
            if name.is_empty() || !name.bytes().all(|b| is_word(&b)) {
                return None;
            }
        } else if self.eat("?") {
            captures = false;
            let (mut on, mut named) = (true, true);
            loop {
                match self.next()? {
                    'i' => self.flags.fold = on,
                    'U' => self.flags.lazy = on,
                    'm' | 's' => {}
                    '-' if on => {
                        (on, named) = (false, false);
                        continue;
                    }
                    ')' if named => return Some(None),
                    ':' if named => break,
                    _ => return None,
                }
                named = true;
            }
        }
        let inner = self.either()?;
        self.flags = outer;
        self.eat(")").then(|| {
            Some(if captures {
                Node::Group(Box::new(inner))
            } else {
                inner
            })
        })
    }

    /// The numbers of a counted repetition: None when the brace is a literal,
    /// and nothing in it when they are refused.
    fn count(&mut self) -> Option<Option<(usize, Option<usize>)>> {
        let min = self.digits()?;
        let max = if self.eat(",") {
            if self.rest.starts_with('}') {
                None
            } else {
                Some(self.digits()?)
            }
        } else {
            Some(min)
        };
        self.eat("}").then(|| {
            (min <= MOST_COPIES && max.is_none_or(|max| (min..=MOST_COPIES).contains(&max)))
                .then_some((min, max))
        })
    }

    fn digits(&mut self) -> Option<usize> {
        let end = self.rest.bytes().take_while(u8::is_ascii_digit).count();
        let (text, rest) = self.rest.split_at(end);
        if text.is_empty() || text.len() > 1 && text.starts_with('0') {
            return None;
        }
        self.rest = rest;
        Some(text.parse().unwrap_or(usize::MAX))
    }

    /// What follows a backslash outside of a class in brackets.
    fn escaped(&mut self, items: &mut Vec<Node>) -> Option<()> {
        let edge = match self.rest.chars().next()? {
            'A' => Edge::Start,
            'z' => Edge::End,
            'b' => Edge::Word,
            'B' => Edge::NoWord,
            'Q' => {
                self.next();
                // Without an end, it would quote the end of the group around the
                // whole expression too.
                for c in self.until("\\E")?.chars() {
                    items.push(self.literal(c.into()));
                }
                return Some(());
            }
            _ => {
                items.push(match self.named()? {
                    Some(class) => Node::Class(class),
                    None => {
                        let c = self.character()?;
                        self.literal(c)
                    }
                });
                return Some(());
            }
        };
        self.next();
        items.push(Node::Edge(edge));
        Some(())
    }

    /// The class that an escape names, and nothing in it for another escape.
    fn named(&mut self) -> Option<Option<Class>> {
        let fold = self.flags.fold;
        let letter = self.rest.chars().next()?;
        let mut negative = letter.is_ascii_uppercase();
        let found = match letter.to_ascii_lowercase() {
            'd' => ascii(u8::is_ascii_digit, fold),
            's' => ascii(|c| matches!(c, b'\t' | b'\n' | 0x0c | b'\r' | b' '), fold),
            'w' => ascii(is_word, fold),
            'p' => {
                self.next();
                let mut name = if self.eat("{") {
                    self.until("}")?
                } else {
                    let (name, rest) = self.rest.split_at(self.rest.chars().next()?.len_utf8());
                    self.rest = rest;
                    name
                };
                if let Some(other) = name.strip_prefix('^') {
                    (name, negative) = (other, !negative);
                }
                let found = property(name, fold)?;
                return Some(Some(if negative { !found } else { found }));
            }
            _ => return Some(None),
        };
        self.next();
        Some(Some(if negative { !found } else { found }))
    }

    /// The character that an escape stands for.
    fn character(&mut self) -> Option<u32> {
        let octal = |c: char| c.to_digit(8);
        let c = self.next()?;
        Some(match c {
            '0'..='7' => {
                let mut code = octal(c)?;
                let mut more = 0;
                while let Some(digit) = self.rest.chars().next().and_then(octal)
                    && more < 2
                {
                    self.next();
                    code = code * 8 + digit;
                    more += 1;
                }
                // One digit other than 0 would be a backreference.
                if more == 0 && code != 0 {
                    return None;
                }
                code
            }
            'x' => {
                if self.eat("{") {
                    let digits = self.until("}")?;
                    if digits.is_empty() {
                        return None;
                    }
                    digits.chars().try_fold(0, |code: u32, c| {
                        let code = code * 16 + c.to_digit(16)?;
                        (code <= char::MAX.into()).then_some(code)
                    })?
                } else {
                    self.next()?.to_digit(16)? * 16 + self.next()?.to_digit(16)?
                }
            }
            'a' => 7,
            'f' => 12,
            'n' => 10,
            'r' => 13,
            't' => 9,
            'v' => 11,
            c if c.is_ascii() && !c.is_ascii_alphanumeric() => c.into(),
            _ => return None,
        })
    }

    /// What follows an opening bracket.
    fn class(&mut self) -> Option<Class> {
        let negative = self.eat("^");
        let (mut out, mut first) = (0, true);
        while first || !self.eat("]") {
            first = false;
            if self.rest.starts_with("[:") && self.rest[2..].contains(":]") {
                self.eat("[:");
                let name = self.until(":]")?;
                out |= match name.strip_prefix('^') {
                    Some(name) => !posix(name, self.flags.fold)?,
                    None => posix(name, self.flags.fold)?,
                };
                continue;
            }
            let low = match self.single()? {
                Ok(named) => {
                    out |= named;
                    continue;
                }
                Err(c) => c,
            };
            let mut high = low;
            if self.rest.len() > 1 && self.rest.starts_with('-') && !self.rest.starts_with("-]") {
                self.next();
                // A named class cannot end a range.
                high = if self.eat("\\") {
                    self.character()?
                } else {
                    self.next()?.into()
                };
                if high < low {
                    return None;
                }
            }
            out |= class(|c| (low..=high).contains(&c), self.flags.fold);
        }
        Some(if negative { !out } else { out })
    }

    /// A named class, or else a character, in a class in brackets.
    fn single(&mut self) -> Option<Result<Class, u32>> {
        if !self.eat("\\") {
            return Some(Err(self.next()?.into()));
        }
        Some(match self.named()? {
            Some(class) => Ok(class),
            None => Err(self.character()?),
        })
    }
}

// Go joins and factors what it reads. That changes no match, but the size of
// the program, which is bounded.

fn all(items: Vec<Node>) -> Node {
    let mut out = vec![];
    for item in items {
        match item {
            Node::All(inner) => out.extend(inner),
            item => out.push(item),
        }
    }
    alone(out, Node::All)
}

fn alone(mut items: Vec<Node>, many: fn(Vec<Node>) -> Node) -> Node {
    match items.len() {
        0 => Node::Empty,
        1 => items.remove(0),
        _ => many(items),
    }
}

/// Neighbours that are single characters or classes become one class.
fn merged(branches: Vec<Node>) -> Vec<Node> {
    let mut out: Vec<Node> = vec![];
    for branch in branches {
        match (out.last_mut(), &branch) {
            (Some(Node::Class(last)), Node::Class(class)) => *last |= class,
            _ => out.push(branch),
        }
    }
    out
}

fn head(branch: &Node) -> Option<&Node> {
    let first = match branch {
        Node::All(items) => items.first()?,
        other => other,
    };
    let fixed = match first {
        Node::Class(_) => true,
        Node::Times { min, max, of, .. } => *max == Some(*min) && matches!(**of, Node::Class(_)),
        _ => false,
    };
    fixed.then_some(first)
}

fn tail(branch: Node) -> Node {
    match branch {
        Node::All(items) => alone(items.into_iter().skip(1).collect(), Node::All),
        _ => Node::Empty,
    }
}

/// The alternatives, with what neighbours begin with taken out of them.
fn alternatives(branches: Vec<Node>) -> Node {
    let mut flat = vec![];
    for branch in branches {
        match branch {
            Node::Either(inner) => flat.extend(inner),
            branch => flat.push(branch),
        }
    }
    let mut out = vec![];
    let mut rest = flat.into_iter().peekable();
    while let Some(branch) = rest.next() {
        let Some(common) = head(&branch).cloned() else {
            out.push(branch);
            continue;
        };
        let mut run = vec![branch];
        while let Some(next) = rest.next_if(|next| head(next) == Some(&common)) {
            run.push(next);
        }
        out.push(if run.len() == 1 {
            run.remove(0)
        } else {
            let tails = run.into_iter().map(tail).collect();
            Node::All(vec![common, alternatives(tails)])
        });
    }
    let mut out = merged(out);
    out.dedup_by(|a, b| *a == Node::Empty && *b == Node::Empty);
    alone(out, Node::Either)
}

fn many(kind: Many, lazy: bool, of: Node) -> Node {
    match of {
        Node::Empty => of,
        Node::Many(inner, same, _) if inner == kind && same == lazy => of,
        of => Node::Many(kind, lazy, Box::new(of)),
    }
}

/// None when the repetitions in each other make too many copies.
fn times(min: usize, max: Option<usize>, lazy: bool, of: Node) -> Option<Node> {
    Some(match (min, max) {
        (0, Some(0)) => Node::Empty,
        (1, Some(1)) => of,
        (0, None) => many(Many::Star, lazy, of),
        (1, None) => many(Many::Plus, lazy, of),
        (0, Some(1)) => many(Many::Quest, lazy, of),
        _ => {
            let of = Box::new(of);
            let node = Node::Times { min, max, lazy, of };
            return fits(&node, MOST_COPIES).then_some(node);
        }
    })
}

fn fits(node: &Node, copies: usize) -> bool {
    match node {
        Node::Times { min, max, of, .. } => {
            let most = max.unwrap_or(*min);
            most <= copies && fits(of, copies / most)
        }
        Node::Group(of) | Node::Many(_, _, of) => fits(of, copies),
        Node::All(items) | Node::Either(items) => items.iter().all(|item| fits(item, copies)),
        Node::Empty | Node::Class(_) | Node::Edge(_) => true,
    }
}

fn nullable(node: &Node) -> bool {
    match node {
        Node::Class(_) => false,
        Node::Empty | Node::Edge(_) | Node::Many(Many::Star | Many::Quest, ..) => true,
        Node::Group(of) | Node::Many(Many::Plus, _, of) => nullable(of),
        Node::Times { min, of, .. } => *min == 0 || nullable(of),
        Node::All(items) => items.iter().all(nullable),
        Node::Either(items) => items.iter().any(nullable),
    }
}

enum Step {
    Class(Class, usize),
    Edge(Edge, usize),
    Split(usize, usize),
    End,
}

/// A compiled expression for whole names.
pub struct Pattern {
    steps: Vec<Step>,
    start: usize,
}

impl Pattern {
    /// None for an expression that is malformed or too large.
    pub fn new(text: &str) -> Option<Self> {
        if text.len() > MOST_BYTES {
            return None;
        }
        let mut parser = Parser {
            rest: text,
            flags: Flags::default(),
        };
        let node = parser.either()?;
        if !parser.rest.is_empty() {
            return None;
        }
        let mut out = Self {
            steps: vec![Step::End],
            start: 0,
        };
        // Go has one more instruction, which fails.
        let mut size = 2;
        out.start = out.add(&node, 0, &mut size);
        (size <= MOST_STEPS).then_some(out)
    }

    fn push(&mut self, step: Step) -> usize {
        self.steps.push(step);
        self.steps.len() - 1
    }

    /// Adds a node that goes on at next, and the instructions that Go needs for
    /// it to size. The answer is where the node begins.
    fn add(&mut self, node: &Node, next: usize, size: &mut usize) -> usize {
        if *size > MOST_STEPS {
            return next;
        }
        *size += match node {
            Node::Empty | Node::Class(_) | Node::Edge(_) => 1,
            Node::Group(_) => 2,
            Node::Many(Many::Star, _, of) if nullable(of) => 2,
            Node::Many(..) => 1,
            Node::Either(items) => items.len() - 1,
            Node::All(_) | Node::Times { .. } => 0,
        };
        match node {
            Node::Empty => next,
            Node::Class(class) => self.push(Step::Class(*class, next)),
            Node::Edge(edge) => self.push(Step::Edge(*edge, next)),
            Node::Group(of) => self.add(of, next, size),
            Node::Many(Many::Quest, _, of) => {
                let body = self.add(of, next, size);
                self.push(Step::Split(body, next))
            }
            Node::Many(kind, _, of) => {
                let again = self.push(Step::End);
                let body = self.add(of, again, size);
                self.steps[again] = Step::Split(body, next);
                if *kind == Many::Plus { body } else { again }
            }
            Node::All(items) => items
                .iter()
                .rev()
                .fold(next, |next, item| self.add(item, next, size)),
            Node::Either(items) => items
                .iter()
                .fold(None, |found, item| {
                    let body = self.add(item, next, size);
                    Some(found.map_or(body, |other| self.push(Step::Split(other, body))))
                })
                .unwrap_or(next),
            Node::Times { min, max, lazy, of } => {
                let (mut entry, mut copies) = (next, *min);
                match max {
                    None => {
                        copies -= 1;
                        entry = self.add(&many(Many::Plus, *lazy, (**of).clone()), next, size);
                    }
                    Some(max) => {
                        for more in *min..*max {
                            // The last one, in the middle of the others.
                            if more == *min {
                                let last = many(Many::Quest, *lazy, (**of).clone());
                                entry = self.add(&last, next, size);
                            } else {
                                let body = self.add(of, entry, size);
                                entry = self.push(Step::Split(body, next));
                                *size += 1;
                            }
                        }
                    }
                }
                (0..copies).fold(entry, |next, _| self.add(of, next, size))
            }
        }
    }

    pub fn matches(&self, name: &str) -> bool {
        let name = name.as_bytes();
        let mut now = vec![self.start];
        for at in 0..=name.len() {
            let mut seen = vec![false; self.steps.len()];
            let mut next = vec![];
            let here = name.get(at);
            let before = at.checked_sub(1).and_then(|at| name.get(at));
            let word = here.is_some_and(is_word) != before.is_some_and(is_word);
            while let Some(step) = now.pop() {
                if std::mem::replace(&mut seen[step], true) {
                    continue;
                }
                match &self.steps[step] {
                    Step::End if here.is_none() => return true,
                    Step::End => {}
                    Step::Class(class, then) => {
                        if here.is_some_and(|c| class >> c & 1 == 1) {
                            next.push(*then);
                        }
                    }
                    Step::Split(one, other) => now.extend([*one, *other]),
                    Step::Edge(edge, then) => {
                        let holds = match edge {
                            Edge::Start => at == 0,
                            Edge::End => here.is_none(),
                            Edge::Word => word,
                            Edge::NoWord => !word,
                        };
                        if holds {
                            now.push(*then);
                        }
                    }
                }
            }
            now = next;
        }
        false
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn expressions_are_read_and_bounded_as_go_does() {
        let fits = |text: &str, name: &str| Pattern::new(text).map(|p| p.matches(name));
        for (text, name, want) in [
            ("N.*", "NIR", Some(true)),
            ("N", "NIR", Some(false)),
            ("(?i)n[h-j]r|b(?:lue)?", "NIR", Some(true)),
            (r"B\d{1,2}(_[[:alpha:]]+)?", "B10_x", Some(true)),
            (r"\bB\p{Nd}\B\d$", "B10", Some(true)),
            ("(?:a|b|){3}c", "abc", Some(true)),
            (r"[^\PL_]+\Q-\E\x31", "ab-1", Some(true)),
            ("a{,2}", "a", Some(false)),
            ("(?i)\u{212a}\u{17f}", "ks", Some(true)),
            ("", "", Some(true)),
            ("none)|(?:NIR", "NIR", None),
            ("a**", "a", None),
            (r"\Qa", "a", None),
            (r"\1", "a", None),
            ("a{1001}", "a", None),
            ("(a{100}){11}", "a", None),
            (r"\p{Latn}", "a", None),
        ] {
            assert_eq!(fits(text, name), want, "{text}");
        }
        // Two instructions are for the end and for a failure.
        for (text, fits) in [
            (".{999}.{999}", true),
            (".{1000}.{999}", false),
            ("(?:ab|ac){999}", true),
            ("(?:a|bc){667}", false),
            ("(?:(?:a*)*){1000}.{998}", false),
        ] {
            assert_eq!(Pattern::new(text).is_some(), fits, "{text}");
        }
    }
}

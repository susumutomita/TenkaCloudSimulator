//! Regular expressions of RE2 as Go's regexp package reads them, in the syntax
//! of the regex crate. Go refuses more, has no set algebra in its classes, and
//! its classes such as \d and \b know only ASCII.
use alloc::{
    format,
    string::{String, ToString},
    vec,
    vec::Vec,
};

#[derive(Debug)]
pub struct Expression {
    /// Without groups that capture, because nothing here reads them.
    pub text: String,
    /// About the instructions of the program of Go, before it factors the
    /// common beginnings of alternatives.
    pub cost: u64,
    /// How deep its parts nest. The regex crate compiles them recursively.
    pub levels: u32,
}

type Range = (u32, u32);

/// Finds a Unicode class by the name in \p{name}: the name that the regex crate
/// has for it and the number of its ranges, with both cases if asked for.
pub type Property = fn(&str, bool) -> Option<(String, usize)>;

/// What Go's parser takes, or None.
pub fn read(pattern: &str, property: Property) -> Option<Expression> {
    let mut parser = Parser {
        rest: pattern.chars().collect(),
        flags: Flags::default(),
        open: vec![Group::default()],
        property,
    };
    // The next character is the last one of rest.
    parser.rest.reverse();
    parser.all()?;
    let mut last = parser.open.pop()?;
    if !parser.open.is_empty() {
        return None;
    }
    let piece = last.close();
    Some(Expression {
        text: piece.text,
        cost: piece.cost,
        levels: piece.levels,
    })
}

#[derive(Clone, Copy, Default, PartialEq)]
struct Flags {
    fold: bool,
    lines: bool,
    newline: bool,
}

/// What a repetition can follow.
#[derive(Clone, Default)]
struct Piece {
    text: String,
    /// The text is one element, so that a repetition takes all of it.
    whole: bool,
    cost: u64,
    /// The most copies of a part that the repetitions inside ask for.
    copies: u64,
    /// The levels of parts inside.
    levels: u32,
    /// The characters, if the piece is one of them.
    class: Option<Vec<Range>>,
    /// A character that Go joins with the ones beside it, and its fold flag.
    literal: Option<bool>,
}

#[derive(Default)]
struct Group {
    branches: Vec<Piece>,
    pieces: Vec<Piece>,
    captures: bool,
    /// The flags outside.
    flags: Flags,
}

const MOST: u32 = char::MAX as u32;
const MAX_COPIES: u64 = 1000;

impl Group {
    fn end_branch(&mut self) {
        let mut pieces = core::mem::take(&mut self.pieces);
        if let [_] = pieces.as_slice() {
            self.branches.extend(pieces.pop());
            return;
        }
        let (mut cost, mut nodes, mut before) = (0, 0, None);
        for piece in &pieces {
            if piece.literal.is_some() && piece.literal == before {
                cost += piece.cost - 1;
            } else {
                cost += piece.cost;
                nodes += 1;
            }
            before = piece.literal;
        }
        self.branches.push(Piece {
            text: pieces.iter().map(|p| p.text.as_str()).collect(),
            whole: false,
            cost: cost + u64::from(nodes != 1),
            copies: pieces.iter().map(|p| p.copies).max().unwrap_or(0),
            levels: 1 + pieces.iter().map(|p| p.levels).max().unwrap_or(0),
            class: None,
            literal: None,
        });
    }

    fn close(&mut self) -> Piece {
        self.end_branch();
        // Alternatives of one character are one class.
        let mut branches: Vec<Piece> = Vec::new();
        for next in core::mem::take(&mut self.branches) {
            if let Some(last) = branches.last_mut()
                && let (Some(a), Some(b)) = (&last.class, &next.class)
            {
                let both = joined([a.as_slice(), b].concat());
                last.cost = class_cost(&both);
                last.class = Some(both);
                last.text.push('|');
                last.text.push_str(&next.text);
                last.whole = false;
                last.literal = None;
                continue;
            }
            branches.push(next);
        }
        let mut piece = Piece {
            cost: branches.iter().map(|b| b.cost).sum(),
            copies: branches.iter().map(|b| b.copies).max().unwrap_or(0),
            levels: 1 + branches.iter().map(|b| b.levels).max().unwrap_or(0),
            ..Piece::default()
        };
        if let [one] = branches.as_slice() {
            piece = one.clone();
            if one.class.is_some() && !one.whole {
                piece.text = format!("(?:{})", one.text);
                piece.whole = true;
            }
        } else {
            let texts: Vec<&str> = branches.iter().map(|b| b.text.as_str()).collect();
            piece.text = format!("(?:{})", texts.join("|"));
            piece.whole = true;
            piece.cost += 1;
        }
        if self.captures {
            piece.cost += 1;
            piece.class = None;
            piece.literal = None;
        }
        piece
    }
}

/// The ranges in order, without those that touch.
fn joined(mut ranges: Vec<Range>) -> Vec<Range> {
    ranges.sort_unstable();
    let mut out: Vec<Range> = Vec::new();
    for (low, high) in ranges {
        match out.last_mut() {
            Some(last) if low <= last.1.saturating_add(1) => last.1 = last.1.max(high),
            _ => out.push((low, high)),
        }
    }
    out
}

fn class_cost(ranges: &[Range]) -> u64 {
    match ranges {
        [(a, b)] if a == b => 2,
        _ => 1 + 2 * ranges.len() as u64,
    }
}

fn complement(ranges: &[Range]) -> Vec<Range> {
    let mut out = Vec::new();
    let mut next = 0;
    for (low, high) in ranges {
        if *low > next {
            out.push((next, low - 1));
        }
        next = high + 1;
    }
    if next <= MOST {
        out.push((next, MOST));
    }
    out
}

/// The ranges with both cases of the ASCII letters in them, and with the two
/// characters outside ASCII that fold to one.
fn folded(ranges: &[Range]) -> Vec<Range> {
    let mut out = ranges.to_vec();
    for (low, high) in ranges {
        for (first, last, other) in [(0x41, 0x5a, 0x61), (0x61, 0x7a, 0x41)] {
            let (a, b) = ((*low).max(first), (*high).min(last));
            if a <= b {
                out.push((a - first + other, b - first + other));
            }
        }
    }
    let has = |out: &[Range], c: char| out.iter().any(|r| (r.0..=r.1).contains(&u32::from(c)));
    for (letter, far) in [('k', '\u{212a}'), ('s', '\u{17f}')] {
        if has(&out, letter) || has(&out, far) {
            let upper = letter.to_ascii_uppercase();
            out.extend([letter, upper, far].map(|c| (u32::from(c), u32::from(c))));
        }
    }
    joined(out)
}

/// The ranges as the elements of a class. No text has a surrogate.
fn elements(ranges: &[Range]) -> String {
    let mut out = String::new();
    for (low, high) in ranges {
        for (low, high) in [
            (*low, (*high).min(0xd7ff)),
            ((*low).max(0xe000), (*high).min(MOST)),
        ] {
            if low == high {
                out.push_str(&format!("\\x{{{low:x}}}"));
            } else if low < high {
                out.push_str(&format!("\\x{{{low:x}}}-\\x{{{high:x}}}"));
            }
        }
    }
    out
}

fn range(low: char, high: char) -> Range {
    (low.into(), high.into())
}

/// The ASCII classes by their names in [[:name:]].
fn named(name: &str) -> Option<Vec<Range>> {
    let (upper, lower, digit) = (range('A', 'Z'), range('a', 'z'), range('0', '9'));
    Some(match name {
        "alnum" => vec![digit, upper, lower],
        "alpha" => vec![upper, lower],
        "ascii" => vec![(0, 0x7f)],
        "blank" => vec![range('\t', '\t'), range(' ', ' ')],
        "cntrl" => vec![(0, 0x1f), (0x7f, 0x7f)],
        "digit" => vec![digit],
        "graph" => vec![range('!', '~')],
        "lower" => vec![lower],
        "print" => vec![range(' ', '~')],
        "punct" => vec![
            range('!', '/'),
            range(':', '@'),
            range('[', '`'),
            range('{', '~'),
        ],
        "space" => vec![range('\t', '\r'), range(' ', ' ')],
        "upper" => vec![upper],
        "word" => vec![digit, upper, range('_', '_'), lower],
        "xdigit" => vec![digit, range('A', 'F'), range('a', 'f')],
        _ => return None,
    })
}

/// The class of an escape such as \d.
fn perl(letter: char) -> Option<Vec<Range>> {
    match letter.to_ascii_lowercase() {
        'd' => named("digit"),
        's' => Some(vec![
            range('\t', '\n'),
            range('\u{c}', '\r'),
            range(' ', ' '),
        ]),
        'w' => named("word"),
        _ => None,
    }
}

#[derive(Default)]
struct Class {
    ranges: Vec<Range>,
    /// Elements that are Unicode classes, and the number of their ranges.
    unicode: String,
    count: usize,
}

impl Class {
    fn add(&mut self, ranges: &[Range], negated: bool, fold: bool) {
        let ranges = if fold {
            folded(ranges)
        } else {
            joined(ranges.to_vec())
        };
        if negated {
            self.ranges.extend(complement(&ranges));
        } else {
            self.ranges.extend(ranges);
        }
    }

    fn piece(self, negated: bool, fold: bool) -> Piece {
        let ranges = joined(self.ranges);
        let mut text = elements(&ranges);
        text.push_str(&self.unicode);
        let nothing = text.is_empty();
        if nothing {
            text = elements(&[(0, MOST)]);
        }
        text = format!("[{}{text}]", if negated != nothing { "^" } else { "" });
        if fold {
            text = format!("(?i:{text})");
        }
        let ranges = if negated { complement(&ranges) } else { ranges };
        let class = self.unicode.is_empty();
        Piece {
            text,
            whole: true,
            cost: class_cost(&ranges) + 2 * self.count as u64,
            copies: 0,
            levels: 1,
            literal: matches!(ranges.as_slice(), [(a, b)] if a == b && class).then_some(fold),
            class: class.then_some(ranges),
        }
    }
}

struct Parser {
    /// What is still to read, its first character last.
    rest: Vec<char>,
    flags: Flags,
    open: Vec<Group>,
    property: Property,
}

impl Parser {
    fn peek(&self, ahead: usize) -> Option<char> {
        let at = self.rest.len().checked_sub(ahead + 1)?;
        self.rest.get(at).copied()
    }

    /// Passes a text if it is next.
    fn eat(&mut self, text: &str) -> bool {
        let found = text
            .chars()
            .enumerate()
            .all(|(i, c)| self.peek(i) == Some(c));
        if found {
            self.skip(text.chars().count());
        }
        found
    }

    fn skip(&mut self, count: usize) {
        self.rest.truncate(self.rest.len().saturating_sub(count));
    }

    /// The text before the next end, and passes both.
    fn until(&mut self, end: &str) -> Option<String> {
        let mut text = String::new();
        while !self.eat(end) {
            text.push(self.rest.pop()?);
        }
        Some(text)
    }

    fn push(&mut self, piece: Piece) -> Option<()> {
        self.open.last_mut()?.pieces.push(piece);
        Some(())
    }

    fn literal(&mut self, code: u32) -> Option<()> {
        let fold = self.flags.fold;
        let mut class = Class::default();
        class.ranges.push((code, code));
        let mut piece = class.piece(false, fold);
        if let Some(c) = char::from_u32(code)
            && !fold
        {
            piece.text = if c.is_ascii_alphanumeric() {
                c.into()
            } else {
                format!("\\x{{{code:x}}}")
            };
        }
        self.push(piece)
    }

    fn assertion(&mut self, text: &str) -> Option<()> {
        self.push(Piece {
            text: format!("(?:{text})"),
            whole: true,
            cost: 1,
            levels: 1,
            ..Piece::default()
        })
    }

    fn all(&mut self) -> Option<()> {
        let mut repeated = false;
        while let Some(c) = self.rest.pop() {
            let again = core::mem::take(&mut repeated);
            match c {
                '(' if self.peek(0) == Some('?') => self.flags_or_group()?,
                '(' => self.group(true),
                '|' => self.open.last_mut()?.end_branch(),
                ')' => {
                    let mut group = self.open.pop()?;
                    self.flags = group.flags;
                    let piece = group.close();
                    self.push(piece)?;
                }
                '^' => self.assertion(if self.flags.lines { "(?m:^)" } else { "\\A" })?,
                '$' => self.assertion(if self.flags.lines { "(?m:$)" } else { "\\z" })?,
                '.' => self.any(self.flags.newline)?,
                '[' => self.class()?,
                '*' | '+' | '?' => {
                    self.repeat(&c.to_string(), 1, None, again)?;
                    repeated = true;
                }
                '{' => match self.bounds() {
                    Some((min, max, length)) => {
                        self.skip(length);
                        let most = max.unwrap_or(min);
                        if min > MAX_COPIES || most > MAX_COPIES || min > most {
                            return None;
                        }
                        let text = match max {
                            Some(max) => format!("{{{min},{max}}}"),
                            None => format!("{{{min},}}"),
                        };
                        self.repeat(&text, most.max(1), Some(most), again)?;
                        repeated = true;
                    }
                    None => self.literal('{'.into())?,
                },
                '\\' => self.escape()?,
                c => self.literal(c.into())?,
            }
        }
        Some(())
    }

    fn any(&mut self, newline: bool) -> Option<()> {
        let mut class = Class::default();
        if newline {
            class.ranges.push((0, MOST));
        } else {
            class.ranges = complement(&[range('\n', '\n')]);
        }
        let mut piece = class.piece(false, false);
        piece.cost = 1;
        self.push(piece)
    }

    fn group(&mut self, captures: bool) {
        self.open.push(Group {
            captures,
            flags: self.flags,
            ..Group::default()
        });
    }

    /// What follows "(?" up to the content of the group.
    fn flags_or_group(&mut self) -> Option<()> {
        self.skip(1);
        if self.eat("P<") || self.eat("<") {
            let name = self.until(">")?;
            let valid = name.chars().all(|c| c == '_' || c.is_ascii_alphanumeric());
            self.group(true);
            return (valid && !name.is_empty()).then_some(());
        }
        let (mut flags, mut on, mut seen) = (self.flags, true, false);
        loop {
            match self.rest.pop()? {
                'i' => flags.fold = on,
                'm' => flags.lines = on,
                's' => flags.newline = on,
                // Whether a repetition is greedy changes no answer here.
                'U' => {}
                '-' if on => {
                    (on, seen) = (false, false);
                    continue;
                }
                end @ (':' | ')') if on || seen => {
                    if end == ':' {
                        self.group(false);
                    }
                    self.flags = flags;
                    return Some(());
                }
                _ => return None,
            }
            seen = true;
        }
    }

    /// The bounds behind "{" and the length of their text. Other text is not a
    /// repetition.
    fn bounds(&self) -> Option<(u64, Option<u64>, usize)> {
        let mut at = 0;
        let number = |at: &mut usize| {
            let start = *at;
            let mut n: u64 = 0;
            while let Some(digit) = self.peek(*at).and_then(|c| c.to_digit(10)) {
                n = n.saturating_mul(10).saturating_add(digit.into());
                *at += 1;
            }
            let leading = self.peek(start) == Some('0') && *at > start + 1;
            (*at > start && !leading).then_some(n)
        };
        let min = number(&mut at)?;
        let mut max = Some(min);
        if self.peek(at) == Some(',') {
            at += 1;
            max = match self.peek(at) {
                Some('}') => None,
                _ => Some(number(&mut at)?),
            };
        }
        (self.peek(at) == Some('}')).then_some((min, max, at + 1))
    }

    /// Repeats the last piece. bounded is the count of {n,m}, which Go limits.
    fn repeat(&mut self, text: &str, times: u64, bounded: Option<u64>, again: bool) -> Option<()> {
        self.eat("?"); // A lazy repetition matches the same texts.
        let piece = self.open.last_mut()?.pieces.last_mut()?;
        if again {
            return None;
        }
        piece.text = if piece.whole {
            format!("{}{text}", piece.text)
        } else {
            format!("(?:{}){text}", piece.text)
        };
        piece.whole = false;
        piece.levels += 1;
        piece.cost = ((piece.cost + 1) * times).min(i32::MAX as u64);
        if let Some(most) = bounded {
            piece.copies = most.saturating_mul(piece.copies.max(1));
            if most >= 2 && piece.copies > MAX_COPIES {
                return None;
            }
        }
        piece.class = None;
        piece.literal = None;
        Some(())
    }

    /// A Unicode class or one such as \d, whose "\" was read.
    fn group_escape(&mut self, class: &mut Class) -> Option<bool> {
        let fold = self.flags.fold;
        let Some(letter) = self.peek(0) else {
            return Some(false);
        };
        if let Some(ranges) = perl(letter) {
            self.skip(1);
            class.add(&ranges, letter.is_ascii_uppercase(), fold);
            return Some(true);
        }
        if !matches!(letter, 'p' | 'P') {
            return Some(false);
        }
        self.skip(1);
        let name = match self.rest.pop()? {
            '{' => self.until("}")?,
            one => one.to_string(),
        };
        let (name, inverse) = match name.strip_prefix('^') {
            Some(name) => (name, true),
            None => (name.as_str(), false),
        };
        let (name, count) = (self.property)(name, fold)?;
        let sign = if inverse == (letter == 'P') { 'p' } else { 'P' };
        class.unicode.push_str(&format!("\\{sign}{{{name}}}"));
        class.count += count;
        Some(true)
    }

    fn escape(&mut self) -> Option<()> {
        match self.peek(0)? {
            'A' => self.assertion("\\A"),
            'z' => self.assertion("\\z"),
            'b' => self.assertion("(?-u:\\b)"),
            'B' => self.assertion("(?-u:\\B)"),
            // Any byte. Go does not know it; Bigtable does.
            'C' => self.any(true),
            'Q' => {
                self.skip(1);
                while !self.rest.is_empty() && !self.eat("\\E") {
                    let c = self.rest.pop()?;
                    self.literal(c.into())?;
                }
                return Some(());
            }
            _ => {
                let mut class = Class::default();
                if self.group_escape(&mut class)? {
                    let piece = class.piece(false, self.flags.fold);
                    return self.push(piece);
                }
                let code = self.character()?;
                return self.literal(code);
            }
        }?;
        self.skip(1);
        Some(())
    }

    /// The character of an escape whose "\" was read.
    fn character(&mut self) -> Option<u32> {
        let octal = |c: Option<char>| c.and_then(|c| c.to_digit(8));
        let c = self.rest.pop()?;
        Some(match c {
            'a' => 7,
            'f' => 12,
            'n' => 10,
            'r' => 13,
            't' => 9,
            'v' => 11,
            'x' if self.eat("{") => {
                let digits = self.until("}")?;
                if !digits.chars().all(|c| c.is_ascii_hexdigit()) {
                    return None;
                }
                let code = u32::from_str_radix(&digits, 16).ok()?;
                (code <= MOST).then_some(code)?
            }
            'x' => {
                let high = self.rest.pop()?.to_digit(16)?;
                high * 16 + self.rest.pop()?.to_digit(16)?
            }
            '0'..='7' if c == '0' || octal(self.peek(0)).is_some() => {
                let mut code = c.to_digit(8)?;
                for _ in 0..2 {
                    if let Some(digit) = octal(self.peek(0)) {
                        code = code * 8 + digit;
                        self.skip(1);
                    }
                }
                code
            }
            c if c.is_ascii() && !c.is_ascii_alphanumeric() => c.into(),
            _ => return None,
        })
    }

    /// A class whose "[" was read.
    fn class(&mut self) -> Option<()> {
        let (fold, negated) = (self.flags.fold, self.eat("^"));
        let mut class = Class::default();
        let mut first = true;
        while core::mem::take(&mut first) || self.peek(0) != Some(']') {
            if self.peek(0) == Some('[') && self.peek(1) == Some(':') {
                let behind = &self.rest[..self.rest.len() - 2];
                if behind.windows(2).any(|pair| pair == [']', ':']) {
                    self.skip(2);
                    let name = self.until(":]")?;
                    let name = name.as_str();
                    let (name, inverse) = match name.strip_prefix('^') {
                        Some(name) => (name, true),
                        None => (name, false),
                    };
                    class.add(&named(name)?, inverse, fold);
                    continue;
                }
            }
            let single = |parser: &mut Self| match parser.rest.pop()? {
                '\\' => parser.character(),
                c => Some(c.into()),
            };
            if self.peek(0) == Some('\\') {
                self.skip(1);
                if self.group_escape(&mut class)? {
                    continue;
                }
                self.rest.push('\\');
            }
            let low = single(self)?;
            let mut high = low;
            // The hyphen of [a-] is a character.
            if self.peek(0) == Some('-') && self.peek(1).is_some_and(|c| c != ']') {
                self.skip(1);
                high = single(self)?;
            }
            if high < low {
                return None;
            }
            class.add(&[(low, high)], false, fold);
        }
        self.skip(1);
        let piece = class.piece(negated, fold);
        self.push(piece)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The text and the cost of an expression. Only one Unicode class is known.
    fn found(pattern: &str) -> Option<(String, u64)> {
        let read = read(pattern, |name, _| {
            (name == "Lu").then(|| ("gc=Lu".into(), 3))
        })?;
        Some((read.text, read.cost))
    }

    #[test]
    fn go_syntax_becomes_that_of_the_regex_crate() {
        for (pattern, text) in [
            ("ab", "ab"),
            ("a&", "a\\x{26}"),
            (
                "\\C|\\Qa.\\E",
                "(?:[\\x{0}-\\x{d7ff}\\x{e000}-\\x{10ffff}]|a\\x{2e})",
            ),
            ("(?P<n>a)+?", "a+"),
            ("^$", "(?:\\A)(?:\\z)"),
            ("[a&&b]", "[\\x{26}\\x{61}-\\x{62}]"),
            (
                "[^\\D]",
                "[^\\x{0}-\\x{2f}\\x{3a}-\\x{d7ff}\\x{e000}-\\x{10ffff}]",
            ),
            ("\\P{^Lu}", "[\\p{gc=Lu}]"),
            ("a{,2}", "a\\x{7b}\\x{2c}2\\x{7d}"),
            ("(?i)k", "(?i:[\\x{6b}])"),
        ] {
            assert_eq!(
                found(pattern).map(|f| f.0).as_deref(),
                Some(text),
                "{pattern}"
            );
        }
        for wrong in [
            "(",
            ")",
            "*",
            "a**",
            "a{2}{3}",
            "a{1001}",
            "(a{100}){11}",
            "[b-a]",
            "[a",
            "\\8",
            "\\Z",
            "\\",
            "\\x{110000}",
            "\\pN",
            "(?=a)",
            "(?i",
            "(?P<n-m>a)",
            "[[:foo:]]",
            "(?i)*",
        ] {
            assert!(found(wrong).is_none(), "{wrong}");
        }
    }

    #[test]
    fn repetitions_multiply_the_cost() {
        let cost = |pattern: &str| found(pattern).map(|f| f.1);
        assert_eq!(cost("abc"), Some(4));
        assert_eq!(cost("a{500}"), Some(1500));
        assert_eq!(
            cost("(?:a{10}b){10}"),
            cost("(?:a{10}b){1}").map(|one| one * 10)
        );
        assert_eq!(cost("[a-c]"), cost("a|b|c"));
    }
}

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

/// The first and the last character of a range.
pub type Range = (u32, u32);

/// What the caller knows of Unicode.
#[derive(Clone, Copy)]
pub struct Unicode {
    /// Finds the class of the name in \p{name}.
    pub class: fn(&str) -> Option<Vec<Range>>,
    /// Adds the other cases of the characters.
    pub fold: fn(&[Range]) -> Vec<Range>,
}

/// What Go's parser takes, or None.
pub fn read(pattern: &str, unicode: Unicode) -> Option<Expression> {
    let mut parser = Parser {
        rest: pattern.chars().collect(),
        flags: Flags::default(),
        open: vec![Group::default()],
        unicode,
    };
    // The next character is the last one of rest.
    parser.rest.reverse();
    parser.all()?;
    let mut last = parser.open.pop()?;
    if !parser.open.is_empty() {
        return None;
    }
    let piece = last.close(unicode);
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

    fn close(&mut self, unicode: Unicode) -> Piece {
        self.end_branch();
        // Alternatives of one character are one class, or still that character.
        let mut branches: Vec<Piece> = Vec::new();
        for next in core::mem::take(&mut self.branches) {
            if let Some(last) = branches.last_mut()
                && let (Some(a), Some(b)) = (&last.class, &next.class)
            {
                if last.literal.is_some() && last.literal == next.literal && a == b {
                    continue;
                }
                let both = joined([a.as_slice(), b].concat());
                *last = Piece::of(both, None);
                if matches!(
                    last.class.as_deref(),
                    Some([(0, MOST)] | [(0, 9), (11, MOST)])
                ) {
                    last.cost = 1; // as of a dot
                }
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
            piece = match &one.class {
                Some(class) if one.literal.is_none() && one.cost > 1 => {
                    Piece::characters(class.clone(), unicode)
                }
                _ => one.clone(),
            };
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

impl Piece {
    /// One of some characters.
    fn of(ranges: Vec<Range>, literal: Option<bool>) -> Self {
        let text = match elements(&ranges) {
            nothing if nothing.is_empty() => format!("[^{}]", elements(&[(0, MOST)])),
            some => format!("[{some}]"),
        };
        Self {
            text,
            whole: true,
            cost: match literal {
                Some(_) => 2,
                None => 1 + 2 * ranges.len() as u64,
            },
            levels: 1,
            class: Some(ranges),
            literal,
            ..Self::default()
        }
    }

    /// A class. Go reads one of a single letter as the letter.
    fn characters(ranges: Vec<Range>, unicode: Unicode) -> Self {
        let literal = match ranges.as_slice() {
            [(a, b)] if a == b => Some(false),
            [(a, b), (c, d)] if a == b && c == d => {
                ((unicode.fold)(&[(*a, *b)]) == ranges).then_some(true)
            }
            _ => None,
        };
        Self::of(ranges, literal)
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

struct Parser {
    /// What is still to read, its first character last.
    rest: Vec<char>,
    flags: Flags,
    open: Vec<Group>,
    unicode: Unicode,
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
        let one = [(code, code)];
        let ranges = if self.flags.fold {
            (self.unicode.fold)(&one)
        } else {
            one.into()
        };
        self.push(Piece::of(ranges, Some(self.flags.fold)))
    }

    /// Adds the elements of a class that an escape or a name stands for.
    fn add(&self, class: &mut Vec<Range>, ranges: Vec<Range>, negated: bool) {
        let ranges = if self.flags.fold {
            (self.unicode.fold)(&ranges)
        } else {
            joined(ranges)
        };
        class.extend(if negated { complement(&ranges) } else { ranges });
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
                    let piece = group.close(self.unicode);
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
        let ranges = if newline {
            vec![(0, MOST)]
        } else {
            complement(&[range('\n', '\n')])
        };
        let mut piece = Piece::of(ranges, None);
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
    fn group_escape(&mut self, class: &mut Vec<Range>) -> Option<bool> {
        let Some(letter) = self.peek(0) else {
            return Some(false);
        };
        if let Some(ranges) = perl(letter) {
            self.skip(1);
            self.add(class, ranges, letter.is_ascii_uppercase());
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
        let ranges = (self.unicode.class)(name)?;
        self.add(class, ranges, inverse != (letter == 'P'));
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
                let mut class = Vec::new();
                if self.group_escape(&mut class)? {
                    return self.push(Piece::characters(joined(class), self.unicode));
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
        let negated = self.eat("^");
        let mut class = Vec::new();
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
                    self.add(&mut class, named(name)?, inverse);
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
            self.add(&mut class, vec![(low, high)], false);
        }
        self.skip(1);
        let ranges = joined(class);
        let ranges = if negated { complement(&ranges) } else { ranges };
        self.push(Piece::characters(ranges, self.unicode))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Only k has another case, and only Lu has a class.
    const UNICODE: Unicode = Unicode {
        class: |name| (name == "Lu").then(|| vec![range('A', 'Z')]),
        fold: |ranges| {
            let other = |r: &Range| (*r == range('k', 'k')).then(|| range('K', 'K'));
            joined(
                ranges
                    .iter()
                    .copied()
                    .chain(ranges.iter().filter_map(other))
                    .collect(),
            )
        },
    };

    fn text(pattern: &str) -> Option<String> {
        read(pattern, UNICODE).map(|found| found.text)
    }

    #[test]
    fn go_syntax_becomes_that_of_the_regex_crate() {
        for (pattern, expected) in [
            ("a&", r"[\x{61}][\x{26}]"),
            (
                r"\C|\Qa.\E",
                r"(?:[\x{0}-\x{d7ff}\x{e000}-\x{10ffff}]|[\x{61}][\x{2e}])",
            ),
            ("(?P<n>a)+?", r"[\x{61}]+"),
            ("(?:ab){2}", r"(?:[\x{61}][\x{62}]){2,2}"),
            ("^$", r"(?:\A)(?:\z)"),
            ("a|b|d", r"[\x{61}-\x{62}\x{64}]"),
            ("[a&&b]", r"[\x{26}\x{61}-\x{62}]"),
            (r"[^\D]", r"[\x{30}-\x{39}]"),
            (r"\P{^Lu}", r"[\x{41}-\x{5a}]"),
            ("a{,2}", r"[\x{61}][\x{7b}][\x{2c}][\x{32}][\x{7d}]"),
            ("(?i)k(?-i)k", r"[\x{4b}\x{6b}][\x{6b}]"),
            (
                r"[^\x{0}-\x{10ffff}]",
                r"[^\x{0}-\x{d7ff}\x{e000}-\x{10ffff}]",
            ),
        ] {
            assert_eq!(text(pattern).as_deref(), Some(expected), "{pattern}");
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
            r"\8",
            r"\Z",
            r"\",
            r"\x{110000}",
            r"\pN",
            "(?=a)",
            "(?i",
            "(?P<n-m>a)",
            "[[:foo:]]",
            "(?i)*",
        ] {
            assert_eq!(text(wrong), None, "{wrong}");
        }
    }

    #[test]
    fn repetitions_multiply_the_cost() {
        let cost = |pattern: &str| read(pattern, UNICODE).map(|found| found.cost);
        assert_eq!(cost("abc"), Some(4));
        assert_eq!(cost("a{500}"), Some(1500));
        assert_eq!(
            cost("(?:a{10}b){10}"),
            cost("(?:a{10}b){1}").map(|one| one * 10)
        );
        assert_eq!(cost("[a-c]"), cost("a|b|c"));
        let levels = |pattern: &str| read(pattern, UNICODE).map(|found| found.levels);
        assert_eq!(levels("((a))"), levels("a"));
        assert_eq!(levels("(?:a*b|c)*"), levels("a").map(|one| one + 4));
    }
}

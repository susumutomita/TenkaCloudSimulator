//! The syntax of regular expressions in Go, which is the one of RE2. This
//! follows regexp/syntax of Go, Copyright 2011 The Go Authors, BSD-3-Clause.
//! The tree has the same shape, because its size counts as work of a run.
use super::class::{self, LAST, Set};

/// The order matters where two of them become one.
#[derive(Clone, Copy, Debug, PartialEq, PartialOrd)]
pub enum Op {
    NoMatch,
    EmptyMatch,
    Literal,
    Class,
    AnyNotNewline,
    Any,
    BeginLine,
    EndLine,
    BeginText,
    EndText,
    WordBoundary,
    NoWordBoundary,
    Capture,
    Star,
    Plus,
    Quest,
    Repeat,
    Concat,
    Alternate,
    LeftParen,
    VerticalBar,
}

const FOLD: u16 = 1;
const DOT_NEWLINE: u16 = 2;
const ONE_LINE: u16 = 4;
const LAZY: u16 = 8;

#[derive(Clone, Debug)]
pub struct Tree {
    pub op: Op,
    flags: u16,
    /// The characters of a literal, or the pairs of a class.
    pub runes: Vec<u32>,
    pub subs: Vec<Tree>,
    pub min: i64,
    /// -1 has no limit.
    pub max: i64,
    captures: bool,
}

fn tree(op: Op, flags: u16) -> Tree {
    Tree {
        op,
        flags,
        runes: Vec::new(),
        subs: Vec::new(),
        min: 0,
        max: 0,
        captures: false,
    }
}

impl Tree {
    pub fn folds(&self) -> bool {
        self.flags & FOLD != 0
    }
    pub fn lazy(&self) -> bool {
        self.flags & LAZY != 0
    }
    fn is_class(&self) -> bool {
        self.op == Op::Literal && self.runes.len() == 1
            || matches!(self.op, Op::Class | Op::AnyNotNewline | Op::Any)
    }
    /// Whether two parts that begin an alternative are the same.
    fn same(&self, other: &Self) -> bool {
        self.op == other.op
            && self.runes == other.runes
            && (self.op != Op::Literal || self.folds() == other.folds())
            && (self.op != Op::Repeat
                || (self.lazy(), self.min, self.max) == (other.lazy(), other.min, other.max))
            && self.subs.len() == other.subs.len()
            && self.subs.iter().zip(&other.subs).all(|(a, b)| a.same(b))
    }
    fn fixed(&self) -> bool {
        self.op == Op::Repeat && self.min == self.max && self.subs[0].is_class()
    }
    fn repeats_at_most(&self, mut most: i64) -> bool {
        if self.op == Op::Repeat {
            let count = match self.max {
                0 => return true,
                -1 => self.min,
                max => max,
            };
            if count > most {
                return false;
            }
            if count > 0 {
                most /= count;
            }
        }
        self.subs.iter().all(|sub| sub.repeats_at_most(most))
    }
    fn set(&self) -> Set {
        if self.op != Op::Literal {
            return self.runes.clone();
        }
        let c = self.runes[0];
        if self.folds() {
            class::fold(&[c, c])
        } else {
            vec![c, c]
        }
    }
    fn tidy(&mut self) {
        if self.op != Op::Class {
            return;
        }
        self.runes = class::clean(std::mem::take(&mut self.runes));
        if self.runes == [0, LAST] {
            *self = tree(Op::Any, self.flags);
        } else if self.runes == [0, 9, 11, LAST] {
            *self = tree(Op::AnyNotNewline, self.flags);
        }
    }
    /// Takes in another class. The caller gives the one with the lower order.
    fn merge(&mut self, other: &Self) {
        match self.op {
            Op::AnyNotNewline => {
                let newline = match other.op {
                    Op::Any => true,
                    Op::AnyNotNewline => false,
                    Op::Literal => other.runes == [10],
                    _ => other.runes.chunks(2).any(|p| (p[0]..=p[1]).contains(&10)),
                };
                if newline {
                    self.op = Op::Any;
                }
            }
            Op::Class => self.runes.extend(other.set()),
            Op::Literal if self.runes != other.runes || self.flags != other.flags => {
                self.runes = [self.set(), other.set()].concat();
                self.op = Op::Class;
            }
            _ => {}
        }
    }
    fn leading_text(&self) -> (&[u32], u16) {
        let first = match self.op {
            Op::Concat => self.subs.first().unwrap_or(self),
            _ => self,
        };
        match first.op {
            Op::Literal => (&first.runes, first.flags & FOLD),
            _ => (&[], 0),
        }
    }
    fn without_text(mut self, count: usize) -> Self {
        if self.op == Op::Concat && !self.subs.is_empty() {
            let first = self.subs.remove(0).without_text(count);
            if first.op != Op::EmptyMatch {
                self.subs.insert(0, first);
            } else if self.subs.len() < 2 {
                return self.subs.pop().unwrap_or(tree(Op::EmptyMatch, 0));
            }
        } else if self.op == Op::Literal {
            self.runes.drain(..count);
            if self.runes.is_empty() {
                self.op = Op::EmptyMatch;
            }
        }
        self
    }
    fn leading(&self) -> Option<&Self> {
        let first = match self.op {
            Op::Concat => self.subs.first().unwrap_or(self),
            _ => self,
        };
        Some(first).filter(|first| first.op != Op::EmptyMatch)
    }
    fn without_leading(mut self) -> Self {
        if self.op == Op::Concat && !self.subs.is_empty() {
            self.subs.remove(0);
            if self.subs.len() < 2 {
                return self.subs.pop().unwrap_or(tree(Op::EmptyMatch, 0));
            }
            return self;
        }
        tree(Op::EmptyMatch, 0)
    }
}

fn collapse(mut subs: Vec<Tree>, op: Op) -> Tree {
    if subs.len() == 1 {
        return subs.remove(0);
    }
    let mut flat = Vec::with_capacity(subs.len());
    for sub in subs {
        if sub.op == op {
            flat.extend(sub.subs);
        } else {
            flat.push(sub);
        }
    }
    if op == Op::Alternate {
        flat = factor(flat);
        if flat.len() == 1 {
            return flat.remove(0);
        }
    }
    let mut all = tree(op, 0);
    all.subs = flat;
    all
}

/// Takes out what alternatives have in common.
fn factor(subs: Vec<Tree>) -> Vec<Tree> {
    if subs.len() < 2 {
        return subs;
    }
    let with_prefix = |prefix: Tree, rest: Vec<Tree>| {
        let mut all = tree(Op::Concat, 0);
        all.subs = vec![prefix, collapse(rest, Op::Alternate)];
        all
    };

    // A text that several ones begin with.
    let mut out = Vec::new();
    let mut run: Vec<Tree> = Vec::new();
    let (mut text, mut flags) = (Vec::new(), 0);
    let flush = |run: &mut Vec<Tree>, text: &[u32], flags: u16, out: &mut Vec<Tree>| {
        if run.len() < 2 {
            out.append(run);
            return;
        }
        let mut prefix = tree(Op::Literal, flags);
        prefix.runes = text.to_vec();
        let rest = run.drain(..).map(|t| t.without_text(text.len())).collect();
        out.push(with_prefix(prefix, rest));
    };
    for sub in subs {
        let (own, own_flags) = sub.leading_text();
        if own_flags == flags {
            let same = own.iter().zip(&text).take_while(|(a, b)| a == b).count();
            if same > 0 {
                text.truncate(same);
                run.push(sub);
                continue;
            }
        }
        flush(&mut run, &text, flags, &mut out);
        (text, flags) = (own.to_vec(), own_flags);
        run.push(sub);
    }
    flush(&mut run, &text, flags, &mut out);

    // A class that several ones begin with.
    let subs = std::mem::take(&mut out);
    let mut first: Option<Tree> = None;
    let flush = |run: &mut Vec<Tree>, first: Option<Tree>, out: &mut Vec<Tree>| {
        let Some(first) = first.filter(|_| run.len() > 1) else {
            out.append(run);
            return;
        };
        let rest = run.drain(..).map(Tree::without_leading).collect();
        out.push(with_prefix(first, rest));
    };
    for sub in subs {
        let own = sub.leading();
        if let (Some(first), Some(own)) = (&first, own)
            && first.same(own)
            && (first.is_class() || first.fixed())
        {
            run.push(sub);
            continue;
        }
        let own = own.cloned();
        flush(&mut run, std::mem::replace(&mut first, own), &mut out);
        run.push(sub);
    }
    flush(&mut run, first, &mut out);

    // Classes next to each other become one.
    let subs = std::mem::take(&mut out);
    let flush = |run: &mut Vec<Tree>, out: &mut Vec<Tree>| {
        if run.len() < 2 {
            out.append(run);
            return;
        }
        let mut most = 0;
        for (j, sub) in run.iter().enumerate().skip(1) {
            let (a, b) = (&run[most], sub);
            if a.op < b.op || a.op == b.op && a.runes.len() < b.runes.len() {
                most = j;
            }
        }
        run.swap(0, most);
        let mut all = run.remove(0);
        for sub in run.drain(..) {
            all.merge(&sub);
        }
        all.tidy();
        out.push(all);
    };
    for sub in subs {
        if sub.is_class() {
            run.push(sub);
        } else {
            flush(&mut run, &mut out);
            out.push(sub);
        }
    }
    flush(&mut run, &mut out);

    out.dedup_by(|a, b| a.op == Op::EmptyMatch && b.op == Op::EmptyMatch);
    out
}

struct Parser {
    flags: u16,
    stack: Vec<Tree>,
}

fn next(text: &str) -> Option<(char, &str)> {
    let mut chars = text.chars();
    Some((chars.next()?, chars.as_str()))
}

/// Reads a pattern with the flags of package regexp. None is one that is not valid.
pub fn parse(pattern: &str) -> Option<Tree> {
    let mut p = Parser {
        flags: ONE_LINE,
        stack: Vec::new(),
    };
    let mut t = pattern;
    let mut repeated = false;
    while let Some((c, rest)) = next(t) {
        let mut repeat = None;
        match c {
            '(' if rest.starts_with('?') => t = p.group_flags(t)?,
            '(' => {
                let mut group = tree(Op::LeftParen, p.flags);
                group.captures = true;
                p.push(group);
                t = rest;
            }
            '|' => {
                p.concat();
                if !p.swap_bar() {
                    p.op(Op::VerticalBar);
                }
                t = rest;
            }
            ')' => {
                p.right_paren()?;
                t = rest;
            }
            '^' | '$' | '.' => {
                let line = p.flags & ONE_LINE == 0;
                p.op(match c {
                    '^' if line => Op::BeginLine,
                    '^' => Op::BeginText,
                    '$' if line => Op::EndLine,
                    '$' => Op::EndText,
                    _ if p.flags & DOT_NEWLINE != 0 => Op::Any,
                    _ => Op::AnyNotNewline,
                });
                t = rest;
            }
            '[' => t = p.class(t)?,
            '*' => repeat = Some((Op::Star, 0, 0, rest)),
            '+' => repeat = Some((Op::Plus, 0, 0, rest)),
            '?' => repeat = Some((Op::Quest, 0, 0, rest)),
            '{' => match counts(rest) {
                Some((min, max, rest)) => {
                    if !(0..=1000).contains(&min) || max > 1000 || max >= 0 && min > max {
                        return None;
                    }
                    repeat = Some((Op::Repeat, min, max, rest));
                }
                None => {
                    p.literal('{'.into());
                    t = rest;
                }
            },
            '\\' => t = p.backslash(t, rest)?,
            _ => {
                p.literal(c.into());
                t = rest;
            }
        }
        let Some((op, min, max, mut rest)) = repeat else {
            repeated = false;
            continue;
        };
        let mut flags = p.flags;
        if let Some(after) = rest.strip_prefix('?') {
            rest = after;
            flags ^= LAZY;
        }
        if repeated {
            return None;
        }
        let sub = p.stack.pop().filter(|sub| sub.op < Op::LeftParen)?;
        let mut all = tree(op, flags);
        (all.min, all.max) = (min, max);
        all.subs.push(sub);
        if (min >= 2 || max >= 2) && !all.repeats_at_most(1000) {
            return None;
        }
        p.stack.push(all);
        t = rest;
        repeated = true;
    }
    p.end_alternatives();
    let whole = p.stack.pop()?;
    p.stack.is_empty().then_some(whole)
}

/// The numbers of a repetition after its brace. -1 as the first is too large.
fn counts(text: &str) -> Option<(i64, i64, &str)> {
    fn integer(text: &str) -> Option<(i64, &str)> {
        let end = text.find(|c: char| !c.is_ascii_digit())?;
        let digits = &text[..end];
        if digits.is_empty() || digits.len() > 1 && digits.starts_with('0') {
            return None;
        }
        Some((digits.parse().unwrap_or(-1), &text[end..]))
    }
    let (mut min, mut rest) = integer(text)?;
    let mut max = min;
    if let Some(after) = rest.strip_prefix(',') {
        rest = after;
        if after.starts_with('}') {
            max = -1;
        } else {
            (max, rest) = integer(after)?;
            if max < 0 {
                min = -1;
            }
        }
    }
    Some((min, max, rest.strip_prefix('}')?))
}

impl Parser {
    fn op(&mut self, op: Op) {
        self.push(tree(op, self.flags));
    }
    fn push(&mut self, mut re: Tree) {
        if re.op == Op::Class {
            let single = re.runes.len() == 2 && re.runes[0] == re.runes[1];
            let cases = match re.runes.as_slice() {
                [a, b, c, d] if a == b && c == d => class::cases(*a) == [*a, *c],
                [a, b] if a + 1 == *b => class::cases(*a) == [*a, *b],
                _ => false,
            };
            if single || cases {
                let flags = if single {
                    self.flags & !FOLD
                } else {
                    self.flags | FOLD
                };
                if self.join(Some((re.runes[0], flags))) {
                    return;
                }
                re.op = Op::Literal;
                re.runes.truncate(1);
                re.flags = flags;
                self.stack.push(re);
                return;
            }
        }
        self.join(None);
        self.stack.push(re);
    }
    /// Makes one of two texts at the end of the stack, and can put a character
    /// in the place of the second one.
    fn join(&mut self, more: Option<(u32, u16)>) -> bool {
        let [.., a, b] = self.stack.as_mut_slice() else {
            return false;
        };
        if a.op != Op::Literal || b.op != Op::Literal || a.folds() != b.folds() {
            return false;
        }
        a.runes.append(&mut b.runes);
        if let Some((c, flags)) = more {
            b.runes.push(c);
            b.flags = flags;
            return true;
        }
        self.stack.pop();
        false
    }
    fn literal(&mut self, c: u32) {
        let mut re = tree(Op::Literal, self.flags);
        re.runes.push(if re.folds() {
            class::cases(c).first().copied().unwrap_or(c)
        } else {
            c
        });
        self.push(re);
    }
    fn set(&mut self, set: Set) {
        let mut re = tree(Op::Class, self.flags);
        re.runes = set;
        self.push(re);
    }
    /// The parts since the last parenthesis or bar.
    fn parts(&mut self) -> Vec<Tree> {
        let is_part = |t: &&Tree| t.op < Op::LeftParen;
        let count = self.stack.iter().rev().take_while(is_part).count();
        self.stack.split_off(self.stack.len() - count)
    }
    fn concat(&mut self) {
        self.join(None);
        let subs = self.parts();
        self.push(if subs.is_empty() {
            tree(Op::EmptyMatch, 0)
        } else {
            collapse(subs, Op::Concat)
        });
    }
    fn end_alternatives(&mut self) {
        self.concat();
        if self.swap_bar() {
            self.stack.pop();
        }
        let mut subs = self.parts();
        if let Some(last) = subs.last_mut() {
            last.tidy();
        }
        self.push(if subs.is_empty() {
            tree(Op::NoMatch, 0)
        } else {
            collapse(subs, Op::Alternate)
        });
    }
    /// Moves a bar behind the alternative after it, or joins two classes.
    fn swap_bar(&mut self) -> bool {
        let n = self.stack.len();
        if n < 2 || self.stack[n - 2].op != Op::VerticalBar {
            return false;
        }
        if n >= 3 && self.stack[n - 1].is_class() && self.stack[n - 3].is_class() {
            let mut low = self.stack.pop();
            if let (Some(low), Some(high)) = (&mut low, self.stack.get_mut(n - 3)) {
                if low.op > high.op {
                    std::mem::swap(low, high);
                }
                high.merge(low);
            }
            return true;
        }
        if n >= 3 {
            self.stack[n - 3].tidy();
        }
        self.stack.swap(n - 1, n - 2);
        true
    }
    fn right_paren(&mut self) -> Option<()> {
        self.end_alternatives();
        let inner = self.stack.pop()?;
        let mut group = self.stack.pop().filter(|g| g.op == Op::LeftParen)?;
        self.flags = group.flags;
        if group.captures {
            group.op = Op::Capture;
            group.subs.push(inner);
            self.push(group);
        } else {
            self.push(inner);
        }
        Some(())
    }
    /// What begins with (?: a name or flags.
    fn group_flags<'a>(&mut self, text: &'a str) -> Option<&'a str> {
        let named = text
            .strip_prefix("(?P<")
            .or_else(|| text.strip_prefix("(?<"));
        if let Some(named) = named.filter(|_| text.len() > 3) {
            let (name, rest) = named.split_once('>')?;
            if name.is_empty() || !name.chars().all(|c| c == '_' || c.is_ascii_alphanumeric()) {
                return None;
            }
            let mut group = tree(Op::LeftParen, self.flags);
            group.captures = true;
            self.push(group);
            return Some(rest);
        }
        let mut flags = self.flags;
        let (mut off, mut seen) = (false, false);
        let mut text = &text[2..];
        while let Some((c, rest)) = next(text) {
            text = rest;
            match c {
                'i' => flags |= FOLD,
                'm' => flags &= !ONE_LINE,
                's' => flags |= DOT_NEWLINE,
                'U' => flags |= LAZY,
                '-' if !off => {
                    off = true;
                    flags = !flags;
                    seen = false;
                    continue;
                }
                ':' | ')' if !off || seen => {
                    if off {
                        flags = !flags;
                    }
                    if c == ':' {
                        self.op(Op::LeftParen);
                    }
                    self.flags = flags;
                    return Some(rest);
                }
                _ => return None,
            }
            seen = true;
        }
        None
    }

    fn backslash<'a>(&mut self, text: &'a str, after: &'a str) -> Option<&'a str> {
        let (c, rest) = next(after)?;
        match c {
            'A' => self.op(Op::BeginText),
            'b' => self.op(Op::WordBoundary),
            'B' => self.op(Op::NoWordBoundary),
            'z' => self.op(Op::EndText),
            'C' => return None,
            'Q' => {
                let (literal, rest) = rest.split_once("\\E").unwrap_or((rest, ""));
                literal.chars().for_each(|c| self.literal(c.into()));
                return Some(rest);
            }
            _ => {
                if let Some((set, rest)) = self.named(text)? {
                    self.set(set);
                    return Some(rest);
                }
                let (c, rest) = escape(after)?;
                self.literal(c);
                return Some(rest);
            }
        }
        Some(rest)
    }
    /// A class such as \d or \pL. Some(None) is something else.
    #[allow(clippy::type_complexity)]
    fn named<'a>(&self, text: &'a str) -> Option<Option<(Set, &'a str)>> {
        let Some((c, mut rest)) = text.strip_prefix('\\').and_then(next) else {
            return Some(None);
        };
        let mut negative = c.is_ascii_uppercase();
        let set = match c {
            'd' | 'D' | 's' | 'S' | 'w' | 'W' => {
                class::group(c.to_ascii_lowercase().encode_utf8(&mut [0]))?.to_vec()
            }
            'p' | 'P' => {
                let mut name;
                (name, rest) = match rest.strip_prefix('{') {
                    Some(name) => name.split_once('}')?,
                    None => rest.split_at(next(rest)?.0.len_utf8()),
                };
                if let Some(other) = name.strip_prefix('^') {
                    negative = !negative;
                    name = other;
                }
                class::property(name)?
            }
            _ => return Some(None),
        };
        Some(Some((self.signed(set, negative), rest)))
    }
    fn signed(&self, mut set: Set, negative: bool) -> Set {
        if self.flags & FOLD != 0 {
            set = class::fold(&set);
        }
        if negative { class::negate(&set) } else { set }
    }

    fn class<'a>(&mut self, text: &'a str) -> Option<&'a str> {
        let mut t = &text[1..];
        let negative = t.starts_with('^');
        if negative {
            t = &t[1..];
        }
        let mut set = Set::new();
        let mut first = true;
        while first || !t.starts_with(']') {
            first = false;
            if let Some(name) = t.strip_prefix("[:")
                && let Some((name, rest)) = name.split_once(":]")
            {
                let bare = name.strip_prefix('^');
                let known = bare.unwrap_or(name);
                let group = class::group(known).filter(|_| known.len() > 1)?;
                set.extend(self.signed(group.to_vec(), bare.is_some()));
                t = rest;
                continue;
            }
            if let Some((more, rest)) = self.named(t)? {
                set.extend(more);
                t = rest;
                continue;
            }
            let (lo, hi);
            (lo, t) = class_char(t)?;
            if t.len() > 1 && t.starts_with('-') && !t[1..].starts_with(']') {
                (hi, t) = class_char(&t[1..])?;
                if hi < lo {
                    return None;
                }
            } else {
                hi = lo;
            }
            set.extend(self.signed(vec![lo, hi], false));
        }
        let set = class::clean(set);
        self.set(if negative { class::negate(&set) } else { set });
        Some(&t[1..])
    }
}

fn class_char(text: &str) -> Option<(u32, &str)> {
    match text.strip_prefix('\\') {
        Some(after) => escape(after),
        None => next(text).map(|(c, rest)| (c.into(), rest)),
    }
}

/// The character of an escape, after its backslash.
fn escape(text: &str) -> Option<(u32, &str)> {
    let (c, rest) = next(text)?;
    let code = match c {
        '0'..='7' => {
            let octal = |c: &u8| (b'0'..=b'7').contains(c);
            let more = rest.bytes().take(2).take_while(octal).count();
            if c != '0' && more == 0 {
                return None;
            }
            let digits = &text[..1 + more];
            return Some((u32::from_str_radix(digits, 8).ok()?, &rest[more..]));
        }
        'x' => {
            let (digits, rest) = match rest.strip_prefix('{') {
                Some(long) => long.split_once('}')?,
                None => rest.split_at_checked(2)?,
            };
            if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_hexdigit()) {
                return None;
            }
            let digits = match digits.trim_start_matches('0') {
                "" => "0",
                digits => digits,
            };
            let code = u32::from_str_radix(digits, 16).ok()?;
            return (code <= LAST).then_some((code, rest));
        }
        'a' => 7,
        'f' => 12,
        'n' => 10,
        'r' => 13,
        't' => 9,
        'v' => 11,
        c if c.is_ascii() && !c.is_ascii_alphanumeric() => c.into(),
        _ => return None,
    };
    Some((code, rest))
}

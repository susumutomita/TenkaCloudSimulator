//! Regular expressions of package regexp after Longest: the leftmost match and,
//! of these, the longest. A search there cannot be stopped, and its time grows
//! with the square of the text when each match looks at all that follows. So
//! this follows all states itself and charges every character.
use super::value::{R, value_error};
use std::rc::Rc;
use syntax::{Op, Tree};

mod class;
mod syntax;

/// Bytes of a pattern.
const MAX_PATTERN: usize = 1000;
/// Repetitions in one another make a large program from a short pattern.
const MAX_PROGRAM: usize = 50_000;

/// Where a match stands in a text, in bytes.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Span {
    pub from: usize,
    pub to: usize,
}

enum Step {
    Fail,
    Match,
    Both(usize, usize),
    Empty(u8, usize),
    Next(usize),
    /// Reads a character of the pairs.
    Read(Rc<[u32]>, usize),
}

const BEGIN_LINE: u8 = 1;
const END_LINE: u8 = 2;
const BEGIN_TEXT: u8 = 4;
const END_TEXT: u8 = 8;
const BOUNDARY: u8 = 16;
const NO_BOUNDARY: u8 = 32;

/// Finds the leftmost longest matches of a pattern, at most so many.
pub fn search(
    text: &str,
    pattern: &str,
    most: usize,
    charge: &mut dyn FnMut(usize) -> R<()>,
) -> R<Vec<Span>> {
    if pattern.len() > MAX_PATTERN {
        return value_error(format!(
            "The simulator accepts a regular expression of at most {MAX_PATTERN} bytes"
        ));
    }
    let Some(tree) = syntax::parse(pattern) else {
        return value_error("The regular expression is not valid");
    };
    let size = instructions(&tree);
    if size > MAX_PROGRAM {
        return value_error(
            "The repetitions of the regular expression are larger than the limit of the simulator",
        );
    }
    charge(200 * size)?;
    let (program, start) = compile(&tree);
    let mut finder = Finder {
        added: vec![0; program.len()],
        program,
        start,
        list: 0,
        visited: 0,
        stack: Vec::new(),
    };
    let (mut found, mut last, mut at) = (Vec::new(), None, 0);
    while at <= text.len() && found.len() < most {
        let Some(m) = finder.next(text, at, charge)? else {
            break;
        };
        // An empty match right after another match does not count.
        let counts = m.to != at || Some(m.from) != last;
        at = if m.to == at {
            at + text[at..].chars().next().map_or(1, char::len_utf8)
        } else {
            m.to
        };
        last = Some(m.to);
        if counts {
            found.push(m);
        }
    }
    Ok(found)
}

/// About the size of the program of a regular expression.
fn instructions(tree: &Tree) -> usize {
    let mut size = 2;
    if tree.op == Op::Literal {
        size += tree.runes.len();
    }
    for sub in &tree.subs {
        size = (size + instructions(sub)).min(MAX_PROGRAM + 1);
    }
    if tree.op == Op::Repeat {
        size *= tree.min.max(tree.max).max(1) as usize;
    }
    size.min(MAX_PROGRAM + 1)
}

/// A tree without counted repetitions. Its parts are shared where they repeat.
enum Plain {
    Empty,
    Never,
    Read(Vec<Rc<[u32]>>),
    At(u8),
    Capture(Rc<Plain>),
    Star(Rc<Plain>, bool),
    Plus(Rc<Plain>, bool),
    /// x? with so many more x before it, each of which can be the last one.
    Quest(Rc<Plain>, bool, Option<(Rc<Plain>, usize)>),
    Concat(Vec<Rc<Plain>>),
    Alternate(Vec<Rc<Plain>>),
}

/// Patterns nest deeply, so the functions that call themselves do little else.
fn simplify(tree: &Tree) -> Rc<Plain> {
    let mut subs = Vec::with_capacity(tree.subs.len());
    for sub in &tree.subs {
        subs.push(simplify(sub));
    }
    plain(tree, subs)
}
fn plain(tree: &Tree, mut subs: Vec<Rc<Plain>>) -> Rc<Plain> {
    Rc::new(match tree.op {
        Op::NoMatch | Op::LeftParen | Op::VerticalBar => Plain::Never,
        Op::EmptyMatch => Plain::Empty,
        Op::Literal => {
            let set = |c: &u32| {
                let cases = if tree.folds() {
                    class::cases(*c)
                } else {
                    vec![*c]
                };
                cases.into_iter().flat_map(|c| [c, c]).collect()
            };
            Plain::Read(tree.runes.iter().map(set).collect())
        }
        Op::Class => Plain::Read(vec![tree.runes.as_slice().into()]),
        Op::AnyNotNewline => Plain::Read(vec![[0, 9, 11, class::LAST].into()]),
        Op::Any => Plain::Read(vec![[0, class::LAST].into()]),
        Op::BeginLine => Plain::At(BEGIN_LINE),
        Op::EndLine => Plain::At(END_LINE),
        Op::BeginText => Plain::At(BEGIN_TEXT),
        Op::EndText => Plain::At(END_TEXT),
        Op::WordBoundary => Plain::At(BOUNDARY),
        Op::NoWordBoundary => Plain::At(NO_BOUNDARY),
        Op::Capture => Plain::Capture(subs.remove(0)),
        Op::Concat => Plain::Concat(subs),
        Op::Alternate => Plain::Alternate(subs),
        Op::Star | Op::Plus | Op::Quest => {
            return once(tree.op, tree.lazy(), subs.remove(0));
        }
        Op::Repeat => {
            let (min, lazy) = (tree.min as usize, tree.lazy());
            if tree.max == 0 {
                return Rc::new(Plain::Empty);
            }
            let sub = subs.remove(0);
            let mut parts = vec![sub.clone(); min];
            if tree.max < 0 {
                if min == 0 {
                    return once(Op::Star, lazy, sub);
                }
                parts[min - 1] = once(Op::Plus, lazy, sub);
                if min == 1 {
                    return parts.remove(0);
                }
            } else {
                if (min, tree.max) == (1, 1) {
                    return sub;
                }
                let more = tree.max as usize - min;
                if more > 0 {
                    let mut last = once(Op::Quest, lazy, sub.clone());
                    if more > 1 {
                        last = Rc::new(Plain::Quest(last, lazy, Some((sub, more - 1))));
                    }
                    if min == 0 {
                        return last;
                    }
                    parts.push(last);
                }
            }
            Plain::Concat(parts)
        }
    })
}

/// A repetition of one part, unless that changes nothing.
fn once(op: Op, lazy: bool, sub: Rc<Plain>) -> Rc<Plain> {
    match (&*sub, op) {
        (Plain::Empty, _) => sub,
        (Plain::Star(_, same), Op::Star)
        | (Plain::Plus(_, same), Op::Plus)
        | (Plain::Quest(_, same, _), Op::Quest)
            if *same == lazy =>
        {
            sub
        }
        (_, Op::Star) => Rc::new(Plain::Star(sub, lazy)),
        (_, Op::Plus) => Rc::new(Plain::Plus(sub, lazy)),
        _ => Rc::new(Plain::Quest(sub, lazy, None)),
    }
}

/// A part of the program. The steps in out go on with what follows it; true is
/// the second way of one.
struct Part {
    first: usize,
    out: Vec<(usize, bool)>,
    nullable: bool,
}

#[derive(Default)]
struct Compiler(Vec<Step>);

fn compile(tree: &Tree) -> (Vec<Step>, usize) {
    let mut c = Compiler(vec![Step::Fail]);
    let whole = c.part(&simplify(tree));
    c.0.push(Step::Match);
    let end = c.0.len() - 1;
    let Some(whole) = whole else {
        return (c.0, 0);
    };
    c.patch(&whole.out, end);
    (c.0, whole.first)
}

impl Compiler {
    fn patch(&mut self, out: &[(usize, bool)], to: usize) {
        for (at, second) in out {
            match &mut self.0[*at] {
                Step::Both(_, next) if *second => *next = to,
                Step::Both(next, _)
                | Step::Empty(_, next)
                | Step::Next(next)
                | Step::Read(_, next) => *next = to,
                Step::Fail | Step::Match => {}
            }
        }
    }
    fn step(&mut self, step: Step) -> Part {
        let nullable = !matches!(step, Step::Read(..));
        self.0.push(step);
        let first = self.0.len() - 1;
        Part {
            first,
            out: vec![(first, false)],
            nullable,
        }
    }
    fn cat(&mut self, a: Option<Part>, b: Option<Part>) -> Option<Part> {
        let (a, b) = (a?, b?);
        self.patch(&a.out, b.first);
        Some(Part {
            first: a.first,
            out: b.out,
            nullable: a.nullable && b.nullable,
        })
    }
    fn either(&mut self, first: usize, lazy: bool) -> Part {
        let mut part = self.step(if lazy {
            Step::Both(0, first)
        } else {
            Step::Both(first, 0)
        });
        part.out[0].1 = !lazy;
        part
    }
    fn quest(&mut self, part: Option<Part>, lazy: bool) -> Option<Part> {
        let (first, out) = part.map_or((0, Vec::new()), |p| (p.first, p.out));
        let mut all = self.either(first, lazy);
        let own = std::mem::replace(&mut all.out, out);
        all.out.extend(own);
        Some(all)
    }
    fn again(&mut self, part: Option<Part>, lazy: bool) -> Part {
        let (first, out) = part.map_or((0, Vec::new()), |p| (p.first, p.out));
        let all = self.either(first, lazy);
        self.patch(&out, all.first);
        all
    }
    fn plus(&mut self, part: Option<Part>, lazy: bool) -> Option<Part> {
        let (first, nullable) = part.as_ref().map_or((0, false), |p| (p.first, p.nullable));
        let out = self.again(part, lazy).out;
        (first != 0).then_some(Part {
            first,
            out,
            nullable,
        })
    }
    fn star(&mut self, part: Option<Part>, lazy: bool) -> Option<Part> {
        if part.as_ref().is_some_and(|p| p.nullable) {
            let part = self.plus(part, lazy);
            return self.quest(part, lazy);
        }
        Some(self.again(part, lazy))
    }
    fn or(&mut self, a: Option<Part>, b: Option<Part>) -> Option<Part> {
        match (a, b) {
            (Some(mut a), Some(mut b)) => {
                let both = self.step(Step::Both(a.first, b.first));
                a.out.append(&mut b.out);
                Some(Part {
                    first: both.first,
                    out: a.out,
                    nullable: a.nullable || b.nullable,
                })
            }
            (a, b) => a.or(b),
        }
    }
    fn part(&mut self, tree: &Plain) -> Option<Part> {
        match tree {
            Plain::Capture(sub) => {
                let open = Some(self.step(Step::Next(0)));
                let inner = self.part(sub);
                let all = self.cat(open, inner);
                let close = Some(self.step(Step::Next(0)));
                self.cat(all, close)
            }
            Plain::Star(sub, lazy) => {
                let part = self.part(sub);
                self.star(part, *lazy)
            }
            Plain::Plus(sub, lazy) => {
                let part = self.part(sub);
                self.plus(part, *lazy)
            }
            Plain::Quest(last, lazy, more) => {
                let mut all = self.part(last);
                if let Some((sub, times)) = more {
                    for _ in 0..*times {
                        let one = self.part(sub);
                        all = self.cat(one, all);
                        all = self.quest(all, *lazy);
                    }
                    return all;
                }
                self.quest(all, *lazy)
            }
            Plain::Concat(subs) => {
                let mut all = None;
                for (i, sub) in subs.iter().enumerate() {
                    let one = self.part(sub);
                    all = if i == 0 { one } else { self.cat(all, one) };
                }
                all
            }
            Plain::Alternate(subs) => {
                let mut all = None;
                for sub in subs {
                    let one = self.part(sub);
                    all = self.or(all, one);
                }
                all
            }
            Plain::Empty => Some(self.step(Step::Next(0))),
            Plain::Never => None,
            Plain::At(what) => Some(self.step(Step::Empty(*what, 0))),
            Plain::Read(sets) => self.read(sets),
        }
    }
    fn read(&mut self, sets: &[Rc<[u32]>]) -> Option<Part> {
        let mut all = None;
        for (i, set) in sets.iter().enumerate() {
            let one = Some(self.step(Step::Read(set.clone(), 0)));
            all = if i == 0 { one } else { self.cat(all, one) };
        }
        all
    }
}

/// A step that reads the next character for a match from start on.
type Pending = (usize, usize);

struct Finder {
    program: Vec<Step>,
    start: usize,
    /// The list to which a step was added last.
    added: Vec<usize>,
    list: usize,
    visited: usize,
    stack: Vec<usize>,
}

fn is_word(c: Option<char>) -> bool {
    c.is_some_and(|c| c == '_' || c.is_ascii_alphanumeric())
}
fn place(before: Option<char>, after: Option<char>) -> u8 {
    let mut flags = match before {
        None => BEGIN_TEXT | BEGIN_LINE,
        Some('\n') => BEGIN_LINE,
        _ => 0,
    };
    flags |= match after {
        None => END_TEXT | END_LINE,
        Some('\n') => END_LINE,
        _ => 0,
    };
    flags
        | if is_word(before) == is_word(after) {
            NO_BOUNDARY
        } else {
            BOUNDARY
        }
}
fn contains(set: &[u32], c: u32) -> bool {
    let pairs = set.len() / 2;
    let (mut low, mut high) = (0, pairs);
    while low < high {
        let middle = (low + high) / 2;
        if c < set[2 * middle] {
            high = middle;
        } else if c > set[2 * middle + 1] {
            low = middle + 1;
        } else {
            return true;
        }
    }
    false
}

impl Finder {
    /// Finds the first match from a place on.
    fn next(
        &mut self,
        text: &str,
        mut at: usize,
        charge: &mut dyn FnMut(usize) -> R<()>,
    ) -> R<Option<Span>> {
        let mut before = text[..at].chars().next_back();
        let mut rest = text[at..].chars();
        let mut c = rest.next();
        let (mut now, mut after): (Vec<Pending>, Vec<Pending>) = (Vec::new(), Vec::new());
        let mut found: Option<Span> = None;
        self.list += 1;
        loop {
            // The states stay in the order of their starts, the leftmost first.
            if found.is_none() {
                self.add(&mut now, self.start, at, place(before, c));
            } else if now.is_empty() {
                return Ok(found);
            }
            charge(20 + 10 * (self.visited + now.len()))?;
            self.visited = 0;
            let following = rest.next();
            let flags = place(c, following);
            self.list += 1;
            after.clear();
            for (step, start) in &now {
                if found.is_some_and(|m| *start > m.from) {
                    continue;
                }
                match &self.program[*step] {
                    Step::Match => {
                        if found.is_none_or(|m| *start < m.from || at > m.to) {
                            found = Some(Span {
                                from: *start,
                                to: at,
                            });
                        }
                    }
                    Step::Read(set, next) if c.is_some_and(|c| contains(set, c.into())) => {
                        let next = *next;
                        self.add(&mut after, next, *start, flags);
                    }
                    _ => {}
                }
            }
            let Some(read) = c else {
                return Ok(found);
            };
            std::mem::swap(&mut now, &mut after);
            at += read.len_utf8();
            (before, c) = (c, following);
        }
    }

    /// Puts the steps that read a character, and that can come next, into to.
    fn add(&mut self, to: &mut Vec<Pending>, step: usize, start: usize, flags: u8) {
        self.stack.push(step);
        while let Some(at) = self.stack.pop() {
            if self.added[at] == self.list {
                continue;
            }
            self.added[at] = self.list;
            self.visited += 1;
            match &self.program[at] {
                Step::Fail => {}
                Step::Both(first, second) => self.stack.extend([*second, *first]),
                Step::Empty(what, next) => {
                    if what & !flags == 0 {
                        self.stack.push(*next);
                    }
                }
                Step::Next(next) => self.stack.push(*next),
                Step::Match | Step::Read(..) => to.push((at, start)),
            }
        }
    }
}

use super::*;
use regex_syntax::ast::{
    Ast, Flag, Flags, FlagsItemKind, RepetitionKind as Rep, RepetitionRange as Range,
};

use regex_syntax::hir::{
    Class, ClassUnicode, ClassUnicodeRange, HirKind, translate::TranslatorBuilder,
};
use std::collections::VecDeque;

pub(super) struct Pattern {
    expected: B,
    cost: usize,
    compiled: regex::Regex,
}

fn refused() -> Error {
    Error(2,"The simulator reads regular expressions with RE2, which refuses this one or makes it too large.".into())
}

impl Pattern {
    pub(super) fn new(w: &mut Work, text: &str, flags: &str) -> Result<Self> {
        if flags.bytes().any(|f| !matches!(f, b'i' | b'm' | b's')) {
            return Err(Error(
                303,
                "Feature not supported: a regular expression option other than i, m and s".into(),
            ));
        }
        charge(w, 1 << 17)?;
        if text.len() + flags.len() + if flags.is_empty() { 0 } else { 3 } > 1000 {
            return Err(Error(
                2,
                "The simulator reads regular expressions of at most 1000 characters.".into(),
            ));
        }
        let source = adapt(text)?;
        let ast = regex_syntax::ast::parse::ParserBuilder::new()
            .octal(true)
            .nest_limit(1000)
            .build()
            .parse(&source)
            .map_err(|_| refused())?;
        // The program also has one Fail and one Match instruction.
        let mut mode = Mode {
            fold: flags.contains('i'),
            dot: flags.contains('s'),
        };
        let cost = 2 + measure(&program(&ast, 1, &source, &mut mode)?).0;
        if cost > 5000 {
            return Err(refused());
        }
        let compiled = regex::RegexBuilder::new(&source)
            .case_insensitive(flags.contains('i'))
            .multi_line(flags.contains('m'))
            .dot_matches_new_line(flags.contains('s'))
            .nest_limit(1000)
            .octal(true)
            .build()
            .map_err(|_| refused())?;
        Ok(Self {
            expected: B::Regex(text.into(), flags.into()),
            cost,
            compiled,
        })
    }
    pub(super) fn matches(&self, w: &mut Work, v: &B) -> bool {
        match v {
            B::String(s) => {
                w.spend((s.len() + 1).saturating_mul(self.cost + 1)) && self.compiled.is_match(s)
            }
            _ => v == &self.expected,
        }
    }
}

fn flags(f: &Flags) -> Result<()> {
    if f.items.iter().any(|item| {
        matches!(
            item.kind,
            FlagsItemKind::Flag(Flag::Unicode | Flag::CRLF | Flag::IgnoreWhitespace)
        )
    }) {
        return Err(refused());
    }
    Ok(())
}

// A branch retains its ordered prefixes until the enclosing alternation
// has been factored. A capture, assertion or variable-width repetition
// cannot be shared, even when its text is identical across branches.
type Branch = VecDeque<Piece>;
#[derive(PartialEq)]
enum Piece {
    Rune(ClassUnicode),
    Fixed(ClassUnicode, usize),
    Empty,
    Other(usize, bool),
}

fn measure(branch: &Branch) -> (usize, bool) {
    let (mut size, mut nullable) = (0, true);
    for piece in branch {
        let (n, empty) = match piece {
            Piece::Rune(_) => (1, false),
            Piece::Fixed(_, n) => ((*n).max(1), *n == 0),
            Piece::Empty => (1, true),
            Piece::Other(n, empty) => (*n, *empty),
        };
        size += n;
        nullable &= empty;
    }
    (size.clamp(1, 5001), nullable)
}

// A run of single-rune alternatives becomes one character class. Go
// combines these while parsing, then again after factoring the suffixes.
fn append(branches: &mut Vec<Branch>, mut next: Branch) {
    if next.is_empty() {
        next.push_back(Piece::Empty);
    }
    if next.len() == 1
        && let Some(last) = branches.last_mut()
        && last.len() == 1
    {
        match (&mut last[0], &next[0]) {
            (Piece::Rune(a), Piece::Rune(b)) => return a.union(b),
            (Piece::Empty, Piece::Empty) => return,
            _ => {}
        }
    }
    branches.push(next);
}

fn alternate(branches: Vec<Branch>) -> Branch {
    let mut input = branches.into_iter().peekable();
    let mut out = Vec::new();
    while let Some(mut first) = input.next() {
        if matches!(first.front(), Some(Piece::Rune(_) | Piece::Fixed(_, _)))
            && input.peek().is_some_and(|b| b.front() == first.front())
        {
            let mut tails = Vec::new();
            while let Some(branch) = input.next_if(|b| b.front() == first.front()) {
                tails.push(branch);
            }
            // Consume a whole shared prefix at once. Recursion is needed
            // only when a shorter run branches off inside the suffix.
            let mut shared = 1;
            while matches!(first.get(shared), Some(Piece::Rune(_) | Piece::Fixed(_, _)))
                && tails.iter().all(|b| b.get(shared) == first.get(shared))
            {
                shared += 1;
            }
            let mut suffix = vec![first.split_off(shared)];
            for mut tail in tails {
                tail.drain(..shared);
                suffix.push(tail);
            }
            first.extend(alternate(suffix));
        }
        append(&mut out, first);
    }
    if out.len() == 1 {
        return out.remove(0);
    }
    let (mut size, mut nullable) = (out.len() - 1, false);
    for branch in out {
        let (n, empty) = measure(&branch);
        size += n;
        nullable |= empty;
    }
    Branch::from([Piece::Other(size, nullable)])
}

#[derive(Clone, Copy)]
struct Mode {
    fold: bool,
    dot: bool,
}
impl Mode {
    fn apply(&mut self, set: &Flags) -> Result<()> {
        flags(set)?;
        self.fold = set.flag_state(Flag::CaseInsensitive).unwrap_or(self.fold);
        self.dot = set.flag_state(Flag::DotMatchesNewLine).unwrap_or(self.dot);
        Ok(())
    }
    // Translate only an individual rune. Translating the complete pattern
    // first would apply the Rust engine's own alternation simplifications.
    fn rune(self, source: &str, ast: &Ast) -> Result<ClassUnicode> {
        let hir = TranslatorBuilder::new()
            .case_insensitive(self.fold)
            .dot_matches_new_line(self.dot)
            .build()
            .translate(source, ast)
            .map_err(|_| refused())?;
        match hir.kind() {
            HirKind::Literal(lit) => {
                let c = std::str::from_utf8(&lit.0)
                    .ok()
                    .and_then(|s| s.chars().next())
                    .ok_or_else(refused)?;
                Ok(ClassUnicode::new([ClassUnicodeRange::new(c, c)]))
            }
            HirKind::Class(Class::Unicode(c)) => Ok(c.clone()),
            _ => Err(refused()),
        }
    }
}

fn program(ast: &Ast, scale: usize, source: &str, mode: &mut Mode) -> Result<Branch> {
    let piece = match ast {
        Ast::Flags(set) => {
            mode.apply(&set.flags)?;
            return Ok(Branch::new());
        }
        Ast::Empty(_) => Piece::Empty,
        Ast::Assertion(_) => Piece::Other(1, true),
        Ast::Concat(seq) => {
            let mut branch = Branch::new();
            for child in &seq.asts {
                branch.extend(program(child, scale, source, mode)?);
            }
            return Ok(branch);
        }
        Ast::Alternation(seq) => {
            let mut branches = Vec::new();
            for child in &seq.asts {
                append(&mut branches, program(child, scale, source, mode)?);
            }
            return Ok(alternate(branches));
        }
        Ast::Group(g) => {
            let mut nested = *mode;
            if let Some(f) = g.flags()
                && !matches!(*g.ast, Ast::Assertion(_))
            {
                nested.apply(f)?;
            }
            let branch = program(&g.ast, scale, source, &mut nested)?;
            if !g.is_capturing() {
                return Ok(branch);
            }
            let (n, empty) = measure(&branch);
            Piece::Other(n + 2, empty)
        }
        Ast::Repetition(rep) => {
            if matches!(*rep.ast, Ast::Repetition(_)) {
                return Err(refused());
            }
            let (min, max) = match rep.op.kind {
                Rep::ZeroOrOne => (0, Some(1)),
                Rep::ZeroOrMore => (0, None),
                Rep::OneOrMore => (1, None),
                Rep::Range(Range::Exactly(n)) => (n, Some(n)),
                Rep::Range(Range::AtLeast(n)) => (n, None),
                Rep::Range(Range::Bounded(a, b)) => (a, Some(b)),
            };
            let count = max.unwrap_or(min) as usize;
            if count > 1000 || scale * count > 1000 {
                return Err(refused());
            }
            let mut branch = program(&rep.ast, scale * count.max(1), source, mode)?;
            let (n, empty) = measure(&branch);
            if max == Some(min)
                && branch.len() == 1
                && let Some(Piece::Rune(set)) = branch.pop_front()
            {
                return Ok(Branch::from([Piece::Fixed(set, count)]));
            }
            let size = match max {
                Some(bound) => n * count + (bound - min) as usize,
                None => n * count.max(1) + 1 + usize::from(empty && min == 0),
            };
            Piece::Other(size.max(1), empty || min == 0)
        }
        _ => Piece::Rune(mode.rune(source, ast)?),
    };
    Ok(Branch::from([piece]))
}

// Go uses ASCII Perl classes even in a Unicode pattern. Keep Unicode for
// literals and dot, and implement RE2's quoted-literal convention.
fn adapt(text: &str) -> Result<String> {
    let mut out = String::new();
    let mut class = false;
    let mut first = false;
    let mut chars = text.chars().peekable();
    while let Some(c) = chars.next() {
        if c != '\\' {
            // RE2 has no nested set algebra. Inside a bracket expression
            // only POSIX classes introduce another unescaped '['.
            match c {
                '[' if !class => {
                    class = true;
                    first = true;
                    out.push(c);
                    if chars.peek() == Some(&'^') {
                        chars.next();
                        out.push('^');
                    }
                    continue;
                }
                '[' if chars.peek() == Some(&':') => {
                    let rest = chars.clone().collect::<String>();
                    if let Some((name, _)) = rest.split_once(":]") {
                        out.push('[');
                        out.push_str(name);
                        out.push_str(":]");
                        for _ in 0..name.chars().count() + 2 {
                            chars.next();
                        }
                        first = false;
                        continue;
                    }
                    out.push('\\');
                }
                '[' | '&' | '~' if class => out.push('\\'),
                ']' if class && first => out.push('\\'),
                ']' => class = false,
                _ => {}
            }
            first = false;
            out.push(c);
            continue;
        }
        first = false;
        let Some(next) = chars.next() else {
            out.push(c);
            break;
        };
        match next {
            '1'..='7' if !matches!(chars.peek(), Some('0'..='7')) => return Err(refused()),
            'u' | 'U' => return Err(refused()),
            'Q' if !class => {
                let mut literal = String::new();
                while let Some(c) = chars.next() {
                    if c == '\\' && chars.peek() == Some(&'E') {
                        chars.next();
                        break;
                    }
                    literal.push(c);
                }
                out.push_str(&regex::escape(&literal));
            }
            'd' => out.push_str("[0-9]"),
            'D' => out.push_str("[^0-9]"),
            'w' => out.push_str("[0-9a-zA-Z_]"),
            'W' => out.push_str("[^0-9a-zA-Z_]"),
            's' => out.push_str(r"[\t\n\f\r ]"),
            'S' => out.push_str(r"[^\t\n\f\r ]"),
            'b' | 'B' if !class => out.push_str(if next == 'b' {
                r"(?-u:\b)"
            } else {
                r"(?-u:\B)"
            }),
            _ => {
                out.push(c);
                out.push(next);
            }
        }
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn re2_factors_only_adjacent_compatible_prefixes() {
        for (text, flags, instructions) in [
            ("(?:ab|ac){1000}", "", 2002),
            ("(?:ab|Ac){1000}", "i", 2002),
            ("(?:ab|Ac)", "", 7),
            ("(?:abc|abd|aef|bcx|bcy)", "", 12),
            ("(?:ab|xy|ac)", "", 10),
            ("(?:[a-c]x|[abc]y)", "", 4),
            ("(?:a{3}b|a{3}c)", "", 6),
            ("(?:a+b|a+c)", "", 9),
            ("(?:a|ab)", "", 6),
            ("(?:abc|abc)", "", 6),
            ("(?:猫🐈|猫犬)", "", 4),
            ("(?:ab|ac)(d)", "", 7),
        ] {
            let pattern = Pattern::new(&mut Work::default(), text, flags).unwrap();
            assert_eq!(pattern.cost, instructions, "{text} flags={flags}");
        }
    }

    #[test]
    fn factored_program_still_enforces_the_instruction_limit() {
        let mut w = Work::default();
        let pattern = Pattern::new(&mut w, "(?:abcd|abce){1000}x{998}", "").unwrap();
        assert_eq!(pattern.cost, 5000);
        assert!(matches!(
            Pattern::new(&mut w, "(?:abcd|abce){1000}x{999}", ""),
            Err(Error(2, _))
        ));
    }
}

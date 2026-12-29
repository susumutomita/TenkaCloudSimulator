//! Go uses ASCII Perl character classes even on Unicode input. Translate
//! those classes without changing the UTF-8 semantics of dot and literals.
use alloc::string::String;
/// Keep the compiler in the adapter while retaining Go syntax decisions here.
pub trait Pattern: Sized {
    fn escape(literal: &str) -> String;
    fn compile(translated: &str) -> Option<Self>;
    fn is_match(&self, text: &str) -> bool;
}

fn repetition(s: &str) -> Option<usize> {
    let (range, _) = s.split_once('}')?;
    let (low, high) = range.split_once(',').unwrap_or((range, ""));
    if low.is_empty()
        || [low, high]
            .iter()
            .any(|n| n.len() > 1 && n.starts_with('0'))
        || !low.bytes().chain(high.bytes()).all(|b| b.is_ascii_digit())
    {
        return None;
    }
    Some(
        [low, high]
            .into_iter()
            .filter(|s| !s.is_empty())
            .map(|s| s.parse().unwrap_or(usize::MAX))
            .max()
            .unwrap_or(0),
    )
}

pub fn compile<P: Pattern>(source: &str) -> Option<P> {
    let mut out = String::from("^(?:");
    let mut class = false;
    let mut chars = source.chars();
    while let Some(c) = chars.next() {
        if c == '\\' {
            let e = chars.next()?;
            match e {
                'd' => out.push_str("[0-9]"),
                'D' => out.push_str("[^0-9]"),
                's' => out.push_str(r"[\t\n\f\r ]"),
                'S' => out.push_str(r"[^\t\n\f\r ]"),
                'w' => out.push_str("[a-zA-Z0-9_]"),
                'W' => out.push_str("[^a-zA-Z0-9_]"),
                'b' | 'B' if !class => {
                    out.push_str("(?-u:\\");
                    out.push(e);
                    out.push(')')
                }
                'Q' if !class => {
                    let (literal, tail) = chars.as_str().split_once(r"\E")?;
                    out.push_str(&P::escape(literal));
                    chars = tail.chars();
                }
                '1'..='7' if !matches!(chars.clone().next(), Some('0'..='7')) => return None,
                'u' | 'U' => return None,
                'x' | 'p' | 'P' if chars.as_str().starts_with('{') => {
                    let (spec, tail) = chars.as_str().split_once('}')?;
                    out.push('\\');
                    out.push(e);
                    out.push_str(spec);
                    out.push('}');
                    chars = tail.chars();
                }
                _ => {
                    out.push('\\');
                    out.push(e)
                }
            }
        } else {
            match c {
                '[' if !class => class = true,
                '[' if chars.as_str().starts_with(':') && chars.as_str().contains(":]") => {
                    let (name, tail) = chars.as_str().split_once(":]")?;
                    out.push('[');
                    out.push_str(name);
                    out.push_str(":]");
                    chars = tail.chars();
                    continue;
                }
                '[' => out.push('\\'),
                '&' | '~' if class => out.push('\\'),
                ']' => class = false,
                '{' if !class => match repetition(chars.as_str()) {
                    Some(n) if n > 1000 => return None,
                    None => out.push('\\'),
                    _ => (),
                },
                '*' | '+' | '?' if !class && !out.ends_with('(') => {
                    out.push(c);
                    if chars.as_str().starts_with('?') {
                        chars.next();
                        out.push('?');
                    }
                    if matches!(chars.clone().next(), Some('*' | '+' | '?')) {
                        return None;
                    }
                    continue;
                }
                '(' if !class
                    && chars.as_str().starts_with('?')
                    && chars.as_str()[1..]
                        .split([':', ')'])
                        .next()?
                        .chars()
                        .any(|c| matches!(c, 'x' | 'u' | 'R'))
                    && !chars.as_str().starts_with("?P<")
                    && !chars.as_str().starts_with("?<") =>
                {
                    return None;
                }
                _ => (),
            }
            out.push(c);
        }
    }
    out.push_str(")$");
    P::compile(&out)
}

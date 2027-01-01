//! Refuses a document that would change when a program reads it, writes it and
//! reads it again. Service providers sign what they wrote, and a part that is
//! not stable could be read in another way than it was signed.
use super::{
    declares,
    tokens::{Attribute, Name, Stop, Strictness, Token, Tokens},
};
use std::collections::BTreeMap;

/// Elements in elements. A SAML message has about ten.
const DEEPEST: usize = 64;
/// Namespace declarations in scope at one element.
const MOST_NAMESPACES: usize = 64;

/// Checks all of a document, also what comes after its root. It is not a check
/// that the document is correct.
pub fn stable(document: &[u8]) -> bool {
    let mut tokens = Tokens::new(document, Strictness::Lenient);
    let mut declared = Vec::new();
    loop {
        let token = match tokens.next() {
            Ok(token) => token,
            Err(stop) => return stop == Stop::End,
        };
        let same = match &token {
            Token::Start(name, attributes) => {
                declared.push(attributes.iter().filter(|a| declares(&a.name)).count());
                declared.len() <= DEEPEST
                    && declared.iter().sum::<usize>() <= MOST_NAMESPACES
                    && start(name, attributes)
            }
            Token::End(_) => {
                declared.pop();
                true
            }
            // An empty CDATA section leaves nothing behind.
            Token::Text(text) => !text.is_empty(),
            Token::Directive(content) => directive(content),
            Token::Comment | Token::Instruction(_) => true,
        };
        if !same {
            return false;
        }
    }
}

/// Only a declaration with all brackets, quotes and comments closed can be
/// written again.
fn directive(content: &[u8]) -> bool {
    let (mut depth, mut quote, mut comment) = (0, None, false);
    for (at, &byte) in content.iter().enumerate() {
        if comment {
            comment = !content[..=at].ends_with(b"-->");
        } else if let Some(open) = quote {
            quote = (byte != open).then_some(open);
        } else {
            match byte {
                b'"' | b'\'' => quote = Some(byte),
                b'<' if content[at..].len() > 4 && content[at..].starts_with(b"<!--") => {
                    comment = true;
                }
                b'<' => depth += 1,
                b'>' if depth == 0 => return false,
                b'>' => depth -= 1,
                _ => {}
            }
        }
    }
    let written = [b"<!", content, b">"].concat();
    let mut again = Tokens::new(&written, Strictness::Strict);
    depth == 0
        && quote.is_none()
        && !comment
        && again.next() == Ok(Token::Directive(content.to_vec()))
        && again.position() == written.len()
}

/// A writer that knows no prefixes takes them for namespaces and declares new
/// ones. Undoing this must give the element as it was.
fn start(name: &Name, attributes: &[Attribute]) -> bool {
    let declaration = |space: &str, local: &str, value: &str| Attribute {
        name: Name::new(space, local),
        value: value.into(),
    };
    let mut again = name.clone();
    let mut written = Vec::new();
    if !name.space.is_empty() {
        again.space.clear();
        written.push(declaration("", "xmlns", &name.space));
    }
    let mut prefixes = Prefixes::default();
    for attribute in attributes {
        let mut attribute = attribute.clone();
        if !attribute.name.space.is_empty() {
            let (prefix, new) = prefixes.of(&attribute.name.space);
            if new {
                written.push(declaration("xmlns", &prefix, &attribute.name.space));
            }
            attribute.name.space = prefix;
        }
        written.push(attribute);
    }

    if written.len() > attributes.len() {
        let default = Name::new("", "xmlns");
        if !name.space.is_empty() && written[0].name == default {
            again.space = written.remove(0).value;
        }
        while written.len() > attributes.len() && written.len() > 1 {
            let declared = written.windows(2).position(|pair| {
                pair[0].name.space == "xmlns" && pair[0].name.local == pair[1].name.space
            });
            let Some(at) = declared else { break };
            let declaration = written.remove(at);
            for attribute in &mut written {
                if attribute.name.space == declaration.name.local {
                    attribute.name.space.clone_from(&declaration.value);
                }
            }
        }
    }
    again == *name && written == attributes
}

/// The prefixes that a writer chooses for the namespaces of one element.
#[derive(Default)]
struct Prefixes {
    chosen: BTreeMap<String, String>,
    counter: usize,
}

impl Prefixes {
    /// Gives the prefix, and whether it is a new one.
    fn of(&mut self, space: &str) -> (String, bool) {
        if let Some(prefix) = self.chosen.get(space) {
            return (prefix.clone(), false);
        }
        // A name that starts like this is reserved.
        let reserved = space
            .get(..3)
            .is_some_and(|s| s.eq_ignore_ascii_case("xml"));
        let base = format!("{}{space}", if reserved { "_" } else { "" });
        let mut prefix = base.clone();
        while self.chosen.values().any(|taken| *taken == prefix) {
            self.counter += 1;
            prefix = format!("{base}_{}", self.counter);
        }
        self.chosen.insert(space.into(), prefix.clone());
        (prefix, true)
    }
}

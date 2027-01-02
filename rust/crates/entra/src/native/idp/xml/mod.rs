//! Reads the XML of a request. It refuses everything that two readers could
//! understand in two ways, so that the checked and the used document are one.
mod names;
mod stable;
mod tokens;

pub use stable::stable;
use std::collections::BTreeMap;
pub use tokens::{Attribute, Name, Stop, Token};
use tokens::{Strictness, Tokens};

const XML: &str = "http://www.w3.org/XML/1998/namespace";

/// A namespace declaration is an attribute in the space `xmlns`, or is that
/// attribute.
pub fn declares(name: &Name) -> bool {
    name.space == "xmlns" || name.space.is_empty() && name.local == "xmlns"
}

struct Open {
    /// As written.
    name: Name,
    declared: BTreeMap<String, String>,
}

/// Reads a strictly correct document and puts namespaces in the place of
/// prefixes. A prefix without a declaration stays.
pub struct Reader<'a> {
    tokens: Tokens<'a>,
    open: Vec<Open>,
}

impl<'a> Reader<'a> {
    pub fn new(document: &'a [u8]) -> Self {
        Self {
            tokens: Tokens::new(document, Strictness::Strict),
            open: Vec::new(),
        }
    }

    /// How much of the document is read.
    pub fn position(&self) -> usize {
        self.tokens.position()
    }

    pub fn next(&mut self) -> Result<Token, Stop> {
        let token = match self.tokens.next() {
            Err(Stop::End) if !self.open.is_empty() => return Err(Stop::Invalid),
            token => token?,
        };
        Ok(match token {
            Token::Start(name, mut attributes) => {
                let declared = attributes
                    .iter()
                    .filter(|a| declares(&a.name))
                    .map(|a| {
                        let default = a.name.space.is_empty();
                        let prefix = if default { "" } else { &a.name.local };
                        (prefix.to_string(), a.value.clone())
                    })
                    .collect();
                self.open.push(Open {
                    name: name.clone(),
                    declared,
                });
                for attribute in &mut attributes {
                    if !attribute.name.space.is_empty() {
                        self.resolve(&mut attribute.name);
                    }
                }
                let mut name = name;
                self.resolve(&mut name);
                Token::Start(name, attributes)
            }
            Token::End(name) => {
                let open = self.open.pop().ok_or(Stop::Invalid)?;
                if open.name != name {
                    return Err(Stop::Invalid);
                }
                Token::End(name)
            }
            token => token,
        })
    }

    fn resolve(&self, name: &mut Name) {
        if declares(name) {
            return;
        }
        if name.space == "xml" {
            name.space = XML.into();
        }
        let mut scopes = self.open.iter().rev();
        if let Some(uri) = scopes.find_map(|open| open.declared.get(&name.space)) {
            name.space.clone_from(uri);
        }
    }

    /// Skips the rest of an element whose start was the last token.
    pub fn skip(&mut self) -> Result<(), Stop> {
        let outside = self.open.len() - 1;
        while self.open.len() > outside {
            self.next()?;
        }
        Ok(())
    }

    /// Reads the rest of an element whose start was the last token. Only its
    /// own text counts, not that of its members.
    pub fn text(&mut self) -> Result<String, Stop> {
        let inside = self.open.len();
        let mut text = String::new();
        while self.open.len() >= inside {
            match self.next()? {
                Token::Text(part) if self.open.len() == inside => text += &part,
                _ => {}
            }
        }
        Ok(text)
    }
}

#[cfg(test)]
mod tests;

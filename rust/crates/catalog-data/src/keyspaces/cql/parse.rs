//! Reads the statements that the simulator has. Every other one is refused
//! here, by name where its form is known.
use super::{
    lexer::{Lexeme, Lexer},
    statement::{Direction, Kind, Operator, Relation, Selected, Set, Statement, Term, Verb},
    wire::{Refusal, quoted, short},
};
mod schema;

/// Collections inside a constant.
const MAX_NESTS: usize = 32;
const WHOLE: &str = "The simulator writes a collection or a user-defined type as a whole only.";

type Parsed<T> = Result<T, Refusal>;

/// Read one statement of at most this number of terms, and tell how many are
/// left.
pub fn statement(text: &[u8], terms: usize) -> Parsed<(Statement, usize)> {
    let text = std::str::from_utf8(text)
        .map_err(|_| Refusal::syntax("The statement is not valid UTF-8."))?;
    let mut parser = Parser {
        lexer: Lexer::new(text, terms)?,
        nests: 0,
        markers: 0,
    };
    let mut statement = if parser.accept(&["BEGIN"])? {
        parser.batch()?
    } else if parser.is(&["CREATE", "ALTER", "DROP"]) {
        parser.schema()?
    } else {
        parser.simple()?
    };
    parser.accept(&[";"])?;
    if parser.lexer.at.kind != Lexeme::End {
        return Err(parser.unexpected());
    }
    statement.markers = parser.markers;
    Ok((statement, parser.lexer.left))
}

struct Parser<'t> {
    lexer: Lexer<'t>,
    nests: usize,
    markers: usize,
}
impl Parser<'_> {
    fn unexpected(&self) -> Refusal {
        let token = &self.lexer.at;
        Refusal::syntax(if token.kind == Lexeme::End {
            "The statement ends too early.".into()
        } else {
            format!(
                "Unexpected {}; the simulator does not know this form of the statement.",
                quoted(&token.text)
            )
        })
    }
    fn sign(&self, sign: u8) -> bool {
        self.lexer.at.kind == Lexeme::Sign(sign)
    }
    /// Whether the next word is one of these.
    fn is(&self, words: &[&str]) -> bool {
        self.lexer.at.kind == Lexeme::Word
            && words
                .iter()
                .any(|word| word.eq_ignore_ascii_case(&self.lexer.at.text))
    }
    /// Skip these words or signs when all of them come next.
    fn accept(&mut self, words: &[&str]) -> Parsed<bool> {
        let before = self.lexer.clone();
        for word in words {
            let token = &self.lexer.at;
            let other = matches!(
                token.kind,
                Lexeme::Word | Lexeme::Text | Lexeme::Name | Lexeme::End
            ) || token.text != *word;
            if !self.is(&[word]) && other {
                self.lexer = before;
                return Ok(false);
            }
            self.lexer.advance()?;
        }
        Ok(true)
    }
    fn need(&mut self, words: &[&str]) -> Parsed<()> {
        if self.accept(words)? {
            Ok(())
        } else {
            Err(self.unexpected())
        }
    }
    /// An identifier. Only a quoted one keeps its capital letters.
    fn name(&mut self) -> Parsed<String> {
        let token = &self.lexer.at;
        let name = match token.kind {
            Lexeme::Word => token.text.to_ascii_lowercase(),
            Lexeme::Name => token.text.clone().into_owned(),
            _ => return Err(self.unexpected()),
        };
        self.lexer.advance()?;
        Ok(name)
    }
    /// A table, after its keyspace if the statement names one.
    fn target(&mut self, statement: &mut Statement) -> Parsed<()> {
        statement.table = self.name()?;
        if self.accept(&["."])? {
            statement.keyspace = std::mem::replace(&mut statement.table, self.name()?);
        }
        Ok(())
    }
    fn each<T>(&mut self, mut item: impl FnMut(&mut Self) -> Parsed<T>) -> Parsed<Vec<T>> {
        let mut items = vec![item(self)?];
        while self.accept(&[","])? {
            items.push(item(self)?);
        }
        Ok(items)
    }

    fn term(&mut self) -> Parsed<Term> {
        self.nests += 1;
        if self.nests > MAX_NESTS {
            return Err(Refusal::invalid(format!(
                "The simulator reads at most {MAX_NESTS} collections inside each other."
            )));
        }
        let term = self.inner_term();
        self.nests -= 1;
        term
    }
    fn inner_term(&mut self) -> Parsed<Term> {
        let token = self.lexer.at.clone();
        let mut term = Term {
            kind: Kind::Word,
            text: token.text.into_owned(),
            items: Vec::new(),
            marker: 0,
        };
        term.kind = match token.kind {
            Lexeme::Text => Kind::Text,
            Lexeme::Integer => Kind::Integer,
            Lexeme::Number => Kind::Number,
            Lexeme::Uuid => Kind::Uuid,
            Lexeme::Blob => Kind::Blob,
            Lexeme::Word => Kind::Word,
            Lexeme::Sign(b'?' | b':') => Kind::Marker,
            Lexeme::Sign(b'[') => Kind::List,
            Lexeme::Sign(b'(') => Kind::Tuple,
            Lexeme::Sign(b'{') => Kind::Set,
            _ => return Err(self.unexpected()),
        };
        self.lexer.advance()?;
        match term.kind {
            Kind::Word if self.accept(&["("])? => {
                term.kind = Kind::Call;
                if !self.accept(&[")"])? {
                    term.items = self.each(Self::term)?;
                    self.need(&[")"])?;
                }
            }
            Kind::Marker => {
                term.text = if token.kind == Lexeme::Sign(b':') {
                    self.name()?
                } else {
                    String::new()
                };
                term.marker = self.markers;
                self.markers += 1;
            }
            Kind::List if !self.accept(&["]"])? => {
                term.items = self.each(Self::term)?;
                self.need(&["]"])?;
            }
            Kind::Tuple if !self.accept(&[")"])? => {
                term.items = self.each(Self::term)?;
                self.need(&[")"])?;
            }
            Kind::Set if !self.accept(&["}"])? => self.braces(&mut term)?,
            _ => {}
        }
        Ok(term)
    }
    /// What is between braces: a set, or a map if a colon follows the first term.
    fn braces(&mut self, term: &mut Term) -> Parsed<()> {
        term.items.push(self.key()?);
        if self.accept(&[":"])? {
            term.kind = Kind::Pairs;
            term.items.push(self.term()?);
            while self.accept(&[","])? {
                term.items.push(self.key()?);
                self.need(&[":"])?;
                term.items.push(self.term()?);
            }
        } else if self.accept(&[","])? {
            term.items.extend(self.each(Self::term)?);
        }
        self.need(&["}"])
    }
    /// The key of a map, or the name of a field.
    fn key(&mut self) -> Parsed<Term> {
        if self.lexer.at.kind != Lexeme::Name {
            return self.term();
        }
        let text = self.lexer.at.text.clone().into_owned();
        self.lexer.advance()?;
        Ok(Term {
            kind: Kind::Name,
            text,
            items: Vec::new(),
            marker: 0,
        })
    }

    /// Relations of a column and a term, joined by AND.
    fn relations(&mut self) -> Parsed<Vec<Relation>> {
        let mut relations = Vec::new();
        loop {
            if self.sign(b'(') || self.is(&["token"]) {
                return Err(Refusal::invalid(
                    "The simulator does not compare several columns or tokens.",
                ));
            }
            let column = self.name()?;
            let token = &self.lexer.at;
            let operator = (token.kind != Lexeme::Text)
                .then(|| Operator::parse(&token.text))
                .flatten();
            let Some(operator) = operator else {
                let known = self.is(&["IN", "CONTAINS", "LIKE", "IS"]);
                return Err(if known || self.sign(b'[') || self.sign(b'.') {
                    Refusal::invalid(format!(
                        "The simulator compares a column with = != < <= > and >= only, not with {}.",
                        upper(&token.text)
                    ))
                } else {
                    self.unexpected()
                });
            };
            self.lexer.advance()?;
            relations.push(Relation {
                column,
                operator,
                term: self.term()?,
            });
            if !self.accept(&["AND"])? {
                return Ok(relations);
            }
        }
    }

    fn using(&mut self, statement: &mut Statement) -> Parsed<()> {
        let mut more = self.accept(&["USING"])?;
        while more {
            if self.is(&["TIMESTAMP"]) {
                return Err(client_time());
            }
            self.need(&["TTL"])?;
            statement.ttl = Some(self.term()?);
            more = self.accept(&["AND"])?;
        }
        Ok(())
    }

    fn batch(&mut self) -> Parsed<Statement> {
        let mut batch = Statement::new(Verb::Batch);
        batch.unlogged = self.accept(&["UNLOGGED"])?;
        if self.is(&["COUNTER"]) {
            return Err(counters());
        }
        self.need(&["BATCH"])?;
        if self.is(&["USING"]) {
            return Err(client_time());
        }
        while !self.accept(&["APPLY", "BATCH"])? {
            if !self.is(&["INSERT", "UPDATE", "DELETE"]) {
                return Err(self.unexpected());
            }
            batch.parts.push(self.simple()?);
            self.accept(&[";"])?;
        }
        Ok(batch)
    }

    fn simple(&mut self) -> Parsed<Statement> {
        if self.accept(&["USE"])? {
            let mut statement = Statement::new(Verb::Use);
            statement.keyspace = self.name()?;
            Ok(statement)
        } else if self.accept(&["SELECT"])? {
            self.select()
        } else if self.accept(&["INSERT"])? {
            self.insert()
        } else if self.accept(&["UPDATE"])? {
            self.update()
        } else if self.accept(&["DELETE"])? {
            self.delete()
        } else if self.is(&["TRUNCATE", "GRANT", "REVOKE", "LIST"]) {
            Err(Refusal::invalid(format!(
                "Amazon Keyspaces does not support {}.",
                self.lexer.at.text.to_ascii_uppercase()
            )))
        } else {
            Err(self.unexpected())
        }
    }

    fn insert(&mut self) -> Parsed<Statement> {
        let mut insert = Statement::new(Verb::Insert);
        self.need(&["INTO"])?;
        self.target(&mut insert)?;
        if self.is(&["JSON"]) {
            return Err(Refusal::invalid(
                "The simulator does not read rows as JSON.",
            ));
        }
        self.need(&["("])?;
        let columns = self.each(Self::name)?;
        self.need(&[")", "VALUES", "("])?;
        let values = self.each(Self::term)?;
        if columns.len() != values.len() {
            return Err(Refusal::invalid(format!(
                "The statement names {} columns and {} values.",
                columns.len(),
                values.len()
            )));
        }
        self.need(&[")"])?;
        insert.sets = columns
            .into_iter()
            .zip(values)
            .map(|(column, term)| Set {
                column,
                term: Some(term),
            })
            .collect();
        insert.if_absent = self.accept(&["IF", "NOT", "EXISTS"])?;
        self.using(&mut insert)?;
        Ok(insert)
    }

    fn update(&mut self) -> Parsed<Statement> {
        let mut update = Statement::new(Verb::Update);
        self.target(&mut update)?;
        self.using(&mut update)?;
        self.need(&["SET"])?;
        update.sets = self.each(|parser| {
            let column = parser.name()?;
            if b"[.+-".iter().any(|sign| parser.sign(*sign)) {
                return Err(Refusal::invalid(WHOLE));
            }
            parser.need(&["="])?;
            let term = Some(parser.term()?);
            if parser.sign(b'+') || parser.sign(b'-') || parser.lexer.at.kind == Lexeme::Integer {
                return Err(Refusal::invalid(
                    "The simulator neither writes counters nor changes elements of a collection; write the whole value.",
                ));
            }
            Ok(Set { column, term })
        })?;
        self.changed(&mut update)?;
        Ok(update)
    }

    fn delete(&mut self) -> Parsed<Statement> {
        let mut delete = Statement::new(Verb::Delete);
        if !self.is(&["FROM"]) {
            delete.sets = self.each(|parser| {
                let column = parser.name()?;
                if parser.sign(b'[') || parser.sign(b'.') {
                    return Err(Refusal::invalid(WHOLE));
                }
                Ok(Set { column, term: None })
            })?;
        }
        self.need(&["FROM"])?;
        self.target(&mut delete)?;
        self.using(&mut delete)?;
        if delete.ttl.is_some() {
            return Err(Refusal::invalid("DELETE has no TTL."));
        }
        self.changed(&mut delete)?;
        Ok(delete)
    }

    /// The end that UPDATE and DELETE share.
    fn changed(&mut self, statement: &mut Statement) -> Parsed<()> {
        self.need(&["WHERE"])?;
        statement.restrictions = self.relations()?;
        statement.if_exists = self.accept(&["IF", "EXISTS"])?;
        if !statement.if_exists && self.accept(&["IF"])? {
            statement.conditions = self.relations()?;
        }
        Ok(())
    }

    fn select(&mut self) -> Parsed<Statement> {
        let mut select = Statement::new(Verb::Select);
        if self.is(&["JSON", "DISTINCT"]) {
            return Err(Refusal::invalid(format!(
                "The simulator does not support SELECT {}.",
                self.lexer.at.text.to_ascii_uppercase()
            )));
        }
        if !self.accept(&["*"])? {
            let mut count = false;
            select.selected = self.each(|parser| parser.selected(&mut count))?;
            select.count = count;
            if count && select.selected.len() > 1 {
                return Err(Refusal::invalid(
                    "The simulator does not select COUNT(*) together with columns.",
                ));
            }
        }
        self.need(&["FROM"])?;
        self.target(&mut select)?;
        if self.accept(&["WHERE"])? {
            select.restrictions = self.relations()?;
        }
        if self.is(&["GROUP", "PER"]) {
            return Err(Refusal::invalid(
                "The simulator does not support GROUP BY and PER PARTITION LIMIT.",
            ));
        }
        if self.accept(&["ORDER", "BY"])? {
            select.order = self.each(Self::direction)?;
        }
        if self.accept(&["LIMIT"])? {
            select.limit = Some(self.term()?);
        }
        if self.accept(&["ALLOW", "FILTERING"])? {
            return Err(Refusal::invalid(
                "The simulator does not support ALLOW FILTERING: name the partition key, and clustering columns in their order.",
            ));
        }
        Ok(select)
    }
    fn selected(&mut self, count: &mut bool) -> Parsed<Selected> {
        let named = self.lexer.at.text.clone();
        let mut selected = Selected {
            column: self.name()?,
            ..Selected::default()
        };
        if self.accept(&["("])? {
            if named.eq_ignore_ascii_case("count")
                && (self.accept(&["*"])? || self.accept(&["1"])?)
            {
                *count = true;
            } else if named.eq_ignore_ascii_case("ttl") {
                selected.column = self.name()?;
                selected.ttl = true;
            } else {
                return Err(Refusal::invalid(format!(
                    "The simulator has no function {} in SELECT; it has COUNT(*) and TTL(column).",
                    quoted(&named)
                )));
            }
            self.need(&[")"])?;
        }
        if self.accept(&["AS"])? {
            selected.alias = Some(self.name()?);
        }
        Ok(selected)
    }
    fn direction(&mut self) -> Parsed<Direction> {
        let column = self.name()?;
        let descending = if self.accept(&["ASC"])? {
            Some(false)
        } else if self.accept(&["DESC"])? {
            Some(true)
        } else {
            None
        };
        Ok(Direction { column, descending })
    }
}

/// Uppercase letter by letter.
fn upper(text: &str) -> String {
    text.chars()
        .map(|c| {
            let mut all = c.to_uppercase();
            all.next().filter(|_| all.next().is_none()).unwrap_or(c)
        })
        .collect()
}
fn client_time() -> Refusal {
    Refusal::invalid("The simulator does not write with a client-side timestamp.")
}
fn counters() -> Refusal {
    Refusal::invalid("The simulator does not write counters.")
}

//! The statements that the control plane runs.
use super::{Lexeme, Parsed, Parser, Refusal, quoted, short, upper};
use crate::keyspaces::{
    cql::statement::{Act, Defined, Direction, Kind, Statement, Thing, Verb},
    names::lower,
};

const ONE_KEY: &str = "A table has one primary key.";

impl Parser<'_> {
    pub(super) fn schema(&mut self) -> Parsed<Statement> {
        let first = self.lexer.at.text.to_ascii_uppercase();
        let act = match first.as_str() {
            "CREATE" => Act::Create,
            "ALTER" => Act::Alter,
            _ => Act::Drop,
        };
        self.lexer.advance()?;
        let verb = format!("{first} {}", upper(&self.lexer.at.text));
        let thing = if self.accept(&["KEYSPACE"])? {
            Thing::Keyspace
        } else if self.accept(&["TABLE"])? {
            Thing::Table
        } else if self.accept(&["TYPE"])? {
            Thing::Type
        } else {
            return Err(Refusal::invalid(format!(
                "The simulator does not support {}.",
                short(&verb, 100)
            )));
        };
        let mut statement = Statement::new(Verb::Schema(act, thing));
        match act {
            Act::Create => statement.if_absent = self.accept(&["IF", "NOT", "EXISTS"])?,
            Act::Drop => statement.if_exists = self.accept(&["IF", "EXISTS"])?,
            Act::Alter => {}
        }
        if thing == Thing::Keyspace {
            statement.keyspace = self.name()?;
        } else {
            self.target(&mut statement)?;
        }
        if thing == Thing::Type && statement.table != lower(&statement.table) {
            // The API stores the names of types in lower case, so this one
            // would become another name.
            return Err(Refusal::invalid(format!(
                "The simulator has no names of types in double quotes; {} has capital letters.",
                quoted(&statement.table)
            )));
        }
        match (act, thing) {
            (Act::Drop, _) => {}
            (Act::Create, Thing::Keyspace) => {
                self.need(&["WITH"])?;
                self.replication()?;
            }
            (Act::Create, Thing::Type) => {
                self.need(&["("])?;
                statement.defined = self.each(Self::defined)?;
                self.need(&[")"])?;
            }
            (Act::Create, Thing::Table) => {
                self.need(&["("])?;
                self.each(|parser| parser.definition(&mut statement))?;
                self.need(&[")"])?;
                if statement.partition.is_empty() {
                    return Err(Refusal::invalid("The table has no PRIMARY KEY."));
                }
                if self.accept(&["WITH"])? {
                    self.options(&mut statement, true)?;
                }
            }
            (Act::Alter, Thing::Table) => self.alter(&mut statement)?,
            (Act::Alter, _) => {
                return Err(Refusal::invalid(format!(
                    "The simulator does not support {verb}; use the API of Amazon Keyspaces."
                )));
            }
        }
        Ok(statement)
    }

    fn alter(&mut self, statement: &mut Statement) -> Parsed<()> {
        if self.accept(&["WITH"])? {
            return self.options(statement, false);
        }
        if self.is(&["DROP", "RENAME", "ALTER"]) {
            return Err(Refusal::invalid(
                "Amazon Keyspaces adds columns to a table only.",
            ));
        }
        self.need(&["ADD"])?;
        let listed = self.accept(&["("])?;
        statement.defined = self.each(Self::defined)?;
        if listed {
            self.need(&[")"])?;
        }
        Ok(())
    }

    fn defined(&mut self) -> Parsed<Defined> {
        Ok(Defined {
            name: self.name()?,
            kind: self.data_type()?,
        })
    }

    /// The words of a data type, as the API writes them.
    fn data_type(&mut self) -> Parsed<String> {
        let mut text = String::new();
        let mut depth = 0_i64;
        loop {
            match self.lexer.at.kind {
                Lexeme::Sign(b'<') => depth += 1,
                Lexeme::Sign(b'>') => depth -= 1,
                Lexeme::Word => {}
                Lexeme::Sign(b',') if depth > 0 => {}
                _ => return Err(self.unexpected()),
            }
            text.push_str(&self.lexer.at.text);
            self.lexer.advance()?;
            if depth == 0 && !self.sign(b'<') {
                return Ok(text.replace(',', ", ").to_ascii_lowercase());
            }
        }
    }

    fn replication(&mut self) -> Parsed<()> {
        let mut replicated = false;
        loop {
            if self.accept(&["DURABLE_WRITES"])? {
                self.need(&["="])?;
                if !self.accept(&["true"])? {
                    return Err(Refusal::invalid(
                        "Amazon Keyspaces has durable writes only.",
                    ));
                }
            } else {
                self.need(&["REPLICATION", "="])?;
                let term = self.term()?;
                let single = term.kind == Kind::Pairs
                    && matches!(term.items.as_slice(), [class, name]
                        if class.text == "class" && name.text == "SingleRegionStrategy");
                if !single {
                    return Err(Refusal::invalid(
                        "The simulator has REPLICATION = {'class': 'SingleRegionStrategy'} only.",
                    ));
                }
                replicated = true;
            }
            if !self.accept(&["AND"])? {
                break;
            }
        }
        if !replicated {
            return Err(Refusal::invalid("CREATE KEYSPACE needs REPLICATION."));
        }
        Ok(())
    }

    /// A column of a new table, or its primary key.
    fn definition(&mut self, table: &mut Statement) -> Parsed<()> {
        if self.accept(&["PRIMARY", "KEY"])? {
            if !table.partition.is_empty() {
                return Err(Refusal::invalid(ONE_KEY));
            }
            self.need(&["("])?;
            if self.accept(&["("])? {
                table.partition = self.each(Self::name)?;
                self.need(&[")"])?;
            } else {
                table.partition = vec![self.name()?];
            }
            if self.accept(&[","])? {
                let ascending = |column| Direction {
                    column,
                    descending: Some(false),
                };
                let columns = self.each(Self::name)?;
                table.clustering.extend(columns.into_iter().map(ascending));
            }
            return self.need(&[")"]);
        }
        let column = self.defined()?;
        if self.accept(&["STATIC"])? {
            table.statics.push(column.name.clone());
        }
        if self.accept(&["PRIMARY", "KEY"])? {
            if !table.partition.is_empty() {
                return Err(Refusal::invalid(ONE_KEY));
            }
            table.partition = vec![column.name.clone()];
        }
        table.defined.push(column);
        Ok(())
    }

    fn options(&mut self, table: &mut Statement, new: bool) -> Parsed<()> {
        loop {
            if new && self.accept(&["CLUSTERING", "ORDER", "BY", "("])? {
                for (i, direction) in self.each(Self::direction)?.into_iter().enumerate() {
                    let column = table
                        .clustering
                        .get_mut(i)
                        .filter(|column| column.column == direction.column)
                        .ok_or_else(|| {
                            Refusal::invalid(
                                "CLUSTERING ORDER BY names the clustering columns in their order.",
                            )
                        })?;
                    column.descending = Some(direction.descending == Some(true));
                }
                self.need(&[")"])?;
            } else if self.accept(&["DEFAULT_TIME_TO_LIVE", "="])? {
                table.lifetime = Some(self.term()?);
            } else if new && self.accept(&["COMMENT", "="])? {
                table.comment = Some(self.term()?);
            } else {
                return Err(Refusal::invalid(format!(
                    "The simulator does not read the option {} in CQL; use the API of Amazon Keyspaces.",
                    quoted(&self.lexer.at.text)
                )));
            }
            if !self.accept(&["AND"])? {
                return Ok(());
            }
        }
    }
}

//! What a statement of the Cassandra Query Language says.

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Verb {
    Use,
    Select,
    Insert,
    Update,
    Delete,
    Batch,
    Schema(Act, Thing),
}
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Act {
    Create,
    Alter,
    Drop,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Thing {
    Keyspace,
    Table,
    Type,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    Word,
    /// A quoted name, as the field of a user-defined type.
    Name,
    Text,
    Integer,
    Number,
    Uuid,
    Blob,
    Marker,
    Call,
    List,
    Tuple,
    /// The elements of a set, or nothing between braces.
    Set,
    /// The keys and values of a map or of a user-defined type.
    Pairs,
}

/// A constant, a bind marker, a function call or a collection.
#[derive(Clone, Debug)]
pub struct Term {
    pub kind: Kind,
    pub text: String,
    pub items: Vec<Term>,
    /// The position of a bind marker in the whole statement.
    pub marker: usize,
}
impl Term {
    /// The name of a field. Only a quoted one keeps its capital letters.
    pub fn field(&self) -> Option<String> {
        match self.kind {
            Kind::Name => Some(self.text.clone()),
            Kind::Word => Some(self.text.to_ascii_lowercase()),
            _ => None,
        }
    }
    pub fn class(&self) -> &'static str {
        match self.kind {
            Kind::Text => "string",
            Kind::Integer => "integer",
            Kind::Number => "number",
            Kind::Uuid => "UUID",
            Kind::Blob => "blob",
            _ => "other",
        }
    }
    pub fn is_null(&self) -> bool {
        self.kind == Kind::Word && self.text.eq_ignore_ascii_case("null")
    }
    /// The constant of a table option.
    pub fn integer(&self) -> Option<i64> {
        (self.kind == Kind::Integer)
            .then(|| self.text.parse().ok())
            .flatten()
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Operator {
    Equal,
    Unequal,
    Less,
    LessOrEqual,
    Greater,
    GreaterOrEqual,
}
impl Operator {
    pub fn parse(text: &str) -> Option<Self> {
        Some(match text {
            "=" => Self::Equal,
            "!=" => Self::Unequal,
            "<" => Self::Less,
            "<=" => Self::LessOrEqual,
            ">" => Self::Greater,
            ">=" => Self::GreaterOrEqual,
            _ => return None,
        })
    }
    pub fn text(self) -> &'static str {
        match self {
            Self::Equal => "=",
            Self::Unequal => "!=",
            Self::Less => "<",
            Self::LessOrEqual => "<=",
            Self::Greater => ">",
            Self::GreaterOrEqual => ">=",
        }
    }
    /// Whether this is an upper limit.
    pub fn below(self) -> bool {
        matches!(self, Self::Less | Self::LessOrEqual)
    }
    /// Whether the limit itself belongs to the range.
    pub fn closed(self) -> bool {
        matches!(self, Self::LessOrEqual | Self::GreaterOrEqual)
    }
    pub fn holds(self, order: std::cmp::Ordering) -> bool {
        match self {
            Self::Equal => order.is_eq(),
            Self::Unequal => order.is_ne(),
            Self::Less => order.is_lt(),
            Self::LessOrEqual => order.is_le(),
            Self::Greater => order.is_gt(),
            Self::GreaterOrEqual => order.is_ge(),
        }
    }
}

#[derive(Clone, Debug)]
pub struct Relation {
    pub column: String,
    pub operator: Operator,
    pub term: Term,
}

/// A column to write. Without a term it is deleted.
#[derive(Clone, Debug)]
pub struct Set {
    pub column: String,
    pub term: Option<Term>,
}

#[derive(Clone, Debug, Default)]
pub struct Selected {
    pub column: String,
    pub alias: Option<String>,
    pub ttl: bool,
}

/// A column with its direction, if the statement says one.
#[derive(Clone, Debug)]
pub struct Direction {
    pub column: String,
    pub descending: Option<bool>,
}

#[derive(Clone, Debug)]
pub struct Defined {
    pub name: String,
    pub kind: String,
}

#[derive(Clone, Debug)]
pub struct Statement {
    pub verb: Verb,
    /// Empty when the statement does not name it.
    pub keyspace: String,
    pub table: String,
    /// Nothing for `*`.
    pub selected: Vec<Selected>,
    pub count: bool,
    pub restrictions: Vec<Relation>,
    pub order: Vec<Direction>,
    pub limit: Option<Term>,
    pub sets: Vec<Set>,
    pub ttl: Option<Term>,
    pub if_exists: bool,
    pub if_absent: bool,
    pub conditions: Vec<Relation>,
    /// The statements of a batch.
    pub parts: Vec<Statement>,
    pub unlogged: bool,
    pub markers: usize,
    /// The columns or the fields of a schema statement.
    pub defined: Vec<Defined>,
    pub partition: Vec<String>,
    pub clustering: Vec<Direction>,
    pub statics: Vec<String>,
    pub lifetime: Option<Term>,
    pub comment: Option<Term>,
}
impl Statement {
    pub fn new(verb: Verb) -> Self {
        Self {
            verb,
            keyspace: String::new(),
            table: String::new(),
            selected: Vec::new(),
            count: false,
            restrictions: Vec::new(),
            order: Vec::new(),
            limit: None,
            sets: Vec::new(),
            ttl: None,
            if_exists: false,
            if_absent: false,
            conditions: Vec::new(),
            parts: Vec::new(),
            unlogged: false,
            markers: 0,
            defined: Vec::new(),
            partition: Vec::new(),
            clustering: Vec::new(),
            statics: Vec::new(),
            lifetime: None,
            comment: None,
        }
    }
}

//! Polly pronunciation dictionaries only. The caller performs modeled input
//! validation, authorization and transaction commit. No synthesis is performed.
use rusqlite::{Connection, OptionalExtension, Transaction, params};
mod pls;
pub(crate) mod serve;
#[cfg(test)]
mod tests;
mod voices;

#[derive(Debug)]
pub enum Error {
    Database(rusqlite::Error),
    Rejected(&'static str, String),
}

impl From<rusqlite::Error> for Error {
    fn from(error: rusqlite::Error) -> Self {
        Self::Database(error)
    }
}

type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, Clone, PartialEq)]
pub struct Attributes {
    pub alphabet: String,
    pub language: String,
    pub lexemes: i64,
    pub size: i64,
    pub modified_ms: i64,
}

fn attributes(row: &rusqlite::Row<'_>) -> rusqlite::Result<Attributes> {
    Ok(Attributes {
        alphabet: row.get("alphabet")?,
        language: row.get("language")?,
        lexemes: row.get("lexemes")?,
        size: row.get("size")?,
        modified_ms: row.get("modified_ms")?,
    })
}

fn missing(name: &str) -> Error {
    Error::Rejected(
        "LexiconNotFoundException",
        format!("Lexicon {name} does not exist."),
    )
}

pub fn arn(region: &str, account: &str, name: &str) -> String {
    format!("arn:aws:polly:{region}:{account}:lexicon/{name}")
}

/// Supply the simulator clock in Unix milliseconds. Replacing a dictionary at
/// quota is allowed. Both the count and the upsert use the caller's transaction.
pub fn put(
    tx: &Transaction<'_>,
    region: &str,
    name: &str,
    content: &str,
    modified_ms: i64,
) -> Result<()> {
    let a = pls::parse(content, modified_ms)?;
    let (count, exists): (i64, bool) = tx.query_row(
        "SELECT count(*),coalesce(sum(name=?),0) FROM aws_polly_lexicons WHERE region=?",
        [name, region],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    if !exists && count >= 100 {
        return Err(Error::Rejected(
            "MaxLexiconsNumberExceededException",
            "At most 100 lexicons can be stored per Region.".into(),
        ));
    }
    let changed = tx.execute(
        "INSERT INTO aws_polly_lexicons(region,name,content,alphabet,language,lexemes,size,modified_ms)
        VALUES(?,?,?,?,?,?,?,?)
        ON CONFLICT(region,name) DO UPDATE SET content=excluded.content,alphabet=excluded.alphabet,
        language=excluded.language,lexemes=excluded.lexemes,size=excluded.size,modified_ms=excluded.modified_ms",
        params![region, name, content, a.alphabet, a.language, a.lexemes, a.size, a.modified_ms],
    )?;
    if changed != 1 {
        return Err(rusqlite::Error::StatementChangedRows(changed).into());
    }
    Ok(())
}

/// Return the stored attributes even for dictionaries accepted under older PLS rules.
pub fn get(db: &Connection, region: &str, name: &str) -> Result<(String, Attributes)> {
    db.query_row(
        "SELECT content,alphabet,language,lexemes,size,modified_ms
         FROM aws_polly_lexicons WHERE region=? AND name=?",
        [region, name],
        |row| Ok((row.get(0)?, attributes(row)?)),
    )
    .optional()?
    .ok_or_else(|| missing(name))
}

/// Go checks a supplied token before authorizing ListLexicons.
pub fn check_token(token: &str) -> Result<()> {
    if !token.is_empty() {
        return Err(Error::Rejected(
            "InvalidNextTokenException",
            "The NextToken is invalid: ListLexicons returns a single page.".into(),
        ));
    }
    Ok(())
}

pub fn list(db: &Connection, region: &str, token: &str) -> Result<Vec<(String, Attributes)>> {
    check_token(token)?;
    let mut query = db.prepare(
        "SELECT name,alphabet,language,lexemes,size,modified_ms
         FROM aws_polly_lexicons WHERE region=? ORDER BY name",
    )?;
    let rows = query.query_map([region], |row| Ok((row.get(0)?, attributes(row)?)))?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}

pub fn delete(tx: &Transaction<'_>, region: &str, name: &str) -> Result<()> {
    if tx.execute(
        "DELETE FROM aws_polly_lexicons WHERE region=? AND name=?",
        [region, name],
    )? == 0
    {
        return Err(missing(name));
    }
    Ok(())
}

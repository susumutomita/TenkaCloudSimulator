use super::{B, Doc, Error, Result, query::whole};
static EMPTY: Doc = vec![];
pub struct Fields<'a> {
    pub of: String,
    d: &'a Doc,
    read: Vec<bool>,
    err: Option<Error>,
}
impl<'a> Fields<'a> {
    pub fn new(of: &str, d: &'a Doc) -> Self {
        Self {
            of: of.into(),
            d,
            read: vec![false; d.len()],
            err: None,
        }
    }
    pub fn any(&mut self, name: &str) -> &'a B {
        if let Some(i) = self.d.iter().position(|(k, _)| k == name) {
            self.read[i] = true;
            if !matches!(self.d[i].1, B::Null) {
                return &self.d[i].1;
            }
        }
        &B::None
    }
    pub fn has(&self, name: &str) -> bool {
        self.d.iter().any(|(k, _)| k == name)
    }
    pub fn required(&mut self, name: &str) -> &'a B {
        let v = self.any(name);
        if *v == B::None && self.err.is_none() {
            self.err = Some(Error(
                40414,
                format!(
                    "BSON field '{}.{name}' is missing but a required field",
                    self.of
                ),
            ))
        }
        v
    }
    pub fn fail(&mut self, name: &str) {
        self.err.get_or_insert_with(|| {
            Error(
                14,
                format!("The field '{name}' of {} has the wrong type.", self.of),
            )
        });
    }
    pub fn doc(&mut self, name: &str) -> &'a Doc {
        match self.any(name) {
            B::Doc(d) => d,
            B::None => &EMPTY,
            _ => {
                self.fail(name);
                &EMPTY
            }
        }
    }
    pub fn document(&mut self, name: &str) -> Fields<'a> {
        Self::new(&format!("{}.{name}", self.of), self.doc(name))
    }
    pub fn array(&mut self, name: &str) -> &'a [B] {
        match self.any(name) {
            B::Array(a) => a,
            B::None => &[],
            _ => {
                self.fail(name);
                &[]
            }
        }
    }
    pub fn string(&mut self, name: &str) -> &'a str {
        match self.any(name) {
            B::String(s) => s,
            B::None => "",
            _ => {
                self.fail(name);
                ""
            }
        }
    }
    pub fn number(&mut self, name: &str, missing: i64) -> i64 {
        let v = self.any(name);
        if *v == B::None {
            return missing;
        }
        let Some(n) = whole(v) else {
            self.fail(name);
            return 0;
        };
        if n < 0 && self.err.is_none() {
            self.err = Some(Error(
                2,
                format!("The field '{name}' of {} must not be negative.", self.of),
            ))
        }
        n
    }
    pub fn flag(&mut self, name: &str) -> bool {
        match self.any(name) {
            B::Bool(b) => *b,
            B::None => false,
            v => match whole(v) {
                Some(n) => n != 0,
                None => {
                    self.fail(name);
                    false
                }
            },
        }
    }
    pub fn check(&self) -> Result<()> {
        self.err.clone().map_or(Ok(()), Err)
    }
    pub fn done(&self) -> Result<()> {
        self.check()?;
        if let Some(i) = self.read.iter().position(|b| !*b) {
            return Err(Error(
                303,
                format!(
                    "Feature not supported: {} option '{:.128}'",
                    self.of, self.d[i].0
                ),
            ));
        }
        Ok(())
    }
}

use super::super::aggregate::{self, Expression};
use super::*;

#[derive(Default)]
pub struct Shape {
    include: bool,
    computes: bool,
    fields: Vec<(String, Field)>,
}
enum Field {
    Branch(Shape),
    Leaf,
    Value(Expression),
}

#[derive(Default)]
struct Flags {
    id: Option<bool>,
    include: bool,
    exclude: bool,
}

impl Shape {
    pub fn new(w: &mut Work, d: &Doc, compute: bool) -> Result<Option<Self>> {
        if d.is_empty() {
            return Ok(None);
        }
        let mut root = Self::default();
        let mut flags = Flags::default();
        root.parse(w, &[], d, compute, &mut flags)?;
        if flags.include && flags.exclude {
            return Err(Error(
                31254,
                "A projection cannot both include and exclude fields other than _id.".into(),
            ));
        }
        let include = flags.include || !flags.exclude && flags.id == Some(true);
        if flags.id == Some(include) || flags.id.is_none() && include && root.field("_id").is_none()
        {
            root.add(w, &["_id"], Field::Leaf)?;
        }
        root.mark(include);
        Ok(Some(root))
    }

    fn parse(
        &mut self,
        w: &mut Work,
        prefix: &[&str],
        d: &Doc,
        compute: bool,
        flags: &mut Flags,
    ) -> Result<()> {
        for (name, v) in d {
            let mut path = prefix.to_vec();
            for part in name.split('.') {
                if part.is_empty() || part.starts_with('$') {
                    return Err(Error(
                        305,
                        format!("Feature not supported: the projection path '{name:.128}'"),
                    ));
                }
                if path.len() <= 200 {
                    path.push(part);
                }
            }
            if path.len() > 200 {
                return Err(Error(
                    15,
                    "A document is nested more than 200 levels deep.".into(),
                ));
            }
            let shown = match v {
                B::Bool(flag) => Some(*flag),
                B::Double(_) | B::Int(_) | B::Long(_) | B::Decimal(..) => {
                    Some(bson::compare(v, &B::Int(0)).is_ne())
                }
                _ => None,
            };
            let field = if let Some(flag) = shown {
                if path.as_slice() == ["_id"] {
                    flags.id = Some(flag);
                    continue;
                }
                if flag {
                    flags.include = true;
                } else {
                    flags.exclude = true;
                }
                Field::Leaf
            } else if let B::Doc(sub) = v
                && !sub.is_empty()
                && operators(v).is_none()
            {
                self.parse(w, &path, sub, compute, flags)?;
                continue;
            } else if !compute {
                return Err(Error(
                    305,
                    format!(
                        "Feature not supported: the projection of '{name:.128}' with a value other than 0 and 1"
                    ),
                ));
            } else {
                flags.include = true;
                Field::Value(aggregate::expression(w, v)?)
            };
            self.add(w, &path, field)?;
        }
        Ok(())
    }

    fn add(&mut self, w: &mut Work, path: &[&str], field: Field) -> Result<()> {
        charge(w, CONDITION + self.fields.len())?;
        let name = path[0];
        if let Some((_, found)) = self.fields.iter_mut().find(|(n, _)| n == name) {
            if let Field::Branch(sub) = found
                && path.len() > 1
            {
                return sub.add(w, &path[1..], field);
            }
            return Err(Error(31249, format!("Path collision at {name:.128}")));
        }
        let value = if path.len() == 1 {
            field
        } else {
            let mut next = Self::default();
            next.add(w, &path[1..], field)?;
            Field::Branch(next)
        };
        self.fields.push((name.into(), value));
        Ok(())
    }

    fn mark(&mut self, include: bool) {
        self.include = include;
        for (_, field) in &mut self.fields {
            self.computes |= match field {
                Field::Value(_) => true,
                Field::Branch(sub) => {
                    sub.mark(include);
                    sub.computes
                }
                Field::Leaf => false,
            };
        }
    }

    fn field(&self, name: &str) -> Option<&Field> {
        self.fields
            .iter()
            .find(|(n, _)| n == name)
            .map(|(_, field)| field)
    }

    pub fn apply(&self, w: &mut Work, d: &Doc) -> Doc {
        self.shape(w, d, d)
    }

    fn shape(&self, w: &mut Work, root: &Doc, d: &[(String, B)]) -> Doc {
        let mut out = Vec::new();
        if !w.spend((d.len() + 1).saturating_mul(self.fields.len() + 1)) {
            return out;
        }
        for (name, v) in d {
            match self.field(name) {
                Some(Field::Branch(sub)) => {
                    let item = sub.inside(w, root, v);
                    if !matches!(item, B::None) && w.spend(PUT) {
                        out.push((name.clone(), item));
                    }
                }
                visible
                    if (matches!(visible, Some(Field::Leaf)) && self.include
                        || visible.is_none() && !self.include)
                        && w.spend(PUT) =>
                {
                    out.push((name.clone(), v.clone()));
                }
                _ => {}
            }
        }
        for (name, field) in &self.fields {
            let item = match field {
                Field::Value(expr) => expr.eval(w, root),
                Field::Branch(sub) if sub.computes && !d.iter().any(|(n, _)| n == name) => {
                    B::Doc(sub.shape(w, root, &[]))
                }
                _ => continue,
            };
            if !matches!(item, B::None) && w.spend(PUT) {
                out.push((name.clone(), item));
            }
        }
        out
    }

    fn inside(&self, w: &mut Work, root: &Doc, v: &B) -> B {
        match v {
            B::Doc(d) => B::Doc(self.shape(w, root, d)),
            B::Array(items) => {
                let mut out = Vec::new();
                for item in items {
                    if !w.spend(1) {
                        break;
                    }
                    let shaped = self.inside(w, root, item);
                    if !matches!(shaped, B::None) && w.spend(PUT) {
                        out.push(shaped);
                    }
                }
                B::Array(out)
            }
            _ if self.computes => B::Doc(self.shape(w, root, &[])),
            _ if self.include => B::None,
            _ => v.clone(),
        }
    }
}

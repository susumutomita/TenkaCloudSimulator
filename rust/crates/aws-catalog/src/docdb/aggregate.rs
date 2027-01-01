//! Ordered DocumentDB aggregation. The scan can use only the first match;
//! subsequent matches observe the documents produced by earlier stages.
use super::{
    Error, Result, Work,
    bson::{self, B, Doc},
    query::{self, Query, Shape, Sort},
    work_error,
};
mod expression;
mod group;
#[cfg(test)]
mod tests;
pub use expression::{Expression, expression};
use group::Group;

const HELD: usize = 64;
const INTERMEDIATE: usize = 16 << 20;
const CURSOR: usize = 32 << 20;

pub struct Pipeline {
    pub query: Option<Query>,
    stages: Vec<Stage>,
}

enum Stage {
    Match(Query),
    Sort(Sort),
    Skip(i64),
    Limit(i64),
    Project(Shape),
    Count(String),
    Group(Group),
}

pub fn parse(w: &mut Work, pipeline: &[B]) -> Result<Pipeline> {
    if pipeline.len() > 500 {
        return Err(Error(2, "A pipeline has at most 500 stages.".into()));
    }
    let mut out = Pipeline {
        query: None,
        stages: Vec::new(),
    };
    for (index, item) in pipeline.iter().enumerate() {
        let single = match item {
            B::Doc(d) if d.len() == 1 => &d[0],
            _ => {
                return Err(Error(
                    40323,
                    "A pipeline stage specification object must contain exactly one field.".into(),
                ));
            }
        };
        let (name, v) = single;
        if index == 0
            && name == "$match"
            && let B::Doc(d) = v
        {
            out.query = Some(Query::new(w, d)?);
        } else {
            out.stages.push(Stage::parse(w, name, v)?)
        }
    }
    Ok(out)
}

impl Pipeline {
    pub fn run(self, w: &mut Work, mut documents: Vec<Doc>) -> Result<Vec<Vec<u8>>> {
        for stage in self.stages {
            documents = stage.apply(w, documents)?;
            if w.exhausted() {
                return Err(work_error());
            }
        }
        let mut size = 0;
        let mut found = Vec::new();
        for d in documents {
            let raw = bson::encode(&d)?;
            if !w.spend(raw.len()) {
                return Err(work_error());
            }
            size += raw.len() + HELD;
            if size > CURSOR {
                return Err(Error(
                    39,
                    "The result of an aggregation can have at most 32 MB in the simulator.".into(),
                ));
            }
            found.push(raw)
        }
        Ok(found)
    }
}

impl Stage {
    fn parse(w: &mut Work, name: &str, v: &B) -> Result<Self> {
        let empty = vec![];
        let d = if let B::Doc(d) = v { d } else { &empty };
        Ok(match name {
            "$match" => {
                if !matches!(v, B::Doc(_)) {
                    return Err(Error(
                        15959,
                        "the match filter must be an expression in an object".into(),
                    ));
                }
                Self::Match(Query::new(w, d)?)
            }
            "$sort" => Self::Sort(Sort::new(d)?.ok_or_else(|| {
                Error(15976, "$sort stage must have at least one sort key".into())
            })?),
            "$skip" => Self::Skip(query::whole(v).filter(|&n| n >= 0).ok_or_else(|| {
                Error(
                    15956,
                    "Argument to $skip must be a whole number that is not negative".into(),
                )
            })?),
            "$limit" => Self::Limit(
                query::whole(v)
                    .filter(|&n| n >= 1)
                    .ok_or_else(|| Error(15958, "the limit must be positive".into()))?,
            ),
            "$project" => Self::Project(Shape::new(w, d, true)?.ok_or_else(|| {
                Error(40177, "$project requires at least one output field.".into())
            })?),
            "$count" => match v {
                B::String(s)
                    if !s.is_empty() && !s.starts_with('$') && !s.contains(['.', '\0']) =>
                {
                    Self::Count(s.clone())
                }
                _ => {
                    return Err(Error(
                        40156,
                        "the count field must be a non-empty string without '$', '.' and null"
                            .into(),
                    ));
                }
            },
            "$group" => Self::Group(Group::parse(w, d)?),
            _ => {
                return Err(Error(
                    304,
                    format!("Aggregation stage not supported: '{name:.128}'"),
                ));
            }
        })
    }

    fn apply(self, w: &mut Work, mut input: Vec<Doc>) -> Result<Vec<Doc>> {
        match self {
            Self::Match(q) => input.retain(|d| q.matches(w, d)),
            Self::Sort(sort) => {
                let mut sorted = Vec::with_capacity(input.len());
                for d in input {
                    sorted.push((sort.key(w, &d)?, d))
                }
                return sort.in_order(w, sorted);
            }
            Self::Skip(n) => {
                input.drain(..(n.min(input.len() as i64) as usize));
            }
            Self::Limit(n) => input.truncate(n.min(input.len() as i64) as usize),
            Self::Project(shape) => {
                return made(w, input, |w, d| {
                    w.reset_projection();
                    let out = shape.apply(w, &d);
                    if w.projection_over() {
                        return Err(Error(17419,"A document is larger than the 1048576 bytes that the simulator allows.".into()));
                    }
                    Ok(out)
                });
            }
            Self::Count(name) => {
                if !input.is_empty() {
                    return Ok(vec![vec![(name, B::Int(input.len() as i32))]]);
                }
            }
            Self::Group(group) => return group.apply(w, input),
        }
        Ok(input)
    }
}

/// Check each newly built document before a later stage can multiply its contents.
fn made<T>(
    w: &mut Work,
    items: Vec<T>,
    build: impl Fn(&mut Work, T) -> Result<Doc>,
) -> Result<Vec<Doc>> {
    let mut out = Vec::with_capacity(items.len());
    let mut size = 0;
    for item in items {
        let d = build(w, item)?;
        let bytes = bson::encode(&d)?.len();
        size += bytes;
        if size > INTERMEDIATE {
            return Err(Error(
                39,
                "The documents between two stages can have at most 16 MB in the simulator.".into(),
            ));
        }
        if !w.spend(HELD + bytes) {
            return Err(work_error());
        }
        out.push(d)
    }
    Ok(out)
}

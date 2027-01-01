//! The graph of an Expression and its evaluation.
use super::{
    algorithms,
    document::quote,
    image::{Band, Budget},
    value::{MOST_LEVELS, Value, parse},
};
use crate::front::{Result, unserved, wrong};
use std::{
    collections::{BTreeMap, BTreeSet},
    rc::Rc,
};

#[derive(Default)]
pub struct Graph {
    values: Rc<BTreeMap<String, Value>>,
    result: String,
}

pub fn read(raw: &str) -> std::result::Result<Graph, String> {
    let graph = || {
        let value = parse(raw)?;
        let members = value.map().filter(|members| members.len() == 2)?;
        let Value::Map(values) = members.get("values")? else {
            return None;
        };
        Some(Graph {
            values: values.clone(),
            result: members.get("result")?.text()?.into(),
        })
    };
    graph().ok_or_else(|| {
        "The expression must be an object with values and result, without repeated keys.".into()
    })
}

/// Reads the bands of a stored image, within a budget.
pub type Load<'a> = &'a dyn Fn(&str, &mut Budget<'_>) -> Result<Vec<Band>>;

pub struct Computation<'a> {
    graph: &'a Graph,
    load: Load<'a>,
    pub budget: Budget<'a>,
    done: BTreeMap<String, Value>,
    /// The values that wait for one of their inputs.
    open: BTreeSet<String>,
    images: BTreeMap<String, Rc<Vec<Band>>>,
}

impl<'a> Computation<'a> {
    pub fn new(graph: &'a Graph, load: Load<'a>, budget: Budget<'a>) -> Self {
        Self {
            graph,
            load,
            budget,
            done: BTreeMap::new(),
            open: BTreeSet::new(),
            images: BTreeMap::new(),
        }
    }

    pub fn result(&mut self) -> Result<Value> {
        let graph = self.graph;
        self.refer(&graph.result, 0)
    }

    /// A stored image, which is read once for the whole computation.
    pub fn image(&mut self, path: &str) -> Result<Rc<Vec<Band>>> {
        if let Some(found) = self.images.get(path) {
            return Ok(found.clone());
        }
        let bands = Rc::new((self.load)(path, &mut self.budget)?);
        self.images.insert(path.into(), bands.clone());
        Ok(bands)
    }

    fn refer(&mut self, name: &str, level: usize) -> Result<Value> {
        if let Some(value) = self.done.get(name) {
            return Ok(value.clone());
        }
        let graph = self.graph;
        let node = graph.values.get(name);
        let Some(node) = node.filter(|_| self.open.insert(name.into())) else {
            return Err(wrong(format!(
                "The value {} of the expression does not exist or refers to itself.",
                quote(name)
            )));
        };
        let value = self.evaluate(node, level + 1)?;
        self.open.remove(name);
        self.done.insert(name.into(), value.clone());
        Ok(value)
    }

    /// Computes a ValueNode.
    fn evaluate(&mut self, node: &Value, level: usize) -> Result<Value> {
        let mut members = node.map().into_iter().flatten();
        let (Some((kind, content)), None, true) =
            (members.next(), members.next(), level <= MOST_LEVELS)
        else {
            return Err(wrong(format!(
                "A value of the expression must have exactly one member, and the graph at most {MOST_LEVELS} levels."
            )));
        };
        match kind.as_str() {
            "constantValue" => Ok(content.clone()),
            "integerValue" => content
                .text()
                .and_then(|text| text.parse::<i64>().ok())
                .filter(|n| n.unsigned_abs() <= 1 << 53)
                .map(|n| Value::Number(n as f64))
                .ok_or_else(|| {
                    wrong("integerValue must be an integer of at most 2^53 in a text. The simulator computes with doubles.")
                }),
            "valueReference" => self.refer(content.text().unwrap_or_default(), level),
            "arrayValue" => {
                let list = wrapped(content, Value::list)?.unwrap_or_default();
                let list: Result<Vec<Value>> = list
                    .iter()
                    .map(|element| self.evaluate(element, level + 1))
                    .collect();
                Ok(Value::List(Rc::new(list?)))
            }
            "dictionaryValue" => {
                let out = match wrapped(content, Value::map)? {
                    Some(nodes) => self.each(nodes, level)?,
                    None => BTreeMap::new(),
                };
                Ok(Value::Map(Rc::new(out)))
            }
            "functionInvocationValue" => self.invoke(content, level),
            "functionDefinitionValue" | "argumentReference" | "bytesValue" => Err(unserved(
                format!("The simulator does not evaluate {kind} in an expression."),
            )),
            _ => Err(wrong(format!(
                "{} is not a member of a ValueNode.",
                quote(kind)
            ))),
        }
    }

    fn each(
        &mut self,
        nodes: &BTreeMap<String, Value>,
        level: usize,
    ) -> Result<BTreeMap<String, Value>> {
        nodes
            .iter()
            .map(|(key, node)| Ok((key.clone(), self.evaluate(node, level + 1)?)))
            .collect()
    }

    fn invoke(&mut self, content: &Value, level: usize) -> Result<Value> {
        let call = content.map();
        let name = call
            .and_then(|call| call.get("functionName"))
            .and_then(Value::text);
        let nodes = call
            .and_then(|call| call.get("arguments"))
            .and_then(Value::map);
        let members = call.map_or(0, BTreeMap::len);
        let Some(name) = name.filter(|_| members == 1 + usize::from(nodes.is_some())) else {
            return Err(wrong(
                "A functionInvocationValue has functionName and an object arguments. The simulator does not evaluate functionReference.",
            ));
        };
        let algorithm = algorithms::find(name)?;
        let arguments = match nodes {
            Some(nodes) => self.each(nodes, level)?,
            None => BTreeMap::new(),
        };
        algorithm.invoke(self, &arguments)
    }
}

/// The member values of an ArrayValue or a DictionaryValue. Protobuf JSON
/// leaves an empty one out.
fn wrapped<'a, T: ?Sized>(
    content: &'a Value,
    read: fn(&'a Value) -> Option<&'a T>,
) -> Result<Option<&'a T>> {
    let members = content.map();
    if members.is_some_and(BTreeMap::is_empty) {
        return Ok(None);
    }
    members
        .filter(|members| members.len() == 1)
        .and_then(|members| members.get("values"))
        .and_then(read)
        .map(Some)
        .ok_or_else(|| wrong("An arrayValue and a dictionaryValue have the member values."))
}

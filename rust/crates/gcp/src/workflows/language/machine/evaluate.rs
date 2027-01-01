//! Computes the values and the expressions of a source.
use super::{
    super::{
        expression::{
            Callee, Math, Node, What, arithmetic, joined, misplaced, ordered, position, same,
        },
        ground::NODE,
        source::{Shape, Template},
        value::{Fail, R, Value, first, key_error, overflow, type_error},
    },
    Thread, Work,
};
use std::{collections::BTreeMap, rc::Rc};

impl<'p> Thread<'p> {
    /// Computes a value of the source.
    pub async fn fill(self: &Rc<Self>, from: &'p Template) -> R<Value> {
        if from.waits {
            self.call(self.fill_in_parts(from)).await
        } else {
            self.fill_now(from)
        }
    }

    /// Computes a value that calls no routine.
    fn fill_now(&self, from: &Template) -> R<Value> {
        let (keys, items) = match &from.shape {
            Shape::Fixed(v) => return Ok(v.clone()),
            Shape::Computed(node) => return placed(from, self.evaluate(node)),
            Shape::List(items) => (None, items),
            Shape::Map(keys, items) => (Some(keys), items),
        };
        self.m.ground.charge(NODE * (1 + items.len()))?;
        let items = self.each(items, |item| self.fill_now(item))?;
        let list = Value::list(items)?;
        let Some(keys) = keys else {
            return Ok(list);
        };
        // The items were checked, but they do not count while the keys are
        // computed.
        let mut held = self.m.ground.held();
        held.add(list.size())?;
        mapped(self.each(keys, |key| self.fill_now(key))?, &list)
    }
    /// Computes values one after another. The ones that are ready count until
    /// all are.
    fn each<T>(&self, all: &[T], compute: impl Fn(&T) -> R<Value>) -> R<Vec<Value>> {
        let mut held = self.m.ground.held();
        let mut values = Vec::with_capacity(all.len());
        for one in all {
            let v = compute(one)?;
            held.add(v.size())?;
            values.push(v);
        }
        Ok(values)
    }

    /// The same as fill_now, when a part of the value can wait.
    fn fill_in_parts(self: &Rc<Self>, from: &'p Template) -> Work<'p, Value> {
        let t = self.clone();
        Box::pin(async move {
            let (keys, items) = match &from.shape {
                Shape::Fixed(v) => return Ok(v.clone()),
                Shape::Computed(node) => {
                    return placed(from, t.call(t.evaluate_in_parts(node)).await);
                }
                Shape::List(items) => (None, items),
                Shape::Map(keys, items) => (Some(keys), items),
            };
            t.m.ground.charge(NODE * (1 + items.len()))?;
            let list = Value::list(t.fill_each(items).await?)?;
            let Some(keys) = keys else {
                return Ok(list);
            };
            let mut held = t.m.ground.held();
            held.add(list.size())?;
            mapped(t.fill_each(keys).await?, &list)
        })
    }
    async fn fill_each(self: &Rc<Self>, all: &'p [Template]) -> R<Vec<Value>> {
        let mut held = self.m.ground.held();
        let mut values = Vec::with_capacity(all.len());
        for one in all {
            let v = self.fill(one).await?;
            held.add(v.size())?;
            values.push(v);
        }
        Ok(values)
    }

    /// Computes an expression that calls no routine.
    fn evaluate(&self, n: &Node) -> R<Value> {
        self.m.ground.charge(NODE)?;
        if let What::And | What::Or = n.what {
            for arg in &n.args {
                if let Some(result) = decided(&n.what, &self.evaluate(arg)?)? {
                    return Ok(result);
                }
            }
            return Ok(Value::Bool(matches!(n.what, What::And)));
        }
        let args = self.each(&n.args, |arg| self.evaluate(arg))?;
        self.apply(n, args)
    }
    /// The same as evaluate, when a part of the expression can wait.
    pub fn evaluate_in_parts(self: &Rc<Self>, n: &'p Node) -> Work<'p, Value> {
        let t = self.clone();
        Box::pin(async move {
            if !n.waits {
                return t.evaluate(n);
            }
            t.m.ground.charge(NODE)?;
            if let What::And | What::Or = n.what {
                for arg in &n.args {
                    let v = t.call(t.evaluate_in_parts(arg)).await?;
                    if let Some(result) = decided(&n.what, &v)? {
                        return Ok(result);
                    }
                }
                return Ok(Value::Bool(matches!(n.what, What::And)));
            }
            let mut args = Vec::with_capacity(n.args.len());
            {
                let mut held = t.m.ground.held();
                for arg in &n.args {
                    let v = t.call(t.evaluate_in_parts(arg)).await?;
                    held.add(v.size())?;
                    args.push(v);
                }
            }
            match &n.what {
                What::Call(_, Some(Callee::Routine(r))) => {
                    t.invoke(&t.m.program.routines[*r], args).await
                }
                _ => t.apply(n, args),
            }
        })
    }

    /// Computes a part of an expression from its operands.
    fn apply(&self, n: &Node, mut args: Vec<Value>) -> R<Value> {
        let ground = &self.m.ground;
        match (&n.what, args.as_slice()) {
            (What::Literal(v), _) => Ok(v.clone()),
            (What::Variable(_, v), _) => self.read(*v),
            (What::Call(_, Some(Callee::Function(f))), _) => {
                // An optional argument that is not given is null.
                args.resize(f.params.len(), Value::Null);
                f.call(ground, &args)
            }
            (What::List, _) => ground.list(args),
            (What::Group, [v]) => Ok(v.clone()),
            (What::Field(name), [from]) => self.element(from, &Value::text(name)),
            (What::Index, [from, key]) => self.element(from, key),
            (What::Not, [Value::Bool(b)]) => Ok(Value::Bool(!b)),
            (What::Not, [v]) => {
                let kind = v.kind();
                type_error(format!(
                    "The operand of 'not' must be a boolean; got: {kind}"
                ))
            }
            (What::Negate, [Value::Int(i)]) => {
                i.checked_neg().map(Value::Int).map_or_else(overflow, Ok)
            }
            (What::Negate, [Value::Double(f)]) => Ok(Value::Double(-f)),
            (What::Negate, [v]) => {
                let kind = v.kind();
                type_error(format!("The operand of '-' must be a number; got: {kind}"))
            }
            (What::In, [v, from]) => self.contains(from, v),
            (What::Equal | What::Unequal, [a, b]) => {
                ground.charge(a.size().min(b.size()))?;
                let wanted = matches!(n.what, What::Equal);
                match same(a, b) {
                    Some(equal) => Ok(Value::Bool(equal == wanted)),
                    None => type_error(format!(
                        "Cannot compare {} and {} with '{}'",
                        a.kind(),
                        b.kind(),
                        if wanted { "==" } else { "!=" }
                    )),
                }
            }
            (What::Order(order), [a, b]) => ordered(*order, a, b).map(Value::Bool),
            (What::Math(Math::Add), [a @ Value::Text(_), b] | [a, b @ Value::Text(_)]) => {
                let text = joined(a, b)?;
                ground.charge(text.len())?;
                Ok(Value::text(&text))
            }
            (What::Math(math), [a, b]) => arithmetic(*math, a, b),
            _ => misplaced(),
        }
    }

    /// Reads one element of a list or a map.
    fn element(&self, from: &Value, key: &Value) -> R<Value> {
        match from {
            Value::Map(map) => {
                let name = name_of(key)?;
                self.m.ground.charge(name.len())?;
                match map.members.get(name) {
                    Some(v) => Ok(v.clone()),
                    None => no_key(name),
                }
            }
            Value::List(list) => Ok(list.items[position(key, list.items.len())?].clone()),
            _ => type_error(format!(
                "Only a list or a map has elements; got: {}",
                from.kind()
            )),
        }
    }
    fn contains(&self, from: &Value, v: &Value) -> R<Value> {
        Ok(Value::Bool(match from {
            Value::Map(map) => {
                let name = name_of(v)?;
                self.m.ground.charge(name.len())?;
                map.members.contains_key(name)
            }
            Value::List(list) => {
                self.m.ground.charge(NODE + from.size())?;
                // A list or a map in the list is never equal, as with ==.
                list.items.iter().any(|item| same(item, v) == Some(true))
            }
            _ => {
                return type_error(format!(
                    "The argument of 'in' must be a dict or an array; got: {}",
                    from.kind()
                ));
            }
        }))
    }
}

pub fn name_of(key: &Value) -> R<&str> {
    match key {
        Value::Text(name) => Ok(name),
        _ => type_error(format!(
            "The key of a map must be a string; got: {}",
            key.kind()
        )),
    }
}
pub fn no_key<T>(name: &str) -> R<T> {
    key_error(format!("key not found: {}", first(name, 200)))
}

/// Gives an error of an expression its place in the source.
fn placed(from: &Template, result: R<Value>) -> R<Value> {
    if let Err(Fail::Raised(fault)) = &result
        && fault.at.get().line == 0
    {
        fault.at.set(from.at);
    }
    result
}

/// The map of some keys and the items of a list.
fn mapped(keys: Vec<Value>, list: &Value) -> R<Value> {
    let Value::List(list) = list else {
        return misplaced();
    };
    let mut members = BTreeMap::new();
    for (key, item) in keys.iter().zip(&list.items) {
        members.insert(name_of(key)?.to_owned(), item.clone());
    }
    Value::map(members)
}

/// The result of and and or, when the rest cannot change it.
fn decided(what: &What, v: &Value) -> R<Option<Value>> {
    let or = matches!(what, What::Or);
    match v {
        Value::Bool(b) => Ok((*b == or).then_some(Value::Bool(*b))),
        _ => type_error(format!(
            "The operands of '{}' must be booleans; got: {}",
            if or { "or" } else { "and" },
            v.kind()
        )),
    }
}

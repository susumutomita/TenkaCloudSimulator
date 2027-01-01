//! Builds the values and the expressions of a source.
use super::{
    super::{
        expression::{self, Callee, Node, What},
        functions::{self, Param},
        value::{Fail, Place, Value, finite, first, quoted},
        yaml::{Kind, Plain, resolve},
    },
    Builder, Built, Check, Shape, Template, Variable,
};
use std::collections::BTreeMap;

/// The parts of the standard library that leave the simulator.
fn outside(family: &str) -> Option<&'static str> {
    Some(match family {
        "http" => "The simulator makes no HTTP requests from a workflow",
        "googleapis" => "The simulator has no connectors for a workflow",
        "events" => "The simulator has no callback endpoints for a workflow",
        "experimental" => "The simulator does not serve the experimental functions",
        _ => return None,
    })
}

/// Checks named or positional arguments against the parameters.
pub fn arity(name: &str, params: &[Param], names: &[&str], count: usize) -> Result<(), String> {
    if count > params.len() {
        let most = params.len();
        return Err(format!("{name} takes {most} arguments, not {count}"));
    }
    if let Some(unknown) = names.iter().find(|n| params.iter().all(|p| p.name != **n)) {
        return Err(format!("{name} has no parameter {}", quoted(unknown, 64)));
    }
    let missing = params
        .iter()
        .enumerate()
        .find(|(i, p)| p.fallback.is_none() && *i >= count && !names.contains(&p.name.as_str()));
    match missing {
        Some((_, p)) => {
            let param = quoted(&p.name, usize::MAX);
            Err(format!("{name} needs the argument {param}"))
        }
        None => Ok(()),
    }
}

pub fn in_braces(text: &str) -> Option<&str> {
    text.strip_prefix("${")?.strip_suffix('}')
}

fn reason(fail: Fail) -> String {
    match fail {
        Fail::Raised(fault) => fault.text.clone(),
        _ => String::new(),
    }
}

impl Template {
    pub fn fixed(v: Value) -> Self {
        Self {
            at: Place::default(),
            shape: Shape::Fixed(v),
            waits: false,
        }
    }
    fn constant(&self) -> Option<&Value> {
        match &self.shape {
            Shape::Fixed(v) => Some(v),
            _ => None,
        }
    }
}

impl Builder {
    /// Records a use of a variable, whose scope is found when all are known.
    pub fn variable(&mut self, name: &str, scope: usize, what: &'static str) -> usize {
        self.variables.push(Variable {
            name: name.into(),
            scope,
            hops: 0,
        });
        let v = self.variables.len() - 1;
        self.check_later(Check::Known(v, what));
        v
    }
    /// A variable that a step writes. A parallel step can write one of the
    /// steps around it only when it is shared.
    pub fn declare(&mut self, n: usize, scope: usize, what: &'static str) -> Built<usize> {
        let name = self.nodes[n].value.clone();
        if self.nodes[n].kind != Kind::Scalar || !expression::valid_name(&name) {
            return self.refuse_at(n, &format!("{what} must be the name of a variable"));
        }
        self.scopes[scope].assigned.insert(name.clone());
        let v = self.variable(&name, scope, what);
        self.check_later(Check::Shared(v));
        Ok(v)
    }

    pub fn called(&self, name: &str) -> Result<Callee, String> {
        if let Some(r) = self.names.get(name) {
            return Ok(Callee::Routine(*r));
        }
        if let Some(f) = functions::find(name) {
            return Ok(Callee::Function(f));
        }
        let family = name.split('.').next().unwrap_or(name);
        let name = first(name, 64);
        Err(match outside(family) {
            Some(why) => format!("{why}. It cannot call {name}"),
            None => format!(
                "symbol '{name}' is neither a function of the standard library nor a sub-workflow name"
            ),
        })
    }
    pub fn parameters(&self, callee: Callee) -> &[Param] {
        match callee {
            Callee::Function(f) => &f.params,
            Callee::Routine(r) => &self.routines[r].params,
        }
    }

    /// Parses an expression and records what it names.
    pub fn expression(&mut self, text: &str, scope: usize, what: &'static str) -> Built<Node> {
        let mut node = match expression::parse(text) {
            Ok(node) => node,
            Err(why) => return self.refuse(format!("error parsing {what}: {why}")),
        };
        if let Err(why) = self.name(&mut node, scope, what) {
            return self.refuse(format!("error evaluating {what}: {why}"));
        }
        Ok(node)
    }
    fn name(&mut self, node: &mut Node, scope: usize, what: &'static str) -> Result<(), String> {
        match &mut node.what {
            What::Variable(name, v) => *v = self.variable(name, scope, what),
            What::Call(name, callee) => {
                let found = self.called(name)?;
                arity(name, self.parameters(found), &[], node.args.len())?;
                if let Callee::Routine(r) = found {
                    self.routines[r].callers.insert(self.current);
                    node.waits = true;
                }
                self.check_later(Check::Quick(found, what, name.clone()));
                *callee = Some(found);
            }
            _ => {}
        }
        for arg in &mut node.args {
            self.name(arg, scope, what)?;
            node.waits |= arg.waits;
        }
        Ok(())
    }

    pub fn constant(&mut self, n: usize, what: &'static str) -> Built<Value> {
        let t = self.template(n, None, what)?;
        match t.shape {
            Shape::Fixed(v) => Ok(v),
            _ => self.refuse_at(n, &format!("{what} cannot be an expression")),
        }
    }

    /// Builds a value of the source. Scope is None where no variable can be
    /// used.
    pub fn template(
        &mut self,
        n: usize,
        scope: Option<usize>,
        what: &'static str,
    ) -> Built<Template> {
        let node = &self.nodes[n];
        let kind = node.kind;
        let mut t = Template::fixed(Value::Null);
        t.at = Place {
            line: node.line,
            column: node.column,
            length: node.value.len() as i64,
        };
        let text = in_braces(&node.value).filter(|_| node.tag == "!!str");
        match (kind, text) {
            (Kind::Scalar, None) => t.shape = Shape::Fixed(self.scalar(n)?),
            (Kind::Scalar, Some(text)) => {
                let Some(scope) = scope else {
                    return self.refuse_at(n, &format!("{what} cannot be an expression"));
                };
                let text = text.to_owned();
                let node = self.expression(&text, scope, what)?;
                t.waits = node.waits;
                t.shape = Shape::Computed(node);
            }
            (Kind::List, _) => {
                let content = node.content.clone();
                let items = content.into_iter().map(|n| self.template(n, scope, what));
                let items: Vec<Template> = items.collect::<Built<_>>()?;
                t.waits = items.iter().any(|t| t.waits);
                let constants = items.iter().map(Template::constant);
                let constants: Option<Vec<&Value>> = constants.collect();
                t.shape = match constants {
                    Some(all) => {
                        let list = Value::list(all.into_iter().cloned().collect());
                        Shape::Fixed(list.or_else(|why| self.refuse_at(n, &reason(why)))?)
                    }
                    None => Shape::List(items),
                };
            }
            _ => {
                let (mut keys, mut items) = (Vec::new(), Vec::new());
                for (key, item) in self.pairs(n) {
                    let name = &self.nodes[key];
                    keys.push(if in_braces(&name.value).is_none() {
                        Template::fixed(Value::text(&name.value))
                    } else if name.tag != "!!str" {
                        return self.refuse_at(key, "the key of a map must be a text");
                    } else {
                        self.template(key, scope, what)?
                    });
                    items.push(self.template(item, scope, what)?);
                }
                t.waits = keys.iter().chain(&items).any(|t| t.waits);
                let members = keys.iter().zip(&items).map(|(key, item)| {
                    let Value::Text(name) = key.constant()? else {
                        return None;
                    };
                    Some((name.as_ref().to_owned(), item.constant()?.clone()))
                });
                let members: Option<BTreeMap<String, Value>> = members.collect();
                t.shape = match members {
                    Some(all) => {
                        let map = Value::map(all);
                        Shape::Fixed(map.or_else(|why| self.refuse_at(n, &reason(why)))?)
                    }
                    None => Shape::Map(keys, items),
                };
            }
        }
        Ok(t)
    }

    /// Reads a constant with the types of YAML 1.2. A date is a text.
    fn scalar(&self, n: usize) -> Built<Value> {
        let node = &self.nodes[n];
        let wrong = |what: &str| {
            let text = first(&node.value, 40);
            self.refuse_at(n, &format!("{text} is not {what}"))
        };
        let plain = resolve(&node.value);
        match (node.tag.as_str(), plain) {
            ("!!null", _) => Ok(Value::Null),
            ("!!bool", Plain::Bool(b)) => Ok(Value::Bool(b)),
            ("!!bool", _) => wrong("a boolean"),
            ("!!int", Plain::Int(i)) => Ok(Value::Int(i)),
            ("!!int", _) => wrong("an integer of 64 bits"),
            ("!!float", Plain::Double(f)) => match finite(f) {
                Ok(v) => Ok(v),
                Err(_) => self.refuse_at(n, "the double must be finite"),
            },
            ("!!float", Plain::Int(i)) => Ok(Value::Double(i as f64)),
            ("!!float", _) => wrong("a double"),
            ("!!str" | "!!timestamp", _) => Ok(Value::text(&node.value)),
            (tag, _) => {
                let tag = first(tag, 64);
                let text = format!("the simulator does not read the YAML tag {tag}");
                self.refuse_at(n, &text)
            }
        }
    }
}

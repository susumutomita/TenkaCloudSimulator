//! Builds the steps of a source.
use super::{
    super::{
        expression::{self, Callee, Node, What, valid_name},
        value::{Value, quoted},
        yaml::Kind,
    },
    Act, Assignment, At, Attempt, Block, Builder, Built, Call, Check, Condition, Inside, Loop,
    MAX_LEVELS, Retry, Scope, Shape, Step, Template, Ways,
    template::{arity, in_braces},
};
use std::collections::BTreeSet;

const MAX_ASSIGNMENTS: usize = 50;
const MAX_CONDITIONS: usize = 50;
const MAX_BRANCHES: usize = 10;

/// The members of which a step has one, with the ones that go with it.
const ACTIONS: &[(&str, &[&str])] = &[
    ("assign", &["assign", "next"]),
    ("call", &["call", "args", "result", "next"]),
    ("switch", &["switch", "next"]),
    ("for", &["for", "next"]),
    ("parallel", &["parallel", "next"]),
    ("try", &["try", "retry", "except", "next"]),
    ("raise", &["raise", "next"]),
    ("return", &["return", "next"]),
];

impl Builder {
    /// Builds a list of steps as a block of its own.
    pub fn list(&mut self, n: usize, mut at: At) -> Built<Block> {
        let labels = self.block(at.block);
        at.block = Some(labels);
        let mut steps = Vec::new();
        self.fill(n, at, labels, &mut steps)?;
        Ok(Block { steps, labels })
    }

    /// Adds the steps of a list to a block.
    fn fill(&mut self, n: usize, at: At, labels: usize, steps: &mut Vec<Step>) -> Built<()> {
        let node = &self.nodes[n];
        if node.kind != Kind::List || node.content.is_empty() {
            return self.refuse_at(n, "steps must be a list with at least one step");
        }
        for item in node.content.clone() {
            let node = &self.nodes[item];
            let (Kind::Map, [key, body]) = (node.kind, &node.content[..]) else {
                return self.refuse_at(item, "a step must be a map with its name as the only key");
            };
            let (line, body, name) = (node.line, *body, self.nodes[*key].value.clone());
            if name.is_empty()
                || name.len() > 256
                || ["end", "break", "continue"].contains(&name.as_str())
            {
                let name = quoted(&name, 64);
                return self.refuse_at(item, &format!("{name} is not a valid name of a step"));
            }
            if !self.steps.insert(name.clone()) {
                let name = quoted(&name, 64);
                let text = format!("the step name {name} is there twice in the workflow");
                return self.refuse_at(item, &text);
            }
            self.now = name.as_str().into();
            self.labels[labels].insert(name.clone(), steps.len());
            // The steps in a step share the variables and the jumps of the
            // block around it.
            let Some(inner) = self.member(body, "steps") else {
                steps.push(self.action(body, &name, &name, at)?);
                continue;
            };
            let parts = self.members(body, "the step", &["steps", "next"])?;
            self.fill(inner, at, labels, steps)?;
            self.now = name.as_str().into();
            steps.push(Step {
                next: self.next(parts.get("next"), at)?,
                entry: name.clone(),
                name,
                line,
                act: Act::Nothing,
            });
        }
        Ok(())
    }

    /// Returns a map without one of its members.
    fn without(&mut self, n: usize, name: &str) -> usize {
        let pairs = self.pairs(n).into_iter();
        let others = pairs.filter(|(key, _)| self.nodes[*key].value != name);
        let content = others.flat_map(|(key, v)| [key, v]).collect();
        let node = &self.nodes[n];
        let rest = super::yaml::Node {
            kind: node.kind,
            tag: node.tag.clone(),
            value: String::new(),
            anchor: None,
            line: node.line,
            column: node.column,
            content,
        };
        self.nodes.push(rest);
        self.nodes.len() - 1
    }

    /// Reads a jump. It is checked when all steps are known.
    fn next(&mut self, n: Option<usize>, at: At) -> Built<Option<String>> {
        let Some(n) = n else {
            return Ok(None);
        };
        let target = self.nodes[n].value.clone();
        if self.nodes[n].kind != Kind::Scalar || target.is_empty() {
            return self.refuse_at(n, "next must be the name of a step");
        }
        let why = match (target.as_str(), at.inside) {
            ("break" | "continue", Inside::Nothing) => {
                format!("next: {target} stands outside of a loop")
            }
            ("break", Inside::Parallel) => "next: break cannot leave a parallel step; next: continue ends one iteration or branch".into(),
            ("break" | "continue", _) => return Ok(Some(target)),
            ("end", _) if at.levels > 0 => {
                "next: end cannot stand in a parallel step".into()
            }
            ("end", _) => return Ok(Some(target)),
            _ => {
                self.check_later(Check::Jump(at.block, target.clone()));
                return Ok(Some(target));
            }
        };
        self.refuse(why)
    }

    /// Builds what a step, a condition, a try or a branch does.
    fn action(&mut self, n: usize, name: &str, entry: &str, at: At) -> Built<Step> {
        if self.nodes[n].kind != Kind::Map {
            return self.refuse_at(n, "a step must be a map with what it does");
        }
        let mut kind = "";
        let mut known: &[&str] = &["next"];
        for (key, _) in self.pairs(n) {
            let found = ACTIONS.iter().find(|(k, _)| *k == self.nodes[key].value);
            let Some((name, members)) = found else {
                continue;
            };
            if !kind.is_empty() {
                let text = format!("a step has either {kind} or {name}");
                return self.refuse_at(n, &text);
            }
            (kind, known) = (name, members);
        }
        let parts = self.members(n, "the step", known)?;
        let next = self.next(parts.get("next"), at)?;
        let act = match parts.get(kind) {
            None if next.is_none() => {
                return self.refuse_at(
                    n,
                    "a step must have one of assign, call, for, parallel, raise, return, steps, switch, try or next",
                );
            }
            None => Act::Goto,
            Some(body) => match kind {
                "assign" => Act::Assign(self.assign(body, at)?),
                "call" => self.call(body, parts.get("args"), parts.get("result"), at)?,
                "switch" => Act::Switch(self.choose(body, name, at)?),
                "for" => Act::For(self.iterate(body, at, Inside::Loop, BTreeSet::new())?),
                "parallel" => self.parallel(body, at)?,
                "try" => {
                    let (retry, except) = (parts.get("retry"), parts.get("except"));
                    Act::Try(Box::new(self.attempt(body, retry, except, name, at)?))
                }
                "raise" => Act::Raise(self.template(body, Some(at.scope), "raise value")?),
                _ if at.levels > 0 => {
                    return self.refuse("return cannot stand in a parallel step".into());
                }
                _ => Act::Return(self.template(body, Some(at.scope), "return value")?),
            },
        };
        Ok(Step {
            name: name.into(),
            entry: entry.into(),
            line: self.nodes[n].line,
            next,
            act,
        })
    }

    /// Builds the steps of a try, an except, a condition or a branch, which are
    /// a list under steps or one step without a name.
    fn inner(&mut self, n: usize, name: &str, entry: &str, mut at: At) -> Built<Block> {
        if let Some(list) = self.member(n, "steps") {
            self.members(n, "a list of steps", &["steps"])?;
            return self.list(list, at);
        }
        let labels = self.block(at.block);
        at.block = Some(labels);
        let steps = vec![self.action(n, name, entry, at)?];
        Ok(Block { steps, labels })
    }

    fn assign(&mut self, n: usize, at: At) -> Built<Vec<Assignment>> {
        let node = &self.nodes[n];
        if node.kind != Kind::List || !(1..=MAX_ASSIGNMENTS).contains(&node.content.len()) {
            let text = format!("assign must be a list of 1 to {MAX_ASSIGNMENTS} assignments");
            return self.refuse_at(n, &text);
        }
        let mut all = Vec::new();
        for item in node.content.clone() {
            let (Kind::Map, [key, v]) = (self.nodes[item].kind, &self.nodes[item].content[..])
            else {
                return self.refuse_at(item, "an assignment must be a map with one variable");
            };
            let (key, v) = (*key, *v);
            let name = self.nodes[key].value.clone();
            let (target, path) = if valid_name(&name) {
                (self.declare(key, at.scope, "assign")?, Vec::new())
            } else {
                let mut node = self.expression(&name, at.scope, "assign target")?;
                let mut path = Vec::new();
                let target = loop {
                    let key = match node.what {
                        What::Variable(_, target) if !path.is_empty() => break Some(target),
                        What::Field(name) => {
                            Some(Node::new(What::Literal(Value::text(&name)), Vec::new()))
                        }
                        What::Index => node.args.pop(),
                        _ => None,
                    };
                    let (Some(key), Some(from)) = (key, node.args.pop()) else {
                        break None;
                    };
                    path.push(key);
                    node = from;
                };
                let Some(target) = target else {
                    let text = format!(
                        "{} is not a variable or an element of one",
                        quoted(&name, 64)
                    );
                    return self.refuse_at(key, &text);
                };
                path.reverse();
                self.check_later(Check::Shared(target));
                (target, path)
            };
            all.push(Assignment {
                target,
                path,
                value: self.template(v, Some(at.scope), "assign value")?,
            });
        }
        Ok(all)
    }

    fn choose(&mut self, n: usize, name: &str, at: At) -> Built<Vec<Condition>> {
        let node = &self.nodes[n];
        if node.kind != Kind::List || !(1..=MAX_CONDITIONS).contains(&node.content.len()) {
            let text = format!("switch must be a list of 1 to {MAX_CONDITIONS} conditions");
            return self.refuse_at(n, &text);
        }
        let mut all = Vec::new();
        for (i, item) in node.content.clone().into_iter().enumerate() {
            let Some(when) = self.member(item, "condition") else {
                return self.refuse_at(item, "an element of switch must be a map with a condition");
            };
            let when = self.template(when, Some(at.scope), "condition")?;
            let mut rest = self.without(item, "condition");
            let mut next = None;
            if self.member(rest, "steps").is_some() {
                next = self.next(self.member(rest, "next"), at)?;
                rest = self.without(rest, "next");
            }
            let mut body = None;
            if !self.nodes[rest].content.is_empty() {
                let entry = format!("{name}.condition{}", i + 1);
                body = Some(self.inner(rest, name, &entry, at)?);
                self.now = name.into();
            }
            all.push(Condition { when, body, next });
        }
        Ok(all)
    }

    /// Builds a loop. Its variables live in a scope of their own.
    fn iterate(
        &mut self,
        n: usize,
        at: At,
        inside: Inside,
        shared: BTreeSet<String>,
    ) -> Built<Loop> {
        let known = ["value", "index", "in", "range", "steps"];
        let parts = self.members(n, "the loop", &known)?;
        let (list, range) = (parts.get("in"), parts.get("range"));
        let (Some(value), Some(steps), Some(over)) =
            (parts.get("value"), parts.get("steps"), list.xor(range))
        else {
            return self.refuse_at(n, "for must have a value, steps and either in or range");
        };
        if parts.get("index").is_some() && list.is_none() {
            return self.refuse_at(n, "a loop over a range has no index");
        }
        let scope = self.scope(Scope {
            outer: Some(at.scope),
            parallel: inside == Inside::Parallel,
            shared,
            ..Scope::default()
        });
        let value = self.declare(value, scope, "the value of the loop")?;
        let index = match parts.get("index") {
            Some(index) => Some(self.declare(index, scope, "the index of the loop")?),
            None => None,
        };
        let what = if range.is_some() {
            "loop range"
        } else {
            "loop list"
        };
        Ok(Loop {
            value,
            index,
            over: self.template(over, Some(at.scope), what)?,
            is_range: range.is_some(),
            body: self.list(
                steps,
                At {
                    scope,
                    block: None,
                    inside,
                    levels: at.levels,
                },
            )?,
        })
    }

    fn parallel(&mut self, n: usize, mut at: At) -> Built<Act> {
        let known = [
            "shared",
            "concurrency_limit",
            "exception_policy",
            "branches",
            "for",
        ];
        let parts = self.members(n, "the parallel step", &known)?;
        at.levels += 1;
        if at.levels > MAX_LEVELS {
            return self.refuse(format!(
                "parallel steps stand at most {MAX_LEVELS} deep in one another"
            ));
        }
        if let Some(policy) = parts.get("exception_policy")
            && self.nodes[policy].value != "continueAll"
        {
            return self.refuse_at(policy, "exception_policy must be continueAll");
        }
        let limit = match parts.get("concurrency_limit") {
            Some(limit) => Some(self.template(limit, Some(at.scope), "concurrency_limit")?),
            None => None,
        };
        let mut shared = BTreeSet::new();
        if let Some(list) = parts.get("shared") {
            let node = &self.nodes[list];
            let content = node.content.clone();
            let mut named = node.kind == Kind::List;
            for item in content {
                let name = self.nodes[item].value.clone();
                named &= self.nodes[item].kind == Kind::Scalar && valid_name(&name);
                if !named {
                    break;
                }
                self.variable(&name, at.scope, "shared");
                shared.insert(name);
            }
            if !named {
                return self.refuse_at(list, "shared must be a list of variables");
            }
        }
        let branches = match (parts.get("branches"), parts.get("for")) {
            (Some(branches), None) => branches,
            (None, Some(each)) => {
                let all = self.iterate(each, at, Inside::Parallel, shared)?;
                return Ok(Act::Parallel(limit, Ways::Loop(all)));
            }
            _ => {
                return self.refuse_at(n, "parallel must have either branches or for");
            }
        };
        let outer = at.scope;
        at.block = None;
        at.inside = Inside::Parallel;
        let node = &self.nodes[branches];
        if node.kind != Kind::List || !(2..=MAX_BRANCHES).contains(&node.content.len()) {
            let text = format!("branches must be a list of 2 to {MAX_BRANCHES} branches");
            return self.refuse_at(branches, &text);
        }
        let mut all = Vec::new();
        for item in node.content.clone() {
            let named = match (self.nodes[item].kind, &self.nodes[item].content[..]) {
                (Kind::Map, [key, body]) => Some((self.nodes[*key].value.clone(), *body)),
                _ => None,
            };
            let free = |(name, _): &(String, usize)| {
                !name.is_empty() && !self.steps.contains(name.as_str())
            };
            let Some((name, body)) = named.filter(free) else {
                return self.refuse_at(
                    item,
                    "a branch must be a map with its name, which no other step has, as the only key",
                );
            };
            self.steps.insert(name.clone());
            at.scope = self.scope(Scope {
                outer: Some(outer),
                parallel: true,
                shared: shared.clone(),
                ..Scope::default()
            });
            let block = self.inner(body, &name, &format!("{name}.step"), at)?;
            all.push((name, block));
        }
        Ok(Act::Parallel(limit, Ways::Branches(all)))
    }

    fn attempt(
        &mut self,
        body: usize,
        again: Option<usize>,
        caught: Option<usize>,
        name: &str,
        mut at: At,
    ) -> Built<Attempt> {
        if again.or(caught).is_none() {
            return self.refuse_at(body, "try must have retry, except or both");
        }
        if self.member(body, "for").is_some() {
            // As the service has it.
            return self.refuse("loop step name should not be empty".into());
        }
        let body = self.inner(body, name, name, at)?;
        self.now = name.into();
        let retry = match again {
            Some(again) => Some(self.retry(again, at)?),
            None => None,
        };
        let mut except = None;
        if let Some(caught) = caught {
            let Some(variable) = self.member(caught, "as") else {
                return self.refuse_at(caught, "except must have as, the variable of the error");
            };
            at.scope = self.scope(Scope {
                outer: Some(at.scope),
                ..Scope::default()
            });
            let variable = self.declare(variable, at.scope, "as")?;
            let rest = self.without(caught, "as");
            let steps = if self.nodes[rest].content.is_empty() {
                None
            } else {
                Some(self.inner(rest, name, name, at)?)
            };
            except = Some((variable, steps));
        }
        Ok(Attempt {
            body,
            retry,
            except,
        })
    }

    fn retry(&mut self, n: usize, at: At) -> Built<Retry> {
        let fixed = |n| Template::fixed(Value::Int(n));
        let [mut limit, mut delay, mut most] = [5, 1, 60].map(fixed);
        let mut factor = Template::fixed(Value::Double(1.25));
        let mut predicate = n;
        let is_map = self.nodes[n].kind == Kind::Map;
        if is_map {
            let parts = self.members(n, "retry", &["predicate", "max_retries", "backoff"])?;
            let Some(given) = parts.get("predicate") else {
                return self.refuse_at(n, "retry must have a predicate");
            };
            predicate = given;
            let mut values = vec![("max_retries", &mut limit, parts.get("max_retries"))];
            if let Some(wait) = parts.get("backoff") {
                if self.nodes[wait].kind == Kind::Map {
                    let known = ["initial_delay", "max_delay", "multiplier"];
                    let parts = self.members(wait, "backoff", &known)?;
                    let given = |name| parts.get(name);
                    values.push(("initial_delay", &mut delay, given("initial_delay")));
                    values.push(("max_delay", &mut most, given("max_delay")));
                    values.push(("multiplier", &mut factor, given("multiplier")));
                } else if self.nodes[wait].value != "${retry.default_backoff}" {
                    return self
                        .refuse_at(wait, "backoff must be a map or ${retry.default_backoff}");
                }
            }
            for (name, to, given) in values {
                if let Some(given) = given {
                    *to = self.template(given, Some(at.scope), name)?;
                }
            }
        }
        let node = &self.nodes[predicate];
        let text = in_braces(&node.value).filter(|_| node.kind == Kind::Scalar);
        let node = text.and_then(|text| expression::parse(text).ok());
        let Some(mut name) = node.and_then(|node| node.dotted()) else {
            return self.refuse_at(
                predicate,
                "the predicate of retry must be ${name} with the name of a subworkflow or of a function",
            );
        };
        if !is_map {
            name = match name.as_str() {
                "http.default_retry" => "http.default_retry_predicate".into(),
                "http.default_retry_non_idempotent" => {
                    "http.default_retry_predicate_non_idempotent".into()
                }
                _ => {
                    return self.refuse_at(
                        n,
                        "retry must be a map, ${http.default_retry} or ${http.default_retry_non_idempotent}",
                    );
                }
            };
        }
        let predicate = self.called(&name).ok().filter(|callee| match callee {
            Callee::Function(f) => f.is_predicate(),
            Callee::Routine(r) => self.routines[*r].params.len() == 1,
        });
        let Some(predicate) = predicate else {
            return self.refuse(format!(
                "the predicate {} must be a subworkflow with one parameter or a predicate of the standard library",
                quoted(&name, 64)
            ));
        };
        Ok(Retry {
            predicate,
            limit,
            delay,
            most,
            factor,
        })
    }

    fn call(&mut self, n: usize, args: Option<usize>, result: Option<usize>, at: At) -> Built<Act> {
        let name = self.nodes[n].value.clone();
        if self.nodes[n].kind != Kind::Scalar || name.is_empty() {
            return self.refuse_at(n, "call must be the name of a function or a subworkflow");
        }
        let callee = match self.called(&name) {
            Ok(callee) => callee,
            Err(why) => return self.refuse(why),
        };
        match callee {
            Callee::Routine(r) => {
                self.routines[r].callers.insert(self.current);
            }
            Callee::Function(f) => self.routines[self.current].blocks |= f.blocks(),
        }
        let result = match result {
            Some(result) => Some(self.declare(result, at.scope, "result")?),
            None => None,
        };
        let mut given = None;
        let (mut names, mut count): (Vec<&str>, _) = (Vec::new(), 0);
        if let Some(args) = args {
            let t = given.insert(self.template(args, Some(at.scope), "args")?);
            match &t.shape {
                // The arguments are known when it is computed.
                Shape::Computed(_) => {
                    return Ok(Act::Call(
                        Call {
                            name,
                            callee,
                            args: given,
                        },
                        result,
                    ));
                }
                Shape::List(items) => count = items.len(),
                Shape::Map(keys, _) => {
                    for key in keys {
                        let Shape::Fixed(Value::Text(name)) = &key.shape else {
                            return self.refuse_at(
                                args,
                                "the name of an argument cannot be an expression",
                            );
                        };
                        names.push(name);
                    }
                }
                Shape::Fixed(Value::Null) => {}
                Shape::Fixed(Value::List(list)) => count = list.items.len(),
                Shape::Fixed(Value::Map(map)) => {
                    names = map.members.keys().map(String::as_str).collect();
                }
                Shape::Fixed(_) => {
                    return self.refuse_at(args, "args must be a map or a list");
                }
            }
        }
        if let Err(why) = arity(&name, self.parameters(callee), &names, count) {
            return self.refuse(why);
        }
        Ok(Act::Call(
            Call {
                name,
                callee,
                args: given,
            },
            result,
        ))
    }
}

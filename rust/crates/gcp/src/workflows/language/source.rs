//! Builds a program from its source in YAML.
use super::{
    expression::{Callee, Node, valid_name},
    functions::Param,
    value::{Place, Value, quoted},
    yaml::{self, Kind, Nodes},
};
use std::{
    collections::{BTreeMap, BTreeSet},
    rc::Rc,
};

mod steps;
mod template;

pub use template::arity;

const MAX_SOURCE: usize = 128 << 10;
/// Lists and maps in one another.
const MAX_NESTING: usize = 100;
const MAX_PARAMS: usize = 50;
/// Values of the source: fewer than one of MAX_SOURCE can have.
const MAX_NODES: usize = 50_000;
/// Parallel steps in one another.
pub const MAX_LEVELS: usize = 2;

/// A workflow that can run.
#[derive(Debug)]
pub struct Program {
    pub routines: Vec<Routine>,
    pub main: usize,
    /// The places of the steps with a name, for each block.
    pub labels: Vec<BTreeMap<String, usize>>,
    pub variables: Vec<Variable>,
}

#[derive(Debug)]
pub struct Routine {
    pub name: String,
    pub params: Vec<Param>,
    pub body: Block,
}

/// A list of steps. A jump goes to a step of its own block or of one around
/// it, but never out of a loop or a branch.
#[derive(Debug, Default)]
pub struct Block {
    pub steps: Vec<Step>,
    /// Its place in the labels of the program.
    pub labels: usize,
}

#[derive(Debug)]
pub struct Step {
    pub name: String,
    /// The name in the history.
    pub entry: String,
    pub line: i64,
    pub next: Option<String>,
    pub act: Act,
}

#[derive(Debug)]
pub enum Act {
    /// A step that only holds others, which stand before it.
    Nothing,
    Goto,
    Assign(Vec<Assignment>),
    Call(Call, Option<usize>),
    Switch(Vec<Condition>),
    For(Loop),
    Parallel(Option<Template>, Ways),
    Try(Box<Attempt>),
    Raise(Template),
    Return(Template),
}

/// What a parallel step does at once.
#[derive(Debug)]
pub enum Ways {
    Loop(Loop),
    Branches(Vec<(String, Block)>),
}

#[derive(Debug)]
pub struct Assignment {
    pub target: usize,
    /// From the variable to the element that changes.
    pub path: Vec<Node>,
    pub value: Template,
}
#[derive(Debug)]
pub struct Call {
    pub name: String,
    pub callee: Callee,
    pub args: Option<Template>,
}
#[derive(Debug)]
pub struct Condition {
    pub when: Template,
    pub body: Option<Block>,
    pub next: Option<String>,
}
#[derive(Debug)]
pub struct Loop {
    pub value: usize,
    pub index: Option<usize>,
    /// A list, or the first and the last number.
    pub over: Template,
    pub is_range: bool,
    pub body: Block,
}
#[derive(Debug)]
pub struct Attempt {
    pub body: Block,
    pub retry: Option<Retry>,
    /// The variable of the error, and the steps.
    pub except: Option<(usize, Option<Block>)>,
}
#[derive(Debug)]
pub struct Retry {
    pub predicate: Callee,
    pub limit: Template,
    pub delay: Template,
    pub most: Template,
    pub factor: Template,
}

/// A use of a variable.
#[derive(Debug)]
pub struct Variable {
    pub name: String,
    scope: usize,
    /// How many scopes outside of its own the variable lives.
    pub hops: usize,
}

/// A value in the source.
#[derive(Debug)]
pub struct Template {
    pub at: Place,
    pub shape: Shape,
    /// A routine is called in it.
    pub waits: bool,
}
#[derive(Debug)]
pub enum Shape {
    Fixed(Value),
    Computed(Node),
    List(Vec<Template>),
    /// The keys and the values of a map.
    Map(Vec<Template>, Vec<Template>),
}

/// What the build of a part returns. The text of an error is for its author.
type Built<T> = Result<T, String>;

/// Where a variable lives: a routine, a loop, a branch or an except.
#[derive(Default)]
struct Scope {
    outer: Option<usize>,
    assigned: BTreeSet<String>,
    parallel: bool,
    shared: BTreeSet<String>,
}

/// Where a step stands.
#[derive(Clone, Copy)]
struct At {
    scope: usize,
    block: Option<usize>,
    inside: Inside,
    /// Of parallel steps around it.
    levels: usize,
}
/// The innermost loop.
#[derive(Clone, Copy, PartialEq)]
enum Inside {
    Nothing,
    Loop,
    Parallel,
}

/// What needs all variables, steps and routines.
enum Check {
    /// A jump from a block finds its step.
    Jump(Option<usize>, String),
    /// A variable has a value somewhere. The text says what uses it.
    Known(usize, &'static str),
    /// A variable that is written in a parallel step is shared.
    Shared(usize),
    /// An expression calls nothing that waits.
    Quick(Callee, &'static str, String),
}

/// What is known of a routine only while the program is built.
#[derive(Default)]
struct Draft {
    params: Vec<Param>,
    /// It waits or writes, or it calls one that does. No expression may call
    /// it.
    blocks: bool,
    callers: BTreeSet<usize>,
}

struct Builder {
    nodes: Nodes,
    names: BTreeMap<String, usize>,
    routines: Vec<Draft>,
    labels: Vec<BTreeMap<String, usize>>,
    /// The blocks around the ones of labels.
    outer: Vec<Option<usize>>,
    scopes: Vec<Scope>,
    variables: Vec<Variable>,
    checks: Vec<(Rc<str>, Check)>,
    /// The step that is being built.
    now: Rc<str>,
    current: usize,
    /// The names of the steps of the routine.
    steps: BTreeSet<String>,
}

fn refusal(step: &str, text: &str) -> String {
    if step.is_empty() {
        return format!("failed to build: {text}");
    }
    format!("failed to build: error in step {step}: {text}")
}

/// Compiles the source of a workflow. Its limits are checked on the way: the
/// bytes first, then the nodes and their depth, and then each expression.
pub fn build(source: &str) -> Built<Program> {
    if source.len() > MAX_SOURCE {
        let text = format!("the source is larger than {MAX_SOURCE} bytes");
        return Err(refusal("", &text));
    }
    let nodes = yaml::read(source).map_err(|text| refusal("", &text))?;
    let mut b = Builder {
        nodes,
        names: BTreeMap::new(),
        routines: Vec::new(),
        labels: Vec::new(),
        outer: Vec::new(),
        scopes: Vec::new(),
        variables: Vec::new(),
        checks: Vec::new(),
        now: "".into(),
        current: 0,
        steps: BTreeSet::new(),
    };
    b.count(0, 0)?;
    let bodies = b.file()?;
    b.spread();
    b.check()?;
    let names: BTreeMap<usize, String> = b.names.into_iter().map(|(n, i)| (i, n)).collect();
    let routines = b.routines.into_iter().zip(names.into_values()).zip(bodies);
    let routines: Vec<Routine> = routines
        .map(|((draft, name), body)| Routine {
            name,
            params: draft.params,
            body,
        })
        .collect();
    Ok(Program {
        main: routines.iter().position(|r| r.name == "main").unwrap_or(0),
        routines,
        labels: b.labels,
        variables: b.variables,
    })
}

/// The members of a map that are known by their names.
struct Parts(Vec<(String, usize)>);
impl Parts {
    fn get(&self, name: &str) -> Option<usize> {
        self.0.iter().find(|(n, _)| n == name).map(|(_, at)| *at)
    }
}

impl Builder {
    fn refuse<T>(&self, text: String) -> Built<T> {
        Err(refusal(&self.now, &text))
    }
    fn refuse_at<T>(&self, n: usize, text: &str) -> Built<T> {
        self.refuse(format!("line {}: {text}", self.nodes[n].line))
    }
    fn check_later(&mut self, check: Check) {
        self.checks.push((self.now.clone(), check));
    }

    /// Bounds what the rest of the build walks. An alias would let a short
    /// source stand for a very large one.
    fn count(&self, n: usize, depth: usize) -> Built<()> {
        // The list has each value after the ones before it in the source.
        if n >= MAX_NODES {
            return self.refuse(format!(
                "the simulator reads at most {MAX_NODES} values of a source"
            ));
        }
        if depth > MAX_NESTING {
            return self.refuse(format!(
                "the simulator reads at most {MAX_NESTING} lists and maps in one another"
            ));
        }
        let node = &self.nodes[n];
        if node.kind == Kind::Alias || node.anchor.is_some() {
            return self.refuse_at(n, "the simulator does not read YAML anchors and aliases");
        }
        if node.kind == Kind::Map {
            let mut seen = BTreeSet::new();
            for key in node.content.iter().step_by(2) {
                let name = &self.nodes[*key];
                if name.kind != Kind::Scalar {
                    return self.refuse_at(*key, "the key of a map must be a text");
                }
                if !seen.insert(&name.value) {
                    let name = quoted(&name.value, 64);
                    return self.refuse_at(*key, &format!("the key {name} is there twice"));
                }
            }
        }
        for child in &node.content {
            self.count(*child, depth + 1)?;
        }
        Ok(())
    }

    /// The keys and values of a map.
    fn pairs(&self, n: usize) -> Vec<(usize, usize)> {
        let content = self.nodes[n].content.as_chunks().0;
        content.iter().map(|[key, v]| (*key, *v)).collect()
    }
    /// The members of a map, all of which known must name.
    fn members(&self, n: usize, what: &str, known: &[&str]) -> Built<Parts> {
        if self.nodes[n].kind != Kind::Map {
            return self.refuse_at(n, &format!("{what} must be a map"));
        }
        let mut found = Vec::new();
        for (key, v) in self.pairs(n) {
            let name = &self.nodes[key].value;
            if !known.contains(&name.as_str()) {
                let (name, known) = (quoted(name, 64), known.join(", "));
                let text = format!("unexpected {name} in {what}; it takes {known}");
                return self.refuse_at(key, &text);
            }
            found.push((name.clone(), v));
        }
        Ok(Parts(found))
    }
    fn member(&self, n: usize, name: &str) -> Option<usize> {
        if self.nodes[n].kind != Kind::Map {
            return None;
        }
        let pairs = self.nodes[n].content.as_chunks().0;
        let found = pairs.iter().find(|[key, _]| self.nodes[*key].value == name);
        found.map(|[_, v]| *v)
    }

    /// Builds the routines of a source, and returns their steps in their order.
    fn file(&mut self) -> Built<Vec<Block>> {
        match self.nodes[0].kind {
            Kind::List => {
                self.names.insert("main".into(), 0);
                self.routines.push(Draft::default());
                return Ok(vec![self.routine(0, 0)?]);
            }
            Kind::Map => {}
            _ => {
                return self.refuse(
                    "the source must be a list of steps, or a map with main and its subworkflows"
                        .into(),
                );
            }
        }
        let parts = self.pairs(0);
        for (key, _) in &parts {
            let name = &self.nodes[*key].value;
            if !valid_name(name) {
                let name = quoted(name, 64);
                return self.refuse_at(
                    *key,
                    &format!("{name} is not a valid name of a subworkflow"),
                );
            }
            self.names.insert(name.clone(), self.routines.len());
            self.routines.push(Draft::default());
        }
        if !self.names.contains_key("main") {
            return self.refuse("the main workflow is missing".into());
        }
        // A call is checked against the parameters of a routine that may come
        // later.
        let mut steps = Vec::new();
        for (r, (key, v)) in parts.into_iter().enumerate() {
            let name = self.nodes[key].value.clone();
            let parts = self.members(v, &format!("the workflow {name}"), &["params", "steps"])?;
            let Some(list) = parts.get("steps") else {
                return self.refuse(format!("the workflow {name} has no steps"));
            };
            steps.push(list);
            if let Some(params) = parts.get("params") {
                self.params(r, &name, params)?;
            }
        }
        let each = steps.into_iter().enumerate();
        each.map(|(r, list)| self.routine(r, list)).collect()
    }

    fn params(&mut self, r: usize, routine: &str, n: usize) -> Built<()> {
        if self.nodes[n].kind != Kind::List {
            return self.refuse_at(n, "params must be a list");
        }
        let mut params: Vec<Param> = Vec::new();
        for item in self.nodes[n].content.clone() {
            let (mut key, mut fallback) = (item, None);
            if let (Kind::Map, [name, v]) = (self.nodes[item].kind, &self.nodes[item].content[..]) {
                key = *name;
                fallback = Some(self.constant(*v, "the default of a parameter")?);
            }
            let name = self.nodes[key].value.clone();
            if self.nodes[key].kind != Kind::Scalar
                || !valid_name(&name)
                || params.iter().any(|p| p.name == name)
            {
                return self.refuse_at(
                    item,
                    "a parameter must be a name that is there once, with or without a default",
                );
            }
            if params.len() == MAX_PARAMS {
                let text =
                    format!("the simulator takes at most {MAX_PARAMS} parameters of a subworkflow");
                return self.refuse_at(item, &text);
            }
            params.push(Param { name, fallback });
        }
        if routine == "main" && params.len() > 1 {
            return self.refuse(
                "the main workflow takes one parameter, the argument of the execution".into(),
            );
        }
        self.routines[r].params = params;
        Ok(())
    }

    fn routine(&mut self, r: usize, steps: usize) -> Built<Block> {
        let names = self.routines[r].params.iter().map(|p| p.name.clone());
        let scope = self.scope(Scope {
            assigned: names.collect(),
            ..Scope::default()
        });
        self.current = r;
        self.steps.clear();
        self.now = "".into();
        self.list(
            steps,
            At {
                scope,
                block: None,
                inside: Inside::Nothing,
                levels: 0,
            },
        )
    }
    fn scope(&mut self, scope: Scope) -> usize {
        self.scopes.push(scope);
        self.scopes.len() - 1
    }
    fn block(&mut self, outer: Option<usize>) -> usize {
        self.labels.push(BTreeMap::new());
        self.outer.push(outer);
        self.labels.len() - 1
    }

    /// Marks the routines that call one which waits or writes.
    fn spread(&mut self) {
        let mut open: Vec<usize> = (0..self.routines.len())
            .filter(|r| self.routines[*r].blocks)
            .collect();
        while let Some(r) = open.pop() {
            for caller in self.routines[r].callers.clone() {
                if !self.routines[caller].blocks {
                    self.routines[caller].blocks = true;
                    open.push(caller);
                }
            }
        }
    }

    /// Checks what had to wait for the rest, and finds the scopes of the
    /// variables.
    fn check(&mut self) -> Built<()> {
        for (step, check) in std::mem::take(&mut self.checks) {
            let text = match check {
                Check::Jump(mut block, target) => loop {
                    let Some(at) = block else {
                        break Some(format!(
                            "next: no step {} is in the list of this step or in one around it; a jump cannot enter or leave a loop or a branch",
                            quoted(&target, 64)
                        ));
                    };
                    if self.labels[at].contains_key(&target) {
                        break None;
                    }
                    block = self.outer[at];
                },
                Check::Known(v, what) => match self.owner(&self.variables[v]) {
                    Some(hops) => {
                        self.variables[v].hops = hops;
                        None
                    }
                    None => Some(format!(
                        "error evaluating {what}: symbol '{}' is neither a variable nor a sub-workflow name",
                        super::value::first(&self.variables[v].name, 64)
                    )),
                },
                Check::Shared(v) => {
                    let v = &self.variables[v];
                    let mut scope = Some(v.scope);
                    let mut way = (0..v.hops).map_while(|_| {
                        let s = &self.scopes[scope?];
                        scope = s.outer;
                        Some(s)
                    });
                    way.any(|s| s.parallel && !s.shared.contains(&v.name)).then(|| {
                        format!(
                            "variable '{}' is assigned in a parallel step and must be in its shared list",
                            v.name
                        )
                    })
                }
                Check::Quick(callee, what, name) => match callee {
                    Callee::Function(f) => f.blocks(),
                    Callee::Routine(r) => self.routines[r].blocks,
                }
                .then(|| {
                    format!(
                        "error evaluating {what}: {name} waits or writes, so only a call step can call it"
                    )
                }),
            };
            if let Some(text) = text {
                return Err(refusal(&step, &text));
            }
        }
        Ok(())
    }
    /// How far outside the outermost scope is that assigns a variable: one of a
    /// scope is the same in every scope inside.
    fn owner(&self, v: &Variable) -> Option<usize> {
        let (mut scope, mut depth, mut found) = (Some(v.scope), 0, None);
        while let Some(at) = scope {
            if self.scopes[at].assigned.contains(&v.name) {
                found = Some(depth);
            }
            scope = self.scopes[at].outer;
            depth += 1;
        }
        found
    }
}

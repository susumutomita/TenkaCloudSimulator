//! Deterministic expression values and shared work limits. The enclosing
//! adapter supplies cancellation and deadline checks, never a request function.
use super::{Dialect, Node, Value, excerpt};
use alloc::{
    collections::BTreeMap,
    format,
    string::{String, ToString},
    sync::Arc,
    vec::Vec,
};

// A lambda can reuse the same input in many result positions. Keep these
// immutable and cheap to bind. Cache depth so repeated reductions cannot
// create an arbitrarily deep value before the next budgeted traversal.
#[derive(Debug, Clone, PartialEq)]
pub struct Shared<T> {
    value: Arc<T>,
    depth: usize,
}
impl<T> core::ops::Deref for Shared<T> {
    type Target = T;
    fn deref(&self) -> &T {
        &self.value
    }
}
impl<T: Clone> Shared<T> {
    fn owned(self) -> T {
        Arc::unwrap_or_clone(self.value)
    }
}

#[derive(Debug, Clone, PartialEq)]
pub enum Data {
    Null,
    Boolean(bool),
    Integer(i64),
    Decimal(f64),
    Text(Arc<str>),
    Array(Shared<Vec<Data>>),
    Object(Shared<BTreeMap<String, Data>>),
    /// An expression that the host evaluates later. No function takes it.
    Deferred(usize),
}
use Data::*;

#[path = "collections.rs"]
mod collections;
#[path = "date.rs"]
mod date;
pub use date::DeploymentTime;
#[path = "formatting.rs"]
mod formatting;
#[path = "lambda.rs"]
mod lambda;
#[path = "networks.rs"]
mod networks;
#[path = "text.rs"]
mod text;
pub use text::upper;
#[path = "uri.rs"]
mod uri;

fn same_name(a: &str, b: &str) -> bool {
    let fold = |c: char| unicode_case_mapping::case_folded(c).map_or(c as u32, |v| v.get());
    a.chars().map(fold).eq(b.chars().map(fold))
}

/// Pure conversions supplied by the expression adapter. The evaluator charges
/// source bytes and rendered values, and the adapter visits each decoded node.
pub trait ValueConversions {
    fn read(
        &self,
        text: &str,
        visit: &mut dyn FnMut() -> Result<(), String>,
    ) -> Result<Data, String>;
    fn render(&self, value: &Data) -> Result<String, String>;
    /// The functions that need a codec or a hash of their texts.
    fn text(&self, name: &str, args: &[&str]) -> Result<String, String>;
}

/// How a function of the host is called.
pub struct Signature {
    pub least: usize,
    /// None accepts any number of arguments.
    pub most: Option<usize>,
    /// Its errors stand for themselves, without the name of the function.
    pub plain: bool,
}

/// The functions that read the state of the caller. They take precedence over
/// those of the language.
pub trait Host {
    fn signature(&self, name: &str) -> Option<Signature>;
    /// `shown` is the first argument as an error may repeat it. The host may
    /// evaluate other expressions with the same budget.
    fn call(
        &mut self,
        budget: &mut Budget<'_>,
        name: &str,
        args: Vec<Data>,
        shown: &str,
    ) -> Result<Data, String>;
}

/// The language without functions of a host.
struct Alone;
impl Host for Alone {
    fn signature(&self, _: &str) -> Option<Signature> {
        None
    }
    fn call(&mut self, _: &mut Budget<'_>, _: &str, _: Vec<Data>, _: &str) -> Result<Data, String> {
        Ok(Null)
    }
}

impl Data {
    fn depth(&self) -> usize {
        match self {
            Array(a) => a.depth,
            Object(m) => m.depth,
            _ => 0,
        }
    }
    pub fn array(items: Vec<Data>) -> Self {
        let depth = items.iter().map(Self::depth).max().map_or(0, |d| d + 1);
        Array(Shared {
            value: Arc::new(items),
            depth,
        })
    }
    pub fn object(map: BTreeMap<String, Data>) -> Self {
        let depth = map.values().map(Self::depth).max().map_or(0, |d| d + 1);
        Object(Shared {
            value: Arc::new(map),
            depth,
        })
    }

    /// A member by its exact name, or else by its name without case.
    pub fn member(&self, name: &str) -> Option<&Self> {
        let Object(map) = self else { return None };
        map.get(name)
            .or_else(|| map.iter().find(|(k, _)| same_name(k, name)).map(|(_, v)| v))
    }

    fn convert(&self, name: &str) -> Result<Self, String> {
        let target = match name {
            "bool" => {
                match self {
                    Boolean(v) => return Ok(Boolean(*v)),
                    Integer(n) => return Ok(Boolean(*n != 0)),
                    Text(s) if s.as_ref() == "1" || s.eq_ignore_ascii_case("true") => {
                        return Ok(Boolean(true));
                    }
                    Text(s) if s.as_ref() == "0" || s.eq_ignore_ascii_case("false") => {
                        return Ok(Boolean(false));
                    }
                    _ => {}
                }
                "a boolean"
            }
            "int" => {
                match self {
                    Integer(n) => return Ok(Integer(*n)),
                    Decimal(n) if n.abs() < 9_007_199_254_740_992.0 => {
                        return Ok(Integer(*n as i64));
                    }
                    Text(s) => {
                        if let Ok(n) = excerpt(s).trim().parse() {
                            return Ok(Integer(n));
                        }
                    }
                    _ => {}
                }
                "an integer"
            }
            _ => {
                if let Some(n) = self.number() {
                    return Ok(Decimal(n));
                }
                if let Text(s) = self
                    && s.len() <= 64
                    && let Ok(n) = s.trim().parse::<f64>()
                    && n.is_finite()
                {
                    return Ok(Decimal(n));
                }
                "a number"
            }
        };
        Err(format!("{} cannot be converted to {target}.", self.kind()))
    }

    fn integer_arg(&self) -> Result<i64, String> {
        self.index()
            .ok_or_else(|| format!("expected an integer, got {}.", self.kind()))
    }

    fn text_arg(&self) -> Result<&str, String> {
        match self {
            Text(s) => Ok(s),
            v => Err(format!("expected a string, got {}.", v.kind())),
        }
    }

    fn kind(&self) -> &'static str {
        match self {
            Null => "a null value",
            Boolean(_) => "a boolean",
            Integer(_) => "an integer",
            Decimal(_) => "a number",
            Text(_) => "a string",
            Array(_) => "an array",
            Object(_) => "an object",
            Deferred(_) => "an unsupported value",
        }
    }
    fn number(&self) -> Option<f64> {
        match self {
            Integer(n) => Some(*n as f64),
            Decimal(n) => Some(*n),
            _ => None,
        }
    }
    fn index(&self) -> Option<i64> {
        match self {
            Integer(n) => Some(*n),
            Decimal(n) if n.abs() < 9_007_199_254_740_992.0 && *n == (*n as i64) as f64 => {
                Some(*n as i64)
            }
            _ => None,
        }
    }
}

/// How deep evaluations nest. A chain of variables that each nest to the
/// limit of the syntax would otherwise use up the stack of a thread.
const NESTED: usize = 256;

pub struct Budget<'a> {
    deployment_time: Option<DeploymentTime>,
    conversions: Option<&'a dyn ValueConversions>,
    bindings: Vec<(Arc<str>, Data)>,
    literals: alloc::collections::BTreeSet<Arc<str>>,
    copies: Option<(&'a str, &'a BTreeMap<Arc<str>, i64>)>,
    steps: usize,
    text: usize,
    ticks: u8,
    nested: usize,
    spent: Option<String>,
    check: &'a mut dyn FnMut() -> Result<(), String>,
}

impl<'a> Budget<'a> {
    /// Check on the first charge and every 64 charges thereafter, as in Go.
    pub fn new(
        steps: usize,
        text: usize,
        check: &'a mut dyn FnMut() -> Result<(), String>,
    ) -> Self {
        Self {
            deployment_time: None,
            conversions: None,
            bindings: Vec::new(),
            literals: Default::default(),
            copies: None,
            steps,
            text,
            ticks: 0,
            nested: 0,
            spent: None,
            check,
        }
    }

    pub fn with_deployment_time(mut self, context: DeploymentTime) -> Self {
        self.deployment_time = Some(context);
        self
    }

    pub fn with_conversions(mut self, conversions: &'a dyn ValueConversions) -> Self {
        self.conversions = Some(conversions);
        self
    }

    /// Install only the active loop name and its enclosing zero-based indices.
    /// As in ARM, the caller supplies the names in lower case.
    pub fn with_copies(mut self, active: &'a str, copies: &'a BTreeMap<Arc<str>, i64>) -> Self {
        self.copies = Some((active, copies));
        self
    }

    pub fn spent(&self) -> Option<&str> {
        self.spent.as_deref()
    }

    fn end(&mut self, error: String) -> String {
        self.spent = Some(error.clone());
        error
    }

    /// Evaluate what belongs to the current value one level deeper.
    pub fn deeper<T, E: From<String>>(
        &mut self,
        run: impl FnOnce(&mut Self) -> Result<T, E>,
    ) -> Result<T, E> {
        if self.nested == NESTED {
            let error =
                format!("The expressions refer to each other in more than {NESTED} levels.");
            return Err(self.end(error).into());
        }
        self.nested += 1;
        let result = run(self);
        self.nested -= 1;
        result
    }

    pub fn step(&mut self, count: usize) -> Result<(), String> {
        if let Some(error) = &self.spent {
            return Err(error.clone());
        }
        self.steps = self.steps.checked_sub(count).ok_or_else(|| {
            self.end("The expressions need more evaluation steps than the simulator allows.".into())
        })?;
        if self.ticks == 0 {
            (self.check)().map_err(|e| self.end(e))?;
        }
        self.ticks = (self.ticks + 1) % 64;
        Ok(())
    }

    pub fn grow(&mut self, bytes: usize) -> Result<(), String> {
        self.step(0)?;
        self.text = self.text.checked_sub(bytes).ok_or_else(|| {
            self.end("The expressions produce more text than the simulator allows.".into())
        })?;
        Ok(())
    }

    pub fn measure(&mut self, value: &Data) -> Result<(), String> {
        self.measure_at(value, 0)
    }

    fn measure_at(&mut self, value: &Data, depth: usize) -> Result<(), String> {
        self.step(1)?;
        if depth > 64 {
            return Err(
                self.end("The expressions produce a value that nests more than 64 levels.".into())
            );
        }
        match value {
            Text(s) => self.grow(s.len())?,
            Array(items) => {
                for item in items.iter() {
                    self.measure_at(item, depth + 1)?;
                }
            }
            Object(items) => {
                for (name, item) in items.iter() {
                    self.grow(name.len())?;
                    self.measure_at(item, depth + 1)?;
                }
            }
            _ => {}
        }
        Ok(())
    }

    fn property<'b>(
        &mut self,
        object: &'b BTreeMap<String, Data>,
        key: &str,
    ) -> Result<Option<&'b str>, String> {
        if let Some((name, _)) = object.get_key_value(key) {
            return Ok(Some(name));
        }
        self.step(1 + object.len() / 8)?;

        Ok(object
            .keys()
            .find(|k| same_name(k, key))
            .map(String::as_str))
    }

    pub fn equal(&mut self, a: &Data, b: &Data) -> Result<bool, String> {
        self.step(1)?;
        match (a, b) {
            (Array(x), Array(y)) if x.len() == y.len() => {
                for (l, r) in x.iter().zip(y.iter()) {
                    if !self.equal(l, r)? {
                        return Ok(false);
                    }
                }
                Ok(true)
            }
            (Object(x), Object(y)) if x.len() == y.len() => {
                for (name, v) in x.iter() {
                    let Some(k) = self.property(y, name)? else {
                        return Ok(false);
                    };
                    if !self.equal(v, &y[k])? {
                        return Ok(false);
                    }
                }
                Ok(true)
            }
            (Text(x), Text(y)) if x.len() == y.len() => {
                self.step(x.len() / 256)?;
                Ok(x == y)
            }
            (Integer(x), Integer(y)) => Ok(x == y),
            (Null, Null) => Ok(true),
            (Boolean(x), Boolean(y)) => Ok(x == y),
            _ => Ok(matches!((a.number(),b.number()),(Some(x),Some(y)) if x==y)),
        }
    }

    pub fn eval(&mut self, node: &Node, dialect: Dialect) -> Result<Data, String> {
        self.eval_with(node, dialect, &mut Alone)
    }

    /// Evaluate with the functions of a host.
    pub fn eval_with(
        &mut self,
        node: &Node,
        dialect: Dialect,
        host: &mut dyn Host,
    ) -> Result<Data, String> {
        self.step(1)?;
        let mut data = match &node.value {
            Value::Integer(n) => Integer(*n),
            Value::Decimal(n) => Decimal(*n),
            Value::Boolean(b) => Boolean(*b),
            Value::Text(s) if !self.bindings.is_empty() => {
                let literal = if let Some(text) = self.literals.get(s.as_str()) {
                    text.clone()
                } else {
                    let text: Arc<str> = Arc::from(s.as_str());
                    self.literals.insert(text.clone());
                    text
                };
                Text(literal)
            }
            Value::Text(s) => Text(Arc::from(s.as_str())),
            Value::Null => Null,
            Value::Call { name, args } => self.deeper(|b| b.call(name, args, dialect, host))?,
        };
        if data.depth() > 64 {
            return Err(
                self.end("The expressions produce a value that nests more than 64 levels.".into())
            );
        }
        for access in &node.path {
            let key = self.eval_with(&access.key, dialect, host)?;
            let shown = access.key.shown();
            data = self.member(data, key, &shown, access.safe)?;
        }
        Ok(data)
    }

    fn member(&mut self, data: Data, key: Data, shown: &str, safe: bool) -> Result<Data, String> {
        let item = match &data {
            Object(map) => {
                let Text(name) = key else {
                    return Err(format!(
                        "An object property is read by its name, not by {}.",
                        key.kind()
                    ));
                };
                self.property(map, &name)?.and_then(|k| map.get(k).cloned())
            }
            Array(items) => {
                let n = key.index().ok_or_else(|| {
                    format!(
                        "An array element is read by an integer index, not by {}.",
                        key.kind()
                    )
                })?;
                usize::try_from(n)
                    .ok()
                    .filter(|&i| i < items.len())
                    .map(|i| items[i].clone())
            }
            Null if safe => None,
            _ => {
                return Err(format!(
                    "The property '{shown}' cannot be read from {}.",
                    data.kind()
                ));
            }
        };
        Ok(match item {
            Some(v) => v,
            None if safe => Null,
            None if matches!(data, Object(_)) => {
                return Err(format!(
                    "The language expression property '{shown}' doesn't exist."
                ));
            }
            None => {
                return Err(format!(
                    "The language expression property array index '{shown}' is out of bounds."
                ));
            }
        })
    }

    fn condition(
        &mut self,
        n: &Node,
        dialect: Dialect,
        host: &mut dyn Host,
    ) -> Result<bool, String> {
        match self.eval_with(n, dialect, host)? {
            Boolean(b) => Ok(b),
            other => Err(format!(
                "The template function expects a boolean condition, got {}.",
                other.kind()
            )),
        }
    }

    fn values(
        &mut self,
        args: &[Node],
        dialect: Dialect,
        host: &mut dyn Host,
    ) -> Result<Vec<Data>, String> {
        args.iter()
            .map(|arg| self.eval_with(arg, dialect, host))
            .collect()
    }

    /// Call a function of the host. Its own evaluations do not see the
    /// variables of the lambda functions around this one.
    fn hosted(
        &mut self,
        name: &str,
        signature: &Signature,
        args: &[Node],
        dialect: Dialect,
        host: &mut dyn Host,
    ) -> Result<Data, String> {
        if args.len() < signature.least || signature.most.is_some_and(|most| args.len() > most) {
            return Err(arity(name, args.len()));
        }
        let values = self.values(args, dialect, host)?;
        let shown = args.first().map(Node::shown).unwrap_or_default();
        let bindings = core::mem::take(&mut self.bindings);
        let result = host.call(self, name, values, &shown);
        self.bindings = bindings;
        if signature.plain {
            return result;
        }
        result.map_err(|e| failed(name, e))
    }

    fn call(
        &mut self,
        name: &str,
        args: &[Node],
        dialect: Dialect,
        host: &mut dyn Host,
    ) -> Result<Data, String> {
        if let Some(signature) = host.signature(name) {
            return self.hosted(name, &signature, args, dialect, host);
        }
        let valid = match name {
            "if" => args.len() == 3,
            "and" | "or" | "coalesce" | "concat" | "min" | "max" | "union" | "intersection" => {
                !args.is_empty()
            }
            "format" if dialect == Dialect::Template => args.len() >= 2,
            "datetimefromepoch" | "datetimetoepoch" if dialect == Dialect::Template => {
                args.len() == 1
            }
            "datetimeadd" if dialect == Dialect::Template => (2..=3).contains(&args.len()),
            "utcnow" if dialect == Dialect::Template && self.deployment_time.is_some() => {
                args.len() <= 1
            }
            "lambdavariables" if dialect == Dialect::Template => args.len() == 1,
            "filter" | "map" | "groupby" | "mapvalues" | "sort" if dialect == Dialect::Template => {
                args.len() == 2
            }
            "reduce" if dialect == Dialect::Template => args.len() == 3,
            "toobject" if dialect == Dialect::Template => (2..=3).contains(&args.len()),
            "copyindex" if dialect == Dialect::Template && self.copies.is_some() => args.len() <= 2,
            "tryget" if dialect == Dialect::Template => args.len() >= 2,
            "indexfromend" | "tryindexfromend" if dialect == Dialect::Template => args.len() == 2,
            "int" | "bool" | "float" | "json" | "string" => args.len() == 1,
            "join" | "contains" | "indexof" | "lastindexof" | "split" | "startswith"
            | "endswith" => args.len() == 2,
            "tolower"
            | "toupper"
            | "base64"
            | "base64tostring"
            | "datauri"
            | "datauritostring"
            | "uricomponent"
            | "uricomponenttostring" => args.len() == 1,
            "parsecidr" | "base64tojson" if dialect == Dialect::Template => args.len() == 1,
            "cidrhost" | "uri" if dialect == Dialect::Template => args.len() == 2,
            "cidrsubnet" if dialect == Dialect::Template => args.len() == 3,
            "guid" | "uniquestring" if dialect == Dialect::Template => !args.is_empty(),
            "replace" => args.len() == 3,
            "like" if dialect == Dialect::Template => args.len() == 2,
            "padleft" if dialect == Dialect::Template => (2..=3).contains(&args.len()),
            "distinct" | "items" | "objectkeys" | "shallowmerge"
                if dialect == Dialect::Template =>
            {
                args.len() == 1
            }
            "substring" => (2..=3).contains(&args.len()),
            "length" | "array" | "not" | "empty" | "first" | "last" | "trim" => args.len() == 1,
            "createarray" => true,
            "true" | "false" | "null" if dialect == Dialect::Template => args.is_empty(),
            "createobject" if dialect == Dialect::Template => true,
            "less" | "lessorequals" | "greater" | "greaterorequals" | "skip" | "take" | "range"
            | "equals" | "add" | "sub" | "mul" | "div" | "mod" => args.len() == 2,
            _ => {
                return Err(format!(
                    "The template function '{}' is not valid or is not supported by the simulator.",
                    excerpt(name)
                ));
            }
        };
        if !valid {
            return Err(arity(name, args.len()));
        }
        match name {
            "lambdavariables" => return self.variable(&args[0], host),
            "filter" | "map" | "groupby" | "mapvalues" | "sort" | "reduce" | "toobject" => {
                let result = self.over(name, args, host);
                if self.bindings.is_empty() {
                    self.literals.clear();
                }
                return result;
            }
            "if" => {
                let chosen = if self.condition(&args[0], dialect, host)? {
                    1
                } else {
                    2
                };
                return self.eval_with(&args[chosen], dialect, host);
            }
            "and" | "or" => {
                let stop = name == "or";
                for arg in args {
                    if self.condition(arg, dialect, host)? == stop {
                        return Ok(Boolean(stop));
                    }
                }
                return Ok(Boolean(!stop));
            }
            "coalesce" => {
                for arg in args {
                    let value = self.eval_with(arg, dialect, host)?;
                    if value != Null {
                        return Ok(value);
                    }
                }
                return Ok(Null);
            }
            _ => {}
        }
        let values = self.values(args, dialect, host)?;
        if name == "copyindex"
            && let Some((active, copies)) = self.copies
        {
            copy_index(active, copies, &values)
        } else {
            self.apply(name, values)
        }
        .map_err(|e| failed(name, e))
    }

    fn conversion(&self) -> Result<&'a dyn ValueConversions, String> {
        self.conversions
            .ok_or_else(|| "The expression value adapter is unavailable.".into())
    }

    fn json(&mut self, text: &str) -> Result<Data, String> {
        self.grow(text.len())?;
        self.conversion()?.read(text, &mut || self.step(1))
    }

    fn compare(&mut self, a: &Data, b: &Data) -> Result<core::cmp::Ordering, String> {
        match (a, b) {
            (Text(x), Text(y)) => {
                self.step(x.len().min(y.len()) / 256)?;
                Ok(x.cmp(y))
            }
            // Keep adjacent integers above the exact range of f64 distinct.
            (Integer(x), Integer(y)) => Ok(x.cmp(y)),
            _ => a
                .number()
                .zip(b.number())
                .and_then(|(x, y)| x.partial_cmp(&y))
                .ok_or_else(|| format!("{} cannot be compared with {}.", a.kind(), b.kind())),
        }
    }

    fn extreme(&mut self, name: &str, mut args: Vec<Data>) -> Result<Data, String> {
        if args.len() == 1 && matches!(args[0], Array(_)) {
            args = args.swap_remove(0).into_array()?;
        }
        self.step(args.len())?;
        let preferred = if name == "max" {
            core::cmp::Ordering::Greater
        } else {
            core::cmp::Ordering::Less
        };
        let mut best = None;
        for arg in args {
            if arg.number().is_none() {
                return Err(format!("expected numbers, got {}.", arg.kind()));
            }
            if let Some(current) = &best
                && self.compare(&arg, current)? != preferred
            {
                continue;
            }
            best = Some(arg);
        }
        best.ok_or_else(|| "expected at least one number.".into())
    }

    fn range(&mut self, args: &[Data]) -> Result<Data, String> {
        let start = args[0].integer_arg()?;
        let count = args[1].integer_arg()?;
        if !(0..=10000).contains(&count)
            || i32::try_from(start).is_err()
            || start + count > i64::from(i32::MAX)
        {
            return Err(
                "the count must be 0 to 10000 and the numbers must be 32-bit integers.".into(),
            );
        }
        self.step(count as usize)?;
        Ok(Data::array((start..start + count).map(Integer).collect()))
    }

    fn portion(&mut self, mut value: Data, count: i64, skip: bool) -> Result<Data, String> {
        // Clamp before converting to usize, including on wasm32.
        let cut = |len: usize| count.clamp(0, len as i64) as usize;
        match &mut value {
            Text(text) => {
                self.grow(text.len())?;
                let at = text
                    .char_indices()
                    .nth(cut(text.len()))
                    .map_or(text.len(), |(i, _)| i);
                *text = if skip {
                    Arc::from(&text[at..])
                } else {
                    Arc::from(&text[..at])
                };
            }
            Array(items) => {
                let at = cut(items.len());
                value = Data::array(if skip {
                    items[at..].to_vec()
                } else {
                    items[..at].to_vec()
                });
            }
            v => return Err(format!("expected an array or a string, got {}.", v.kind())),
        }
        Ok(value)
    }

    fn substring(&mut self, args: &[Data]) -> Result<Data, String> {
        let text = args[0].text_arg()?;
        let start = args[1].integer_arg()?;
        self.grow(text.len())?;
        let size = args.get(2).map(Data::integer_arg).transpose()?;
        let len = text.chars().count() as i64;
        if !(0..=len).contains(&start) || size.is_some_and(|n| n < 0 || n > len - start) {
            return Err(
                "the index and length parameters must refer to a location within the string."
                    .into(),
            );
        }
        Ok(Text(
            text.chars()
                .skip(start as usize)
                .take(size.unwrap_or(len - start) as usize)
                .collect::<String>()
                .into(),
        ))
    }

    fn as_text(&mut self, arg: &Data) -> Result<Arc<str>, String> {
        Ok(match arg {
            Null => "".into(),
            Text(s) => s.clone(),
            Boolean(true) => "True".into(),
            Boolean(false) => "False".into(),
            Integer(n) => n.to_string().into(),
            Decimal(n) => decimal_text(*n).into(),
            Array(_) | Object(_) | Deferred(_) => {
                self.measure(arg)?;
                self.conversion()?.render(arg)?.into()
            }
        })
    }

    fn join(&mut self, args: &[Data]) -> Result<Data, String> {
        let Array(items) = &args[0] else {
            return Err(format!("expected an array, got {}.", args[0].kind()));
        };
        let sep = args[1].text_arg()?;
        self.step(items.len())?;
        let mut size = sep.len().saturating_mul(items.len().saturating_sub(1));
        let mut parts = Vec::new();
        for item in items.iter() {
            let s = self.as_text(item)?;
            size = size.saturating_add(s.len());
            parts.push(s);
        }
        self.grow(size)?;
        Ok(Text(parts.join(sep).into()))
    }

    fn contains(&mut self, args: &[Data]) -> Result<Data, String> {
        Ok(Boolean(match &args[0] {
            Array(items) => {
                for item in items.iter() {
                    if self.equal(item, &args[1])? {
                        return Ok(Boolean(true));
                    }
                }
                false
            }
            Object(map) => {
                let k = self.as_text(&args[1])?;
                self.property(map, &k)?.is_some()
            }
            Text(s) => {
                let needle = self.as_text(&args[1])?;
                self.grow(s.len())?;
                self.step(1 + s.len().saturating_add(needle.len()) / 64)?;
                s.contains(needle.as_ref())
            }
            v => {
                return Err(format!(
                    "expected an array, an object or a string, got {}.",
                    v.kind()
                ));
            }
        }))
    }

    fn apply(&mut self, name: &str, mut args: Vec<Data>) -> Result<Data, String> {
        match name {
            "format" => self.composite(&args),
            "datetimefromepoch" | "datetimetoepoch" | "datetimeadd" | "utcnow" => {
                self.date(name, &args)
            }
            "less" | "lessorequals" | "greater" | "greaterorequals" => {
                let order = self.compare(&args[0], &args[1])?;
                Ok(Boolean(match name {
                    "less" => order.is_lt(),
                    "lessorequals" => order.is_le(),
                    "greater" => order.is_gt(),
                    _ => order.is_ge(),
                }))
            }
            "max" | "min" => self.extreme(name, args),
            "range" => self.range(&args),
            "empty" => Ok(Boolean(match &args[0] {
                Null => true,
                Text(s) => s.is_empty(),
                Array(v) => v.is_empty(),
                Object(v) => v.is_empty(),
                v => {
                    return Err(format!(
                        "expected an array, an object or a string, got {}.",
                        v.kind()
                    ));
                }
            })),
            "first" | "last" => {
                let last = name == "last";
                match args.swap_remove(0) {
                    Text(s) => Ok(Text(
                        if last {
                            s.chars().next_back()
                        } else {
                            s.chars().next()
                        }
                        .into_iter()
                        .collect::<String>()
                        .into(),
                    )),
                    Array(items) => Ok(if last { items.last() } else { items.first() }
                        .cloned()
                        .unwrap_or(Null)),
                    v => Err(format!("expected an array or a string, got {}.", v.kind())),
                }
            }
            "skip" | "take" => {
                let count = args[1].integer_arg()?;
                self.portion(args.swap_remove(0), count, name == "skip")
            }
            "substring" => self.substring(&args),
            "trim" => {
                let s = args[0].text_arg()?;
                self.grow(s.len())?;
                Ok(Text(s.trim().into()))
            }
            "union" | "intersection" => self.sets(args, name == "intersection"),
            "distinct" | "items" | "objectkeys" | "shallowmerge" => {
                self.members(name, args.swap_remove(0))
            }
            "contains" => self.contains(&args),
            "join" => self.join(&args),
            "indexof" | "lastindexof" => self.find(&args, name == "lastindexof"),
            "split" => self.split(&args),
            "padleft" => self.pad(&args),
            "parsecidr" | "cidrsubnet" | "cidrhost" => networks::networks(name, &args),
            "tolower"
            | "toupper"
            | "startswith"
            | "endswith"
            | "replace"
            | "like"
            | "base64"
            | "base64tostring"
            | "base64tojson"
            | "datauri"
            | "datauritostring"
            | "uricomponent"
            | "uricomponenttostring"
            | "uri"
            | "guid"
            | "uniquestring" => self.texts(name, &args),
            "tryget" => {
                let mut it = args.into_iter();
                let mut value = it.next().unwrap();
                for key in it {
                    if value == Null {
                        break;
                    }
                    value = self.member(value, key, "(computed)", true)?;
                }
                Ok(value)
            }
            "indexfromend" | "tryindexfromend" => {
                let safe = name == "tryindexfromend";
                if safe && args[0] == Null {
                    return Ok(Null);
                }
                let mut items = args.swap_remove(0).into_array()?;
                let len = items.len();
                let from = args[0].integer_arg()?;
                if !(1..=len as i64).contains(&from) {
                    return if safe {
                        Ok(Null)
                    } else {
                        Err("the index is out of bounds.".into())
                    };
                }
                Ok(items.swap_remove(len - from as usize))
            }
            "int" | "bool" | "float" => args[0].convert(name),
            "string" => self.as_text(&args[0]).map(Text),
            "json" => {
                let text = args[0].text_arg()?;
                self.json(text)
            }
            "true" | "false" => Ok(Boolean(name == "true")),
            "null" => Ok(Null),
            "not" => match &args[0] {
                Boolean(v) => Ok(Boolean(!v)),
                v => Err(format!("expected a boolean, got {}.", v.kind())),
            },
            "equals" => Ok(Boolean(self.equal(&args[0], &args[1])?)),
            "array" if matches!(args[0], Array(_)) => Ok(args.swap_remove(0)),
            "array" | "createarray" => Ok(Data::array(args)),
            "createobject" => {
                if !args.len().is_multiple_of(2) {
                    return Err("expected pairs of a name and a value.".into());
                }
                let mut map = BTreeMap::new();
                let mut items = args.into_iter();
                while let (Some(key), Some(value)) = (items.next(), items.next()) {
                    let Text(key) = key else {
                        return Err(format!("expected a string, got {}.", key.kind()));
                    };
                    map.insert(key.to_string(), value);
                }
                Ok(Data::object(map))
            }
            "length" => Ok(Integer(match &args[0] {
                Text(s) => {
                    self.grow(s.len())?;
                    s.chars().count()
                }
                Array(v) => v.len(),
                Object(v) => v.len(),
                v => {
                    return Err(format!(
                        "expected an array, an object or a string, got {}.",
                        v.kind()
                    ));
                }
            } as i64)),
            "concat" if matches!(args[0], Array(_)) => {
                let mut all = Vec::new();
                for arg in args {
                    let Array(items) = arg else {
                        return Err(format!("expected an array, got {}.", arg.kind()));
                    };
                    self.step(items.len())?;
                    all.extend(items.owned());
                }
                Ok(Data::array(all))
            }
            "concat" => {
                let mut parts = Vec::with_capacity(args.len());
                let mut bytes = 0usize;
                for arg in &args {
                    if matches!(arg, Null | Array(_) | Object(_)) {
                        return Err(format!("expected strings or arrays, got {}.", arg.kind()));
                    }
                    let part = self.as_text(arg)?;
                    bytes = bytes.saturating_add(part.len());
                    parts.push(part);
                }
                self.grow(bytes)?;
                Ok(Text(parts.join("").into()))
            }
            _ => arithmetic(name, &args[0], &args[1]),
        }
    }
}

fn arity(name: &str, count: usize) -> String {
    format!("The template function '{name}' does not accept {count} arguments.")
}

fn failed(name: &str, error: String) -> String {
    if error.starts_with("The template function") {
        error
    } else {
        format!("The template function '{name}' failed: {error}")
    }
}

/// The function `copyIndex` in a loop with this name, given the index of
/// each enclosing loop by its name in lower case.
pub fn copy_index(
    active: &str,
    copies: &BTreeMap<Arc<str>, i64>,
    args: &[Data],
) -> Result<Data, String> {
    let named;
    let (key, rest) = match args {
        [Text(name), rest @ ..] => {
            named = text::lower(name);
            (named.as_str(), rest)
        }
        _ => (active, args),
    };
    let offset =
        match rest {
            [] => 0,
            [Integer(n)] if *n >= 0 => *n,
            [_] => return Err(
                "The offset of the template function 'copyIndex' must be a non-negative integer."
                    .into(),
            ),
            _ => {
                return Err(
                    "The template function 'copyIndex' accepts a loop name and an offset.".into(),
                );
            }
        };
    let index = copies.get(key).ok_or(concat!(
        "The template function 'copyIndex' is not expected at this location. ",
        "The function can only be used in a resource with copy specified. ",
        "Please see https://aka.ms/arm-copy for usage details."
    ))?;
    Ok(Integer(index.wrapping_add(offset)))
}

/// Produce the shortest round-tripping digits, choosing the even digit when
/// two shortest representations are equally close. Rust's default shortest
/// display rounds such ties up. Explicit precision rounds them to even.
pub fn decimal_digits(n: f64, scientific: bool) -> String {
    let shortest = if scientific {
        format!("{n:e}")
    } else {
        n.to_string()
    };
    let base = shortest
        .split_once('e')
        .map_or(shortest.as_str(), |(b, _)| b);
    let Some((_, fraction)) = base.split_once('.') else {
        return shortest;
    };
    let precision = fraction.len();
    let rounded = if scientific {
        format!("{n:.precision$e}")
    } else {
        format!("{n:.precision$}")
    };
    if rounded == shortest || rounded.parse::<f64>() == Ok(n) {
        rounded
    } else {
        shortest
    }
}

fn decimal_text(n: f64) -> String {
    if n == 0.0 || (1e-4..1e6).contains(&n.abs()) {
        return decimal_digits(n, false);
    }
    let scientific = decimal_digits(n, true);
    if let Some((base, exponent)) = scientific.split_once('e')
        && let Ok(power) = exponent.parse::<i32>()
    {
        return format!("{base}e{power:+03}");
    }
    scientific
}

fn arithmetic(name: &str, l: &Data, r: &Data) -> Result<Data, String> {
    if let (Integer(a), Integer(b)) = (l, r) {
        return match name {
            "add" => a.checked_add(*b),
            "sub" => a.checked_sub(*b),
            "mul" => a.checked_mul(*b),
            "div" => a.checked_div(*b),
            "mod" if *b == -1 => Some(0),
            "mod" => a.checked_rem(*b),
            _ => None,
        }
        .map(Integer)
        .ok_or_else(|| "the result is undefined or outside the range of integers.".into());
    }
    let (Some(a), Some(b)) = (l.number(), r.number()) else {
        return Err(format!(
            "expected two numbers, got {} and {}.",
            l.kind(),
            r.kind()
        ));
    };
    let n = match name {
        "add" => a + b,
        "sub" => a - b,
        "mul" => a * b,
        "div" => a / b,
        "mod" => a % b,
        _ => unreachable!(),
    };
    if n.is_finite() {
        Ok(Decimal(n))
    } else {
        Err("the result is undefined.".into())
    }
}

#[cfg(test)]
mod tests {
    use super::super::parse;
    use super::*;

    #[test]
    fn lazy_and_checked_evaluation() {
        let mut check = || Ok(());
        let mut b = Budget::new(2000, 10000, &mut check);
        let mut run = |s, d| b.eval(&parse(s, d).unwrap(), d);
        for (input, want) in [
            (
                "concat('prefix','-',5,'it''s')",
                Text("prefix-5it's".into()),
            ),
            ("if(equals(1,1),'yes',div(1,0))", Text("yes".into())),
            (
                "createObject('Items',createArray(3,8)).items[1]",
                Integer(8),
            ),
            ("mod(-9223372036854775808,-1)", Integer(0)),
            ("length('日本語')", Integer(3)),
            ("or(equals(2,2),missing())", Boolean(true)),
        ] {
            assert_eq!(run(input, Dialect::Template), Ok(want));
        }
        assert_eq!(
            run(
                "coalesce(null?.x,createArray(1)?[2],2.5)",
                Dialect::Workflow
            ),
            Ok(Decimal(2.5))
        );
        assert_eq!(
            run("add(9223372036854775807,1)", Dialect::Template).unwrap_err(),
            "The template function 'add' failed: the result is undefined or outside the range of integers."
        );
        assert_eq!(
            run("createObject()[concat('pri','vate')]", Dialect::Template).unwrap_err(),
            "The language expression property '(computed)' doesn't exist."
        );
        assert!(run("1?.x", Dialect::Workflow).is_err());
    }

    #[test]
    fn a_host_adds_functions_outside_of_lambda_variables() {
        struct Outer;
        impl Host for Outer {
            fn signature(&self, name: &str) -> Option<Signature> {
                matches!(name, "named" | "add").then_some(Signature {
                    least: 1,
                    most: Some(1),
                    plain: name == "named",
                })
            }
            fn call(
                &mut self,
                b: &mut Budget<'_>,
                name: &str,
                args: Vec<Data>,
                shown: &str,
            ) -> Result<Data, String> {
                if args[0] == Null {
                    return Err(format!("no {shown}"));
                }
                let inner = parse("lambdaVariables('x')", Dialect::Template)?;
                let hidden = b.eval(&inner, Dialect::Template).is_err();
                Ok(Boolean(hidden && name == "add"))
            }
        }
        let mut check = || Ok(());
        let mut b = Budget::new(1000, 1000, &mut check);
        let d = Dialect::Template;
        for (src, want) in [
            (
                "map(range(0,1),lambda('x',if(add(1),lambdaVariables('x'),9)))[0]",
                Ok(Integer(0)),
            ),
            ("named(null())", Err("no (computed)")),
            (
                "add(null())",
                Err("The template function 'add' failed: no (computed)"),
            ),
            (
                "add(1,2)",
                Err("The template function 'add' does not accept 2 arguments."),
            ),
        ] {
            let got = b.eval_with(&parse(src, d).unwrap(), d, &mut Outer);
            assert_eq!(got, want.map_err(String::from), "{src}");
        }
    }

    #[test]
    fn collections_keep_numeric_precision_and_unicode_boundaries() {
        let mut check = || Ok(());
        let mut b = Budget::new(30000, 1024, &mut check);
        for (src, want) in [
            ("greater(9007199254740993,9007199254740992)", Boolean(true)),
            ("lessOrEquals('aa','ab')", Boolean(true)),
            ("max(skip(range(-4,6),2))", Integer(1)),
            ("first(createArray())", Null),
            ("empty(take('abc',-1))", Boolean(true)),
            ("last(take('京🙂x',2))", Text("🙂".into())),
            ("substring(trim('　é🙂x '),1,1)", Text("🙂".into())),
            ("length(range(-2147483648,10000))", Integer(10000)),
        ] {
            for d in [Dialect::Template, Dialect::Workflow] {
                assert_eq!(b.eval(&parse(src, d).unwrap(), d).unwrap(), want, "{src}");
            }
        }
        let d = Dialect::Workflow;
        assert_eq!(
            b.eval(&parse("min(2.0,2)", d).unwrap(), d),
            Ok(Decimal(2.0))
        );
        let d = Dialect::Template;
        assert_eq!(
            b.eval(&parse("if(true(),empty(null()),false())", d).unwrap(), d),
            Ok(Boolean(true))
        );
        for bad in [
            "range(0,10001)",
            "range(2147483647,1)",
            "range(0,-1)",
            "min(createArray())",
            "less(0,'1')",
            "substring('é',1,1)",
            "substring('a',-9223372036854775808)",
        ] {
            assert!(
                b.eval(&parse(bad, Dialect::Template).unwrap(), Dialect::Template)
                    .is_err(),
                "{bad}"
            );
            assert!(b.spent().is_none());
        }
    }

    #[test]
    fn range_charges_elements_and_substring_charges_input_bytes() {
        for (src, steps, bytes) in [("range(0,10000)", 10003, 0), ("substring('é🙂',0,1)", 4, 6)]
        {
            let n = parse(src, Dialect::Template).unwrap();
            let mut check = || Ok(());
            let mut exact = Budget::new(steps, bytes, &mut check);
            assert!(exact.eval(&n, Dialect::Template).is_ok());
            let mut limited = Budget::new(
                steps - usize::from(bytes == 0),
                bytes.saturating_sub(1),
                &mut check,
            );
            assert!(limited.eval(&n, Dialect::Template).is_err());
            assert!(limited.spent().is_some());
        }
    }

    #[test]
    fn exhaustion_is_sticky_and_cannot_be_hidden_by_safe_access() {
        let mut check = || Ok(());
        let mut b = Budget::new(3, 1, &mut check);
        let input = parse("concat('é')", Dialect::Template).unwrap();
        assert!(b.eval(&input, Dialect::Template).is_err());
        let spent = b.spent().unwrap().to_string();
        assert_eq!(b.measure(&Null), Err(spent));
        let mut b = Budget::new(2, 20, &mut check);
        let n = parse("null?[add(1,2)]", Dialect::Workflow).unwrap();
        assert!(b.eval(&n, Dialect::Workflow).is_err());
        assert!(b.spent().is_some());
        let mut count = 0;
        let mut cancel = || {
            count += 1;
            if count > 1 {
                Err("cancelled".into())
            } else {
                Ok(())
            }
        };
        let mut b = Budget::new(200, 100, &mut cancel);
        for _ in 0..64 {
            b.measure(&Null).unwrap();
        }
        assert_eq!(b.measure(&Null), Err("cancelled".into()));
    }
}

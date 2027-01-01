//! What the steps of a routine do.
use super::{
    super::{
        Entry, Frame,
        expression::{Callee, misplaced, position},
        functions::MAX_SLEEP,
        ground::NODE,
        json,
        source::{
            self, Act, Assignment, Attempt, Block, Call, Condition, Loop, Retry, Routine, Step,
        },
        source::{MAX_LEVELS, Template, arity},
        value::{Fail, Fault, Place, R, Value, WORD, cut, raise, type_error},
    },
    Fork, MAX_ENTRIES, MAX_STEPS, MAX_THREADS, Over, STEP, Signal, Thread, Ways, Work,
    evaluate::{name_of, no_key},
};
use crate::moment::SECOND;
use std::{
    cell::{Cell, RefCell},
    rc::Rc,
};

/// Of routines in one another, with main.
const MAX_CALLS: usize = 20;

/// A step that runs, whose own steps are its children.
struct Begun {
    /// Its place in the history, which has no room for some.
    at: Option<usize>,
    /// The parent of the steps before.
    parent: i64,
}

fn kind(act: &Act) -> &'static str {
    match act {
        Act::Nothing => "",
        Act::Goto => "STEP_GOTO",
        Act::Assign(_) => "STEP_ASSIGN",
        Act::Call(call, _) => match call.callee {
            Callee::Function(_) => "STEP_STD_LIB_CALL",
            Callee::Routine(_) => "STEP_SUBWORKFLOW_CALL",
        },
        Act::Switch(_) => "STEP_SWITCH",
        Act::For(_) => "STEP_FOR",
        Act::Parallel(_, source::Ways::Loop(_)) => "STEP_PARALLEL_FOR",
        Act::Parallel(_, source::Ways::Branches(_)) => "STEP_PARALLEL_BRANCH",
        Act::Try(_) => "STEP_TRY_RETRY_EXCEPT",
        Act::Raise(_) => "STEP_RAISE",
        Act::Return(_) => "STEP_RETURN",
    }
}

fn jump(next: &Option<String>) -> Signal<'_> {
    match next.as_deref() {
        None => Signal::Next,
        Some("end") => Signal::Return(Value::Null),
        Some(name) => Signal::Jump(name),
    }
}

impl<'p> Thread<'p> {
    /// Records a step that starts.
    fn begin(&self, kind: &'static str, name: &'p str) -> R<Begun> {
        let m = &self.m;
        let id = m.steps.get() + 1;
        m.steps.set(id);
        if id > MAX_STEPS {
            return m
                .ground
                .fail(format!("The execution ran more than {MAX_STEPS} steps"));
        }
        m.ground.charge(STEP)?;
        let now = m.ground.clock();
        let id = id as i64;
        let previous = self.last.replace(id);
        let parent = self.parent.replace(id);
        m.current.set((&self.routine.get().name, name));
        let mut entries = m.entries.borrow_mut();
        let has_room = entries.len() < MAX_ENTRIES;
        if has_room {
            entries.push(Entry {
                id,
                parent,
                previous,
                routine: self.routine.get().name.clone(),
                step: name.into(),
                kind: kind.into(),
                state: "STATE_IN_PROGRESS".into(),
                created: now,
                updated: now,
                thread: String::new(),
                progress: String::new(),
                number: 0,
                exception: String::new(),
                changed: true,
            });
        }
        Ok(Begun {
            at: has_room.then(|| entries.len() - 1),
            parent,
        })
    }
    fn change(&self, step: &Begun, change: impl FnOnce(&mut Entry)) {
        let mut entries = self.m.entries.borrow_mut();
        if let Some(entry) = step.at.and_then(|at| entries.get_mut(at)) {
            change(entry);
        }
    }
    /// Records how a step ended.
    fn end<T>(&self, step: Begun, how: R<T>) -> R<T> {
        self.parent.set(step.parent);
        if matches!(how, Err(Fail::Halted)) {
            return how;
        }
        let now = self.m.ground.clock();
        self.change(&step, |entry| {
            entry.updated = now;
            entry.changed = true;
            entry.state = "STATE_SUCCEEDED".into();
            if let Err(Fail::Raised(fault)) = &how {
                entry.state = "STATE_FAILED".into();
                entry.exception = fault.brief();
            }
        });
        how
    }

    /// Runs a routine.
    pub async fn invoke(self: &Rc<Self>, r: &'p Routine, args: Vec<Value>) -> R<Value> {
        if self.calls.get() >= MAX_CALLS {
            return raise(
                &["RecursionError", "RuntimeError"],
                format!("RecursionError: the calls are more than {MAX_CALLS} deep"),
            );
        }
        self.calls.set(self.calls.get() + 1);
        let env = self.enter(None);
        let routine = self.routine.replace(r);
        let how = match self.bind(r, args) {
            Ok(()) => self.call(self.block(&r.body)).await,
            Err(why) => Err(why),
        };
        self.leave(env);
        self.routine.set(routine);
        self.calls.set(self.calls.get() - 1);
        match how {
            Ok(Signal::Return(v)) => Ok(v),
            Ok(_) => Ok(Value::Null),
            Err(why) => {
                if let Fail::Raised(fault) = &why {
                    fault.framed.set(false);
                }
                Err(why)
            }
        }
    }
    /// Gives the parameters of a routine their values.
    fn bind(&self, r: &'p Routine, args: Vec<Value>) -> R<()> {
        self.m.ground.charge(NODE * r.params.len())?;
        let env = self.env.borrow().clone();
        let mut args = args.into_iter();
        for p in &r.params {
            let v = args.next().or_else(|| p.fallback.clone());
            self.store(&env, &p.name, v.unwrap_or(Value::Null))?;
        }
        Ok(())
    }

    /// Runs steps until one of them leaves the block.
    pub fn block(self: &Rc<Self>, b: &'p Block) -> Work<'p, Signal<'p>> {
        let t = self.clone();
        Box::pin(async move {
            let mut at = 0;
            while let Some(s) = b.steps.get(at) {
                let how = match &s.act {
                    Act::Nothing => Signal::Next,
                    act => {
                        let how = match t.begin(kind(act), &s.entry) {
                            Ok(step) => t.end(step, t.perform(s).await),
                            Err(why) => Err(why),
                        };
                        how.inspect_err(|why| t.trace(s, why))?
                    }
                };
                let how = match how {
                    Signal::Next => jump(&s.next),
                    how => how,
                };
                at = match how {
                    Signal::Next => at + 1,
                    Signal::Jump(name) => match t.m.program.labels[b.labels].get(name) {
                        Some(to) => *to,
                        None => return Ok(how),
                    },
                    Signal::Return(_) => return Ok(how),
                };
            }
            Ok(Signal::Next)
        })
    }
    /// Adds the step of a routine in which an error is to its stack trace.
    fn trace(&self, s: &Step, why: &Fail) {
        let Fail::Raised(fault) = why else {
            return;
        };
        if fault.framed.replace(true) {
            return;
        }
        let mut trace = fault.trace.borrow_mut();
        let mut at = Place {
            line: s.line,
            ..Place::default()
        };
        if trace.is_empty() && fault.at.get().line > 0 {
            at = fault.at.get();
        }
        trace.push(Frame {
            step: s.name.clone(),
            routine: self.routine.get().name.clone(),
            line: at.line,
            column: at.column,
            length: at.length,
        });
    }

    /// Does what a step says.
    async fn perform(self: &Rc<Self>, s: &'p Step) -> R<Signal<'p>> {
        match &s.act {
            Act::Nothing | Act::Goto => {}
            Act::Assign(all) => {
                for one in all {
                    self.assign(one).await?;
                }
            }
            Act::Call(call, result) => {
                let args = self.arguments(call).await?;
                let v = self.run(call.callee, args).await?;
                if let Some(result) = result {
                    self.write(*result, v)?;
                }
            }
            Act::Switch(all) => return self.choose(all, &s.name).await,
            Act::For(each) => return self.iterate(each, &s.entry).await,
            Act::Parallel(limit, ways) => {
                self.parallel(limit.as_ref(), ways, &s.entry).await?;
            }
            Act::Try(attempt) => return self.attempt(attempt, &s.entry).await,
            Act::Raise(value) => {
                let v = self.fill(value).await?;
                if !matches!(v, Value::Map(_) | Value::Text(_)) {
                    let kind = v.kind();
                    return type_error(format!(
                        "Only a string or a map can be raised; got: {kind}"
                    ));
                }
                self.m.ground.charge(16 * v.size())?;
                let text = json::encode(&v, "", "")?;
                let text = format!("RuntimeError: {}", cut(&text, 2000));
                let fault = Fault::new(v, text, value.at, false);
                return Err(Fail::Raised(fault.into()));
            }
            Act::Return(value) => return self.fill(value).await.map(Signal::Return),
        }
        Ok(Signal::Next)
    }

    async fn run(self: &Rc<Self>, callee: Callee, args: Vec<Value>) -> R<Value> {
        match callee {
            Callee::Routine(r) => self.invoke(&self.m.program.routines[r], args).await,
            Callee::Function(f) => match f.until(&self.m.ground, &args)? {
                Some(until) => {
                    self.sleep(until).await;
                    Ok(Value::Null)
                }
                None => f.call(&self.m.ground, &args),
            },
        }
    }

    async fn assign(self: &Rc<Self>, a: &'p Assignment) -> R<()> {
        let mut v = self.fill(&a.value).await?;
        if !a.path.is_empty() {
            let mut path = Vec::with_capacity(a.path.len());
            for key in &a.path {
                path.push(self.call(self.evaluate_in_parts(key)).await?);
            }
            v = self.replace(&self.read(a.target)?, &path, v)?;
        }
        self.write(a.target, v)
    }
    /// Returns a copy of a value with another element at a path.
    fn replace(&self, from: &Value, path: &[Value], to: Value) -> R<Value> {
        let Some((key, path)) = path.split_first() else {
            return Ok(to);
        };
        match from {
            Value::List(list) => {
                let at = position(key, list.items.len())?;
                let v = self.replace(&list.items[at], path, to)?;
                self.m.ground.charge(list.items.len() * 4 * WORD)?;
                let mut items = list.items.clone();
                items[at] = v;
                Value::list(items)
            }
            Value::Map(map) => {
                let name = name_of(key)?;
                let inner = match map.members.get(name) {
                    None if !path.is_empty() => return no_key(name),
                    inner => inner.unwrap_or(&Value::Null),
                };
                let v = self.replace(inner, path, to)?;
                self.m.ground.changed(map, |members| {
                    members.insert(name.into(), v);
                    Ok(())
                })
            }
            _ => type_error(format!(
                "Only an element of a list or a map can be assigned; got: {}",
                from.kind()
            )),
        }
    }

    /// Puts the arguments of a call in the order of the parameters.
    async fn arguments(self: &Rc<Self>, call: &'p Call) -> R<Vec<Value>> {
        let params = match call.callee {
            Callee::Function(f) => &f.params,
            Callee::Routine(r) => &self.m.program.routines[r].params,
        };
        let fallbacks = params.iter().map(|p| p.fallback.clone());
        let mut args: Vec<Value> = fallbacks.map(|v| v.unwrap_or(Value::Null)).collect();
        let Some(given) = &call.args else {
            return Ok(args);
        };
        let given = self.fill(given).await?;
        let (mut names, mut items): (Vec<&str>, &[Value]) = (Vec::new(), &[]);
        match &given {
            Value::Null => {}
            Value::List(list) => items = &list.items,
            Value::Map(map) => {
                self.m.ground.charge(16 * given.size())?;
                names = map.members.keys().map(String::as_str).collect();
                for (p, arg) in params.iter().zip(&mut args) {
                    if let Some(v) = map.members.get(&p.name) {
                        *arg = v.clone();
                    }
                }
            }
            v => {
                return type_error(format!(
                    "The arguments of a call must be a map or a list; got: {}",
                    v.kind()
                ));
            }
        }
        if let Err(why) = arity(&call.name, params, &names, items.len()) {
            return type_error(why);
        }
        args[..items.len()].clone_from_slice(items);
        Ok(args)
    }

    async fn choose(self: &Rc<Self>, all: &'p [Condition], name: &'p str) -> R<Signal<'p>> {
        for c in all {
            match self.fill(&c.when).await? {
                Value::Bool(false) => continue,
                Value::Bool(true) => {}
                v => {
                    return type_error(format!(
                        "The condition must be a boolean; got: {}",
                        v.kind()
                    ));
                }
            }
            let step = self.begin("STEP_CONDITION", name)?;
            let how = match &c.body {
                None => Ok(Signal::Next),
                Some(body) => match self.call(self.block(body)).await {
                    Ok(Signal::Next) => Ok(jump(&c.next)),
                    how => how,
                },
            };
            return self.end(step, how);
        }
        Ok(Signal::Next)
    }

    /// The values of a loop and how many they are.
    async fn over(self: &Rc<Self>, l: &'p Loop) -> R<(Over, usize)> {
        let over = self.fill(&l.over).await?;
        if !l.is_range {
            let Value::List(list) = over else {
                return type_error(format!(
                    "A loop runs over a list, such as keys(map) for a map; got: {}",
                    over.kind()
                ));
            };
            let count = list.items.len();
            return Ok((Over::List(list), count));
        }
        let bounds = match &over {
            Value::List(list) => list.items.as_slice(),
            _ => &[],
        };
        let [from, to] = bounds else {
            return type_error("The range of a loop must be a list of two numbers");
        };
        let (Some(first), Some(last)) = (from.double(), to.double()) else {
            return type_error(format!(
                "The range of a loop must be a list of two numbers; got: {} and {}",
                from.kind(),
                to.kind()
            ));
        };
        if last < first {
            return Ok((Over::Integers(0), 0));
        }
        // No loop gets further than MAX_STEPS.
        let count = ((last - first).floor() + 1.0).min((MAX_STEPS + 1) as f64);
        let over = match (from, to) {
            (Value::Int(first), Value::Int(_)) => Over::Integers(*first),
            _ => Over::Doubles(first),
        };
        Ok((over, count as usize))
    }

    /// Runs one iteration in the scope that the caller opened.
    async fn turn(
        self: &Rc<Self>,
        l: &'p Loop,
        name: &'p str,
        i: usize,
        v: Value,
        thread: String,
    ) -> R<Signal<'p>> {
        let step = self.begin("STEP_FOR_ITERATION", name)?;
        self.change(&step, |entry| {
            entry.progress = if thread.is_empty() {
                "PROGRESS_TYPE_FOR".into()
            } else {
                "PROGRESS_TYPE_PARALLEL_FOR".into()
            };
            entry.thread = thread;
            entry.number = i as i64 + 1;
        });
        let index = Value::Int(i as i64);
        let ready = self
            .write(l.value, v)
            .and_then(|()| l.index.map_or(Ok(()), |to| self.write(to, index)));
        let how = match ready {
            Ok(()) => self.call(self.block(&l.body)).await,
            Err(why) => Err(why),
        };
        self.end(step, how)
    }

    async fn iterate(self: &Rc<Self>, l: &'p Loop, name: &'p str) -> R<Signal<'p>> {
        let (over, count) = self.over(l).await?;
        let mut held = self.m.ground.held();
        if let Over::List(list) = &over {
            held.add(list.size())?;
        }
        let env = self.enter_inner();
        let mut how = Ok(Signal::Next);
        for i in 0..count {
            how = self.turn(l, name, i, over.at(i), String::new()).await;
            match how {
                Err(_) | Ok(Signal::Return(_)) => break,
                Ok(Signal::Jump("break")) => {
                    how = Ok(Signal::Next);
                    break;
                }
                Ok(_) => how = Ok(Signal::Next),
            }
        }
        self.leave(env);
        how
    }

    async fn parallel(
        self: &Rc<Self>,
        limit: Option<&'p Template>,
        ways: &'p source::Ways,
        entry: &'p str,
    ) -> R<()> {
        if self.levels.get() >= MAX_LEVELS {
            return raise(
                &["RuntimeError"],
                format!("Parallel steps run at most {MAX_LEVELS} deep in one another"),
            );
        }
        let mut most = MAX_THREADS;
        if let Some(limit) = limit {
            let Value::Int(n @ 1..) = self.fill(limit).await? else {
                return type_error("The concurrency_limit must be a positive integer");
            };
            most = most.min(usize::try_from(n).unwrap_or(most));
        }
        let mut held = self.m.ground.held();
        let (ways, count) = match ways {
            source::Ways::Branches(all) => (Ways::Branches(all), all.len()),
            source::Ways::Loop(l) => {
                let (over, count) = self.over(l).await?;
                if let Over::List(list) = &over {
                    held.add(list.size())?;
                }
                (Ways::Loop(l, over), count)
            }
        };
        if count == 0 {
            return Ok(());
        }
        let fork = Rc::new(Fork {
            parent: self.clone(),
            entry,
            ways,
            count,
            next: Cell::new(0),
            running: Cell::new(0),
            limit: most,
            failures: RefCell::default(),
            truncated: Cell::new(false),
        });
        // A thread that waits for its own does not count.
        let counts = usize::from(self.levels.get() > 0);
        let active = &self.m.active;
        active.set(active.get() - counts);
        self.m.forks.borrow_mut().push(fork.clone());
        self.park().await;
        active.set(active.get() + counts);
        fork.end()
    }
    /// Runs the branch or the iteration of this thread.
    pub async fn branch(self: &Rc<Self>) -> R<()> {
        let Some((fork, i)) = &self.fork else {
            return misplaced();
        };
        self.levels.set(self.levels.get() + 1);
        let env = self.enter_inner();
        let how = match &fork.ways {
            Ways::Loop(l, over) => {
                let v = over.at(*i);
                self.turn(l, fork.entry, *i, v, i.to_string()).await
            }
            Ways::Branches(all) => {
                let (name, body) = &all[*i];
                match self.begin("STEP_PARALLEL_BRANCH_ENTRY", name) {
                    Ok(step) => {
                        self.change(&step, |entry| {
                            entry.thread = i.to_string();
                            entry.progress = "PROGRESS_TYPE_PARALLEL_BRANCH".into();
                        });
                        self.end(step, self.call(self.block(body)).await)
                    }
                    Err(why) => Err(why),
                }
            }
        };
        self.leave(env);
        how.map(|_| ())
    }

    /// Runs a try, again after a wait while its retry says so, and then its
    /// except.
    async fn attempt(self: &Rc<Self>, a: &'p Attempt, entry: &'p str) -> R<Signal<'p>> {
        let (mut delay, mut most, mut factor) = (0.0, 0.0, 0.0);
        for tries in 0.. {
            let step = self.begin("STEP_TRY", entry)?;
            let how = self.end(step, self.call(self.block(&a.body)).await);
            let fault = match &how {
                Err(Fail::Raised(fault)) if !fault.last => fault.clone(),
                _ => return how,
            };
            if let Some(retry) = &a.retry
                && self.retries(retry, tries, &fault.payload).await?
            {
                let step = self.begin("STEP_RETRY", entry)?;
                let ready = if tries == 0 {
                    self.backoff(retry).await
                } else {
                    Ok((delay, most, factor))
                };
                let waited = match ready {
                    Ok(ready) => {
                        (delay, most, factor) = ready;
                        let wait = f64::min(delay, most);
                        delay = wait * factor;
                        let wait = wait.min(MAX_SLEEP as f64) * SECOND as f64;
                        self.sleep(self.m.ground.now.get() + wait as i128).await;
                        Ok(())
                    }
                    Err(why) => Err(why),
                };
                self.end(step, waited)?;
                continue;
            }
            let Some((caught, body)) = &a.except else {
                return how;
            };
            let step = self.begin("STEP_EXCEPT", entry)?;
            let env = self.enter_inner();
            let how = match (self.write(*caught, fault.payload.clone()), body) {
                (Err(why), _) => Err(why),
                (Ok(()), None) => Ok(Signal::Next),
                (Ok(()), Some(body)) => self.call(self.block(body)).await,
            };
            self.leave(env);
            return self.end(step, how);
        }
        Ok(Signal::Next)
    }
    /// Asks the predicate of a retry about an error.
    async fn retries(self: &Rc<Self>, r: &'p Retry, tries: i64, payload: &Value) -> R<bool> {
        let Value::Int(most @ 0..) = self.fill(&r.limit).await? else {
            return type_error("The max_retries must be an integer that is not negative");
        };
        if tries >= most {
            return Ok(false);
        }
        match self.run(r.predicate, vec![payload.clone()]).await? {
            Value::Bool(yes) => Ok(yes),
            v => type_error(format!(
                "The predicate of retry must return a boolean; got: {}",
                v.kind()
            )),
        }
    }
    /// The first wait, the longest one, and how each grows from the last.
    async fn backoff(self: &Rc<Self>, r: &'p Retry) -> R<(f64, f64, f64)> {
        let mut all = [0.0; 3];
        let given = [
            ("initial_delay", &r.delay),
            ("max_delay", &r.most),
            ("multiplier", &r.factor),
        ];
        for ((name, from), to) in given.into_iter().zip(&mut all) {
            match self.fill(from).await?.double() {
                Some(n) if n >= 0.0 => *to = n,
                _ => {
                    return type_error(format!("The {name} must be a number that is not negative"));
                }
            }
        }
        Ok((all[0], all[1], all[2]))
    }
}

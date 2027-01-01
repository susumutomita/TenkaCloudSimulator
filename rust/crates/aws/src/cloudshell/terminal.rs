//! A shell lives for the environment's lifetime, independently of any one
//! console page. Each attached page has its own cursor and authorization.
use super::{CloudShell, Error, Result, Visit};
use std::{
    collections::{BTreeMap, VecDeque},
    io,
    sync::{Arc, Mutex},
};
use tenka_sim_guest::{
    qga::Context,
    session::{Driver, MAX_PAYLOAD},
};
use tokio::sync::watch;
#[cfg(test)]
mod tests;

const SCROLLBACK: usize = 256 << 10;

#[derive(Default)]
struct State {
    buffer: VecDeque<u8>,
    end: usize,
    over: bool,
    pages: BTreeMap<u64, usize>,
    sequence: u64,
}

impl State {
    fn start(&self) -> usize {
        self.end - self.buffer.len()
    }
    fn behind(&self) -> bool {
        self.pages
            .values()
            .any(|next| self.end - next > SCROLLBACK / 2)
    }
    fn push(&mut self, data: Vec<u8>) -> Option<()> {
        self.end = self.end.checked_add(data.len())?;
        self.buffer.extend(data);
        let start = self.start();
        let mut keep = self.end.saturating_sub(SCROLLBACK).max(start);
        for cursor in self.pages.values() {
            keep = keep.min(*cursor);
        }
        self.buffer.drain(..keep - start);
        Some(())
    }
    fn register(&mut self) -> Option<u64> {
        let id = self.sequence.checked_add(1)?;
        self.sequence = id;
        let mut next = self.start().max(self.end.saturating_sub(SCROLLBACK));
        if next > 0
            && let Some(index) = self
                .buffer
                .range(next - self.start()..)
                .position(|b| *b == b'\n')
        {
            next += index + 1;
        }
        self.pages.insert(id, next);
        Some(id)
    }
    fn take(&mut self, id: u64, limit: usize) -> Option<Vec<u8>> {
        let start = self.start();
        let cursor = self.pages.get_mut(&id)?;
        let offset = *cursor - start;
        let count = limit.min(self.end - *cursor);
        *cursor += count;
        Some(self.buffer.range(offset..offset + count).copied().collect())
    }
}

pub(super) struct Terminal {
    driver: Arc<Driver>,
    state: Mutex<State>,
    changed: watch::Sender<()>,
}

impl Terminal {
    fn new(ctx: &Context, driver: Arc<Driver>) -> Result<Arc<Self>> {
        let Ok(runtime) = tokio::runtime::Handle::try_current() else {
            driver.revoke();
            return Err(Error::NotRunning);
        };
        let terminal = Arc::new(Self {
            driver,
            state: Mutex::default(),
            changed: watch::channel(()).0,
        });
        runtime.spawn(terminal.clone().pump(ctx.clone()));
        Ok(terminal)
    }

    pub(super) fn readers(&self) -> usize {
        self.state.lock().unwrap().pages.len()
    }
    fn ended(&self) -> bool {
        self.state.lock().unwrap().over
    }

    async fn pump(self: Arc<Self>, ctx: Context) {
        let mut changed = self.changed.subscribe();
        loop {
            if self.state.lock().unwrap().behind() {
                tokio::select! {
                    _=changed.changed()=>continue,
                    _=ctx.cancelled()=>break,
                }
            }
            let Ok(Some(data)) = self.driver.next(&ctx).await else {
                break;
            };
            if self.state.lock().unwrap().push(data).is_none() {
                break;
            }
            self.changed.send_replace(());
        }
        self.state.lock().unwrap().over = true;
        self.changed.send_replace(());
        self.driver.revoke();
    }

    fn subscribe(
        self: &Arc<Self>,
        ctx: &Context,
        authorize: impl Fn(&Context) -> Result<()> + Send + Sync + 'static,
        touch: impl Fn() + Send + Sync + 'static,
    ) -> Result<Channel> {
        let id = self
            .state
            .lock()
            .unwrap()
            .register()
            .ok_or(Error::NotRunning)?;
        Ok(Channel {
            terminal: self.clone(),
            ctx: ctx.clone(),
            id,
            authorize: Box::new(authorize),
            touch: Box::new(touch),
        })
    }
}

impl CloudShell {
    pub async fn attach(
        &self,
        ctx: &Context,
        visit: &Visit,
        rows: u16,
        cols: u16,
    ) -> Result<Channel> {
        // Authorize and locate the caller's environment before the opening
        // gate. Check its running state again after any competing opener.
        let env = self.attaching(ctx, visit)?;
        let _gate = env.opening.lock().await;
        let (previous, machine) = env.running()?;
        let terminal = if let Some(current) = previous.filter(|t| !t.ended()) {
            current.driver.resize(rows, cols).await?;
            current
        } else {
            let driver = machine.open(&env.lifetime, rows, cols).await?;
            let terminal = Terminal::new(&env.lifetime, driver)?;
            if let Err(error) = env.install(terminal.clone()) {
                terminal.driver.revoke();
                return Err(error);
            }
            terminal
        };
        let page = env.clone();
        let visit = visit.clone();
        terminal.subscribe(
            ctx,
            move |ctx| visit.authorize(ctx, &["cloudshell:CreateSession"]),
            move || page.touch(),
        )
    }
}

type Check = dyn Fn(&Context) -> Result<()> + Send + Sync;
pub struct Channel {
    terminal: Arc<Terminal>,
    ctx: Context,
    id: u64,
    authorize: Box<Check>,
    touch: Box<dyn Fn() + Send + Sync>,
}

impl Channel {
    fn check(&self) -> Result<()> {
        self.ctx.check()?;
        (self.authorize)(&self.ctx)
    }
    pub async fn input(&self, data: &[u8]) -> Result<()> {
        self.check()?;
        (self.touch)();
        self.terminal.driver.input(data).await?;
        Ok(())
    }
    pub async fn resize(&self, rows: u16, cols: u16) -> Result<()> {
        self.check()?;
        self.terminal.driver.resize(rows, cols).await?;
        Ok(())
    }

    /// Initial history, consumed before sending ready to the newly attached page.
    pub fn shown(&self) -> Vec<u8> {
        let data = self
            .terminal
            .state
            .lock()
            .unwrap()
            .take(self.id, usize::MAX);
        self.terminal.changed.send_replace(());
        data.unwrap_or_default()
    }
    pub async fn next(&self) -> Result<Option<Vec<u8>>> {
        let t = &self.terminal;
        let mut changed = t.changed.subscribe();
        loop {
            let (data, over) = {
                let mut state = t.state.lock().unwrap();
                let data = state.take(self.id, MAX_PAYLOAD).ok_or_else(|| {
                    Error::Other(io::Error::from(io::ErrorKind::BrokenPipe).into())
                })?;
                (data, state.over)
            };
            if !data.is_empty() {
                t.changed.send_replace(());
                self.check()?;
                return Ok(Some(data));
            }
            if over {
                return Ok(None);
            }
            tokio::select! {
                _=changed.changed()=>{},
                _=self.ctx.cancelled()=>self.ctx.check()?,
            }
        }
    }

    /// Detach this reader only. Other pages and the machine continue.
    pub fn close(&self) {
        let open = self
            .terminal
            .state
            .lock()
            .unwrap()
            .pages
            .remove(&self.id)
            .is_some();
        self.terminal.changed.send_replace(());
        if open {
            (self.touch)();
        }
    }
}
impl Drop for Channel {
    fn drop(&mut self) {
        self.close();
    }
}

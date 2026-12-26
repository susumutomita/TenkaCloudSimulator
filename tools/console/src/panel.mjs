import {useEffect, useRef, useState} from 'react';
import {pause} from './use-reading.mjs';

const start = {items: [], index: 0, tokens: [undefined], more: false, known: false, loading: true, error: null};

// Pages reads a list one page at a time. read(token, signal) returns the items
// of a page and the token of the next one, if there is one. Another read ends
// the one before it, so a late answer never replaces a newer one. A failure
// keeps the page that is shown. While live(items) says that something on the
// page still changes, that page is read again after a pause.
export class Pages {
  constructor(read, onChange, live = () => false, wait = pause) {
    Object.assign(this, {read, onChange, live, wait, state: start});
  }

  set(change) {
    this.state = {...this.state, ...change};
    this.onChange(this.state);
  }

  async show(index = 0, again = false) {
    this.dispose();
    const own = this.own = new AbortController(), tokens = this.state.tokens.slice(0, index + 1);
    if (!again) this.set({loading: true, error: null});
    let more;
    try {
      const {items, next} = await this.read(tokens[index], own.signal);
      if (own.signal.aborted) return;
      more = this.live(items);
      this.set({items, index, tokens: [...tokens, next], more: next !== undefined, known: true, loading: false, error: null});
    } catch (error) {
      if (own.signal.aborted) return;
      more = this.live(this.state.items);
      this.set({loading: false, error});
    }
    if (more) this.timer = setTimeout(() => this.show(this.state.index, true), this.wait);
  }

  dispose() {
    this.own?.abort();
    clearTimeout(this.timer);
  }
}

// usePages shows the first page of the list that key names. Another key starts
// anew, and an empty one reads nothing.
export function usePages(key, read, live = () => false) {
  const [state, setState] = useState({key, value: start}), latest = useRef(), pages = useRef(null);
  latest.current = {read, live};
  useEffect(() => {
    if (!key) return undefined;
    const own = pages.current = new Pages((token, signal) => latest.current.read(token, signal), value => setState({key, value}), items => latest.current.live(items));
    own.show();
    return () => own.dispose();
  }, [key]);
  const value = state.key === key ? state.value : start;
  return {...value, show: index => pages.current?.show(index), reload: () => pages.current?.show(value.index)};
}

// useWrite sends one change at a time. lock() returns the function that ends
// the lock of the page, or null while another change has it. The result of the
// change is a message for the reader.
export function useWrite(lock) {
  const [message, setMessage] = useState(null), pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  async function run(work, done, after) {
    const release = pending.current ? null : lock();
    if (!release) return;
    const own = pending.current = new AbortController();
    setMessage(null);
    try {
      const answer = await work(own.signal);
      if (own.signal.aborted) return;
      setMessage({type: 'success', text: done});
      after?.(answer);
    } catch (error) {
      if (!own.signal.aborted) setMessage({type: 'error', text: error.message});
    } finally {
      pending.current = null;
      release();
    }
  }
  return {message, run, clear: () => setMessage(null)};
}

// utc writes a time, as text or in seconds, for the reader.
export function utc(value) {
  const at = new Date(typeof value === 'number' ? value * 1000 : value ?? NaN);
  return Number.isNaN(at.getTime()) ? '—' : at.toISOString().slice(0, 19).replace('T', ' ') + ' UTC';
}

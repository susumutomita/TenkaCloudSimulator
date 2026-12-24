import {useEffect, useState} from 'react';

// The pause between two reads of something that changes.
export const pause = 5000;

// useReading reads now, and again after a pause while the work is live, while
// open(value) says that more will come, or after a failure. A failure keeps
// what was read before. Another key starts anew.
export function useReading(key, live, read, open = () => false) {
  const [state, setState] = useState({key, value: undefined, error: null});
  useEffect(() => {
    const own = new AbortController();
    let timer;
    const look = async () => {
      let next, again = true;
      try { const value = await read(own.signal); again = live || open(value); next = () => ({key, value, error: null}); }
      catch (failure) { next = old => ({key, value: old.key === key ? old.value : undefined, error: failure}); }
      if (own.signal.aborted) return;
      setState(next);
      if (again) timer = setTimeout(look, pause);
    };
    look();
    return () => { own.abort(); clearTimeout(timer); };
  }, [key, live]);
  return state.key === key ? state : {value: undefined, error: null};
}

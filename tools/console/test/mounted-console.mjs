// Mounts the whole console without a browser. The console's own components and
// their effects run for real. Every Cloudscape component becomes an element
// with the component's name, so that a test reads its properties and calls its
// handlers.
import {fileURLToPath} from 'node:url';
import {build} from 'esbuild';
import {parseXML} from '../src/catalog-query.mjs';

const {outputFiles} = await build({
  absWorkingDir: fileURLToPath(new URL('..', import.meta.url)), entryPoints: ['src/main.jsx'],
  bundle: true, platform: 'node', format: 'cjs', write: false, loader: {'.css': 'empty'},
  external: ['react', 'react-dom', 'react-dom/client', 'react/jsx-runtime', '@cloudscape-design/*'],
});
// The part of a DOM document that the console reads. It finds nothing in JSON.
function xmlDocument(text) {
  const parsed = {name: '', text: '', children: []};
  try { parsed.children.push(parseXML(text)); } catch { /* An answer that is not XML. */ }
  const element = (from, parentNode) => {
    const it = {localName: from.name, parentNode};
    it.children = from.children.map(child => element(child, it));
    it.textContent = from.text + it.children.map(child => child.textContent).join('');
    it.getElementsByTagName = name => it.children.flatMap(child => [...(child.localName === name ? [child] : []), ...child.getElementsByTagName(name)]);
    return it;
  };
  const document = element(parsed, null);
  return {...document, documentElement: document.children[0] ?? document};
}
const same = (a, b) => !!a && !!b && a.length === b.length && a.every((value, index) => Object.is(value, b[index]));

function runtime() {
  let current, stale = true, layout = [], passive = [];
  const context = new Map();
  const slot = make => {
    const {slots} = current, index = current.cursor++;
    return slots[index] ??= make();
  };
  const effect = queue => (run, deps) => {
    const hook = slot(() => ({}));
    if (deps && same(hook.deps, deps)) return;
    hook.deps = deps;
    queue().push(() => { hook.cleanup?.(); hook.cleanup = run(); });
  };
  const react = {
    Fragment: 'fragment', StrictMode: 'fragment',
    createElement: (type, props, ...children) => ({type, key: props?.key, props: {...props, ...(children.length ? {children} : {})}}),
    createContext: value => { const it = {value}; it.Provider = {context: it}; return it; },
    useContext: it => context.has(it) ? context.get(it) : it.value,
    useState(initial) {
      const hook = slot(() => ({value: typeof initial === 'function' ? initial() : initial}));
      hook.set ??= next => {
        const value = typeof next === 'function' ? next(hook.value) : next;
        if (!Object.is(value, hook.value)) { hook.value = value; stale = true; }
      };
      return [hook.value, hook.set];
    },
    useReducer(reduce, initial) { const [value, set] = react.useState(initial); return [value, action => set(old => reduce(old, action))]; },
    useRef: value => slot(() => ({current: value})),
    useMemo(make, deps) { const hook = slot(() => ({})); if (!same(hook.deps, deps)) Object.assign(hook, {deps, value: make()}); return hook.value; },
    useCallback: (run, deps) => react.useMemo(() => run, deps),
    useId: () => slot(() => ({id: 'id'})).id,
    useLayoutEffect: effect(() => layout), useEffect: effect(() => passive),
    forwardRef: render => props => render(props, props.ref), memo: type => type, Component: class {},
  };
  react.default = react;

  // An instance keeps its hooks as long as its place, type and key stay.
  function expand(node, parent, place) {
    if (Array.isArray(node)) return node.map((child, index) => expand(child, parent, place + '.' + (child?.key ?? index)));
    if (!node || typeof node !== 'object' || !('props' in node)) return node;
    if (node.type?.context) {
      const {context: it} = node.type, had = context.has(it), before = context.get(it);
      context.set(it, node.props.value);
      const children = expand(node.props.children, parent, place);
      if (had) context.set(it, before); else context.delete(it);
      return {type: 'fragment', props: {children}};
    }
    if (typeof node.type === 'function') {
      const id = place + '/' + node.type.name + '#' + (node.key ?? '');
      const instance = parent.before.get(id) ?? {slots: [], before: new Map()};
      parent.now.set(id, instance);
      instance.now = new Map(); instance.cursor = 0;
      const outer = current; current = instance;
      const output = node.type(node.props);
      current = outer;
      const children = expand(output, instance, '');
      for (const [child, gone] of instance.before) if (!instance.now.has(child)) unmount(gone);
      instance.before = instance.now;
      return {type: node.type.name, key: node.key, props: {children}};
    }
    const props = {};
    for (const [name, value] of Object.entries(node.props)) props[name] = name === 'ref' ? value : expand(value, parent, place + ':' + name);
    return {type: node.type, key: node.key, props};
  }
  function unmount(instance) {
    for (const child of instance.before.values()) unmount(child);
    for (const hook of instance.slots) hook?.cleanup?.();
  }
  let element, root = {before: new Map()}, tree;
  const flush = () => {
    for (let pass = 0; stale; pass++) {
      if (pass === 50) throw Error('The console renders without end.');
      stale = false;
      root.now = new Map();
      tree = expand(element, root, '');
      for (const [id, gone] of root.before) if (!root.now.has(id)) unmount(gone);
      root.before = root.now;
      for (const run of [...layout.splice(0), ...passive.splice(0)]) run();
    }
    return tree;
  };
  return {react, flush, client: {createRoot: () => ({render(it) { element = it; stale = true; }})}};
}

// mountConsole opens the console. answer(path, options) returns the body of a
// response, or [status, body]. A test that delays or changes discovery passes
// capabilities as a function.
export async function mountConsole({capabilities, answer, locale = 'en', hash = '#/home', region = 'us-east-1'}) {
  const {react, flush, client} = runtime(), requests = [], listeners = new Map();
  const listen = (name, run) => listeners.set(name, [...listeners.get(name) ?? [], run]);
  const forget = (name, run) => listeners.set(name, (listeners.get(name) ?? []).filter(it => it !== run));
  const node = {textContent: '', style: {}, dataset: {}, classList: {add() {}, remove() {}}, getAttribute: () => null, setAttribute() {}, removeAttribute() {}, focus() {}, querySelectorAll: () => [], getElementsByTagName: () => [], getElementsByTagNameNS: () => [], getBoundingClientRect: () => ({})};
  const stored = new Map([['tenkacloud-simulator-locale', locale]]);
  const location = {pathname: '/_simulator/console/', origin: 'http://127.0.0.1', search: '', get hash() { return hash; }, set hash(next) { hash = next; for (const run of listeners.get('hashchange') ?? []) run(); }};
  const page = {
    location, addEventListener: listen, removeEventListener: forget, innerWidth: 1440,
    document: {...node, documentElement: node, body: node, activeElement: node, getElementById: () => node, querySelector: () => node, addEventListener: listen, removeEventListener: forget},
    localStorage: {getItem: key => stored.get(key) ?? null, setItem: (key, value) => stored.set(key, value), removeItem: key => stored.delete(key)},
    sessionStorage: {getItem: () => null, setItem() {}, removeItem() {}},
    history: {pushState(_state, _title, next) { hash = next; }, replaceState(_state, _title, next) { hash = next; }},
    DOMParser: class { parseFromString(text) { return xmlDocument(text); } },
    matchMedia: () => ({matches: false, addEventListener() {}, removeEventListener() {}}),
    // A page that looks again and again does not keep the test process.
    setTimeout(run, wait, ...values) { const timer = setTimeout(run, wait, ...values); timer.unref?.(); return timer; },
    requestAnimationFrame: run => setTimeout(run, 0), cancelAnimationFrame: clearTimeout,
    ResizeObserver: class { observe() {} unobserve() {} disconnect() {} },
    fetch: async (path, options = {}) => {
      const url = String(path).replace('http://127.0.0.1', '');
      if (url === '/_simulator/v1/capabilities') return Response.json(await (typeof capabilities === 'function' ? capabilities() : capabilities), {headers: {'X-Simulator-Authentication': 'required'}});
      requests.push({path: url, options});
      const body = await answer(url, options);
      const [status, value] = Array.isArray(body) ? body : [200, body];
      return typeof value === 'string' ? new Response(value, {status}) : Response.json(value, {status});
    },
  };
  page.window = page.globalThis = new Proxy(page, {get: (own, name) => name in own ? own[name] : globalThis[name]});
  const module = {exports: {}};
  const modules = {react, 'react-dom': {createPortal: child => child, flushSync: run => run()}, 'react-dom/client': client};
  const require = id => modules[id] ?? {__esModule: true, default: id.split('/').pop()};
  Function('require', 'module', 'exports', ...Object.keys(page), outputFiles[0].text)(require, module, module.exports, ...Object.values(page));

  const under = from => {
    if (Array.isArray(from)) return from.flatMap(under);
    if (!from || typeof from !== 'object' || !('props' in from)) return [];
    return [from, ...Object.values(from.props).flatMap(under)];
  };
  const nodes = () => under(flush());
  const text = from => Array.isArray(from) ? from.map(text).join('') : typeof from === 'string' || typeof from === 'number' ? String(from)
    : from?.props ? Object.entries(from.props).map(([name, value]) => name === 'children' || typeof value === 'object' ? text(value) : '').join(' ') : '';
  // One turn is enough for an answer and for the state that follows from it.
  const settle = async () => { for (let turn = 0; turn < 12; turn++) { flush(); await new Promise(resolve => setImmediate(resolve)); } };
  await settle();
  return {nodes, text, settle, requests, location, find: (type, test = () => true) => nodes().find(it => it.type === type && test(it.props, it))};
}

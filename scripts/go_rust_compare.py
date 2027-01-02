#!/usr/bin/python3
"""Run the Go and the Rust simulator side by side behind one address.

The program takes the options of the simulator, so every script under test/e2e
can use it in place of the binary:

    GO_SIMULATOR=/path/to/go RUST_SIMULATOR=/path/to/rust COMPARE_LOG=/tmp/kms.jsonl \
    SIMULATOR_BINARY=scripts/go_rust_compare.py python3 test/e2e/aws_catalog_fixtures.py kms
    scripts/go_rust_compare.py --report /tmp/kms.jsonl

Each request goes to both. The script sees the answer of Go. Values that a
simulator makes up, such as IDs, are paired when they stand in the same place,
and a later request carries the value of the simulator that it goes to. So a
different ID is no difference, but an ID that changes between two answers is.
A word that the client was the first to say must come back as it was, and a list
may have another order only when each simulator sorts it by a made-up value.
Times may differ by two minutes. Every other difference is real.

What a client asks a language model and what the model answers is compared but
never kept: the log has only the operation, the status and the result.

Requests that the client signs with a secret made by Go cannot be compared:
Rust has another secret. They are logged as "signed". An operation that Rust
answers with 501 is logged as "missing", and so is a route of the operator that
it does not know. When Go has carried it out, Rust gets a
copy of the database of Go, because both have the same tables. So the operations
that come after a missing one are compared on the same stored data. The copy is
renewed before each request until Rust changes something itself, because Go can
go on working on what it has accepted, such as a training job. In a log
without such a copy, a difference after the first missing operation is reported
as "behind": it may only follow from it.

--report takes the logs of many runs. "remaining" is the number of operations
that Rust offers and that are not proved equal to Go.
"""
import collections
import copy
import email.utils
import http.client
import http.server
import json
import os
from pathlib import Path
import re
import signal
import socket
import sqlite3
import subprocess
import sys
import threading
import time
import urllib.parse
import xml.etree.ElementTree as ElementTree
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone

# What the operator of a team supplies to one service. AWS has no operation for it.
CONTROL = re.compile(r'/_simulator/v1/(?!iam/)[\w-]+/[\w-]+')
UUID = r'[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}'
REVISION = r'\b\d{6}-[0-9a-f]{3}\b'  # of a workflow: its number and three made-up digits
WORD = re.compile(UUID + '|' + REVISION + r'|[A-Za-z0-9_]+')
OPAQUE = re.compile(r'(?<![\w-])(?=[\w-]*\d)(?=[\w-]*[a-z])(?=[\w-]*[A-Z])[A-Za-z0-9_-]{64,}')
REST = re.compile(r'(?:(?<![\w.])|(?<=\bPT))\d+\.\d+[sS]\b')  # a wait or a duration
STAMP = re.compile(r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:?\d\d)|\d{8}T\d{6}Z')
HEADERS = ('content-type', 'location', 'x-amzn-errortype', 'x-amzn-error-type', 'x-simulator-gcp-permission', 'x-ms-error-code',
           'etag', 'x-ms-popreceipt', 'x-ms-time-next-visible')
# A continuation token that the simulator signs: both say the same before the signature.
SIGNED = re.compile(r'([\w-]{20,}\.)[\w-]{43}')
# An entity tag of Azure Table Storage holds the time of the change.
CHANGED = re.compile(r'''W/"datetime'[^'"]+'"''')
# Bedrock Runtime, the Claude Platform and the chats of Amazon Q Business.
INFERENCE = re.compile(r'/(?:model|async-invoke|guardrail)(?:/|$)|/v1/(?:messages|complete)(?:/|$)|/conversations(?:/|$)')
READS = re.compile(r'(?:Batch)?(?:Describe|Get|List|Search|Lookup)[A-Z]')
HOPS = {'connection', 'transfer-encoding', 'content-length', 'keep-alive'}
SLACK = 120


def seconds(text):
    if re.fullmatch(r'\d{8}T\d{6}Z', text):
        return datetime.strptime(text, '%Y%m%dT%H%M%SZ').replace(tzinfo=timezone.utc).timestamp()
    text = re.sub(r'\.(\d{1,6})\d*', lambda m: '.' + m.group(1).ljust(6, '0'), text.replace('Z', '+00:00'))
    return datetime.fromisoformat(text).timestamp()


def moment(value):
    """A number that is a time of this century, in seconds."""
    for unit in (1, 1000):
        if 1_500_000_000 < value / unit < 4_000_000_000:
            return value / unit
    return None


def made_up(a, b):
    """Whether two different words look like values that a server makes up."""
    if len(a) != len(b) or len(a) < 5:
        return False
    if re.fullmatch(REVISION, a):
        return a[:7] == b[:7]
    if a.isdigit() and b.isdigit():
        return len(a) >= 8 or 32768 <= int(a) < 61000 and 32768 <= int(b) < 61000  # an ID or a local port
    if len(a) == 5:
        return False
    if len(a) >= 16:
        return any(c.isdigit() for c in a) or '_' not in a or not (a.isupper() or a.islower())
    return any(c.isdigit() for c in a + b) or len({c.isupper() for c in a if c.isalpha()}) == 2


class Pairs:
    """The made-up values of Go with their counterparts of Rust."""

    def __init__(self, path):
        self.path, self.lock = path, threading.Lock()
        self.rust, given, answered = json.loads(path.read_text()) if path.exists() else ({}, [], [])
        self.go = {rust: go for go, rust in self.rust.items()}
        # The words that the client made up, and those that Go was the first to say.
        self.given, self.answered = set(given), set(answered)

    def save(self):
        self.path.write_text(json.dumps([self.rust, sorted(self.given), sorted(self.answered)]))

    def aside(self):
        """A copy for one request whose words must not be kept."""
        other = copy.copy(self)
        other.rust, other.go, other.given, other.answered = dict(self.rust), dict(self.go), set(self.given), set(self.answered)
        return other

    def pair(self, a, b, unique=True):
        """Two things that Go tells apart need different values in Rust, too."""
        if a != b and self.rust.get(a.lower()) == b.lower():
            return True
        # Base64 with padding or other signs has several words: the client made it up if it said them all.
        if a in self.given or all(word in self.given for word in WORD.findall(a) or [a]):
            return a == b
        if self.rust.get(a, b) != b or unique and self.go.get(b, a) != a:
            return False
        self.rust[a], self.go[b] = b, a
        return True

    def same(self, tokens):
        """Both now hold the data of Go: only their tokens still differ."""
        self.rust, self.go = dict(tokens), {rust: go for go, rust in tokens.items()}

    def mark(self):
        return dict(self.rust), dict(self.go)

    def reset(self, mark):
        self.rust, self.go = mark

    def hear(self, text, first, other):
        first.update(word for word in WORD.findall(urllib.parse.unquote(text)) if word not in other)

    def translate(self, text):
        # The lines of a certificate or key are escaped in a JSON body.
        for go in [go for go in self.rust if '\n' in go]:
            text = text.replace(json.dumps(go.strip())[1:-1], json.dumps(self.rust[go].strip())[1:-1])
        for go in sorted((go for go in self.rust if go in text or urllib.parse.quote(go, safe='') in text), key=len, reverse=True):
            rust = self.rust[go]
            text = text.replace(go, rust).replace(urllib.parse.quote(go, safe=''), urllib.parse.quote(rust, safe=''))
        # A client can write a long hexadecimal ID in capitals.
        for go in set(re.findall(r'(?<![0-9A-Za-z])[0-9A-F]{32,}(?![0-9A-Za-z])', text)):
            text = text.replace(go, self.rust.get(go.lower(), go).upper())
        return text

    def text(self, a, b):
        if a == b:
            return True
        # Each simulator makes its own keys and certificates.
        if a.startswith('-----BEGIN ') and b.startswith('-----BEGIN '):
            return a.split('\n')[0] == b.split('\n')[0] and self.pair(a, b)
        x, y = STAMP.findall(a), STAMP.findall(b)
        if x or y:
            if len(x) != len(y) or any(abs(seconds(p) - seconds(q)) > SLACK for p, q in zip(x, y)):
                return False
            return self.text(STAMP.sub('', a), STAMP.sub('', b))
        x, y = REST.findall(a), REST.findall(b)
        if x and len(x) == len(y) and all(abs(float(p[:-1]) - float(q[:-1])) <= 2 for p, q in zip(x, y)):
            a, b = REST.sub('', a), REST.sub('', b)
        for parse in (email.utils.parsedate_to_datetime,):
            try:
                return abs((parse(a) - parse(b)).total_seconds()) <= SLACK
            except (TypeError, ValueError, IndexError):
                pass
        # Base64 text has other word borders in each answer.
        if len(a) == len(b) >= 11 and re.fullmatch(r'[A-Za-z0-9+/_-]+={0,2}', a) and re.fullmatch(r'[A-Za-z0-9+/_-]+={0,2}', b) and not re.search('[/_-].*[/_-].*[/_-]', a):
            if WORD.sub('', a) != WORD.sub('', b) or a.endswith('='):
                return self.pair(a, b)
        # A long URL-safe base64 ID has other word borders, also inside a path or a message.
        x, y = OPAQUE.findall(a), OPAQUE.findall(b)
        if x and [len(p) for p in x] == [len(q) for q in y]:
            return all(p == q or self.pair(p, q) for p, q in zip(x, y)) and self.text(OPAQUE.sub('', a), OPAQUE.sub('', b))
        x, y = SIGNED.fullmatch(a), SIGNED.fullmatch(b)
        if x and y and x.group(1) == y.group(1) or CHANGED.fullmatch(a) and CHANGED.fullmatch(b):
            return self.pair(a, b)
        x, y = WORD.findall(a), WORD.findall(b)
        if len(x) != len(y) or WORD.sub('', a) != WORD.sub('', b):
            # An opaque token may have another length.
            return min(len(a), len(b)) >= 40 and not re.search(r'[\s:/]', a + b) and self.pair(a, b)
        return all(p == q or made_up(p, q) and self.pair(p, q) for p, q in zip(x, y))

    def binary(self, a, b, at):
        """Bytes that are no text: only made-up words in them may differ."""
        x, y = a.decode('latin-1'), b.decode('latin-1')
        # The same bytes around the words also mean the same number of words.
        if WORD.split(x) == WORD.split(y) and all(
                p == q or made_up(p, q) and self.pair(p, q) for p, q in zip(WORD.findall(x), WORD.findall(y))):
            return None
        first = next((i for i, (p, q) in enumerate(zip(a, b)) if p != q), min(len(a), len(b)))
        return f'{at}: {len(a)} bytes | {len(b)} bytes, different from byte {first}: {a[first:first + 20]!r} | {b[first:first + 20]!r}'

    def differ(self, a, b, at=''):
        if isinstance(a, bytes) and isinstance(b, bytes):
            return None if a == b else self.binary(a, b, at)
        if isinstance(a, bytes) or isinstance(b, bytes):
            return f'{at}: {str(a)[:200]} | {str(b)[:200]}'
        if isinstance(a, bool) or isinstance(b, bool) or a is None or b is None:
            return None if a is b else f'{at}: {json.dumps(a)[:200]} | {json.dumps(b)[:200]}'
        if isinstance(a, (int, float)) and isinstance(b, (int, float)):
            x, y = moment(a), moment(b)
            near = x is not None and y is not None and abs(x - y) <= SLACK
            port = isinstance(a, int) and isinstance(b, int) and len(str(a)) == 5 and self.text(str(a), str(b))
            return None if a == b or near or port else f'{at}: {a} | {b}'
        if type(a) is not type(b):
            return f'{at}: {json.dumps(a)[:200]} | {json.dumps(b)[:200]}'
        if isinstance(a, dict):
            for key in sorted(set(a) | set(b)):
                # A name can be a made-up value too.
                other = key if key in b else self.rust.get(key, key)
                if key not in a:
                    if key in self.rust.values():
                        continue
                    return f'{at}.{key}: only in Rust: {json.dumps(b[key])[:200]}'
                if other not in b:
                    return f'{at}.{key}: only in Go: {json.dumps(a[key])[:200]}'
                # The position in a list is the business of each simulator.
                texts = isinstance(a[key], str) and isinstance(b[other], str) and min(len(a[key]), len(b[other])) >= 20
                if texts and key.lower().endswith('token') and self.pair(a[key], b[other], unique=False):
                    continue
                # The codes of Incident Manager have six digits, and only its operator sees them.
                if key == 'code' and all(re.fullmatch(r'\d{6}', str(code)) for code in (a[key], b[other])) and self.pair(a[key], b[other], unique=False):
                    continue
                found = self.differ(a[key], b[other], f'{at}.{key}')
                if found:
                    return found
            return None
        if isinstance(a, list):
            if len(a) != len(b):
                return f'{at}: {len(a)} items | {len(b)} items'
            first = None
            for i, (x, y) in enumerate(zip(a, b)):
                before = self.mark()
                first = self.differ(x, y, f'{at}[{i}]')
                if first:
                    self.reset(before)
                    break
            if first is None:
                return None
            # A list that each simulator sorts by a value that it made up has another order.
            rest, before = list(b), self.mark()
            for x in a:
                for y in rest:
                    last = self.mark()
                    if self.differ(x, y) is None:
                        rest.remove(y)
                        break
                    self.reset(last)
                else:
                    break
            if rest or not self.sorted(a, b):
                self.reset(before)
                return first
            return None
        return None if self.text(a, b) else f'{at}: {a[:300]} | {b[:300]}'

    def sorted(self, a, b):
        """Whether one made-up member of the items puts both lists in their order."""
        go, rust = [dict(leaves(x)) for x in a], [dict(leaves(y)) for y in b]
        for at in go[0]:
            if not all(at in item for item in go + rust):
                continue
            x, y = [item[at] for item in go], [item[at] for item in rust]
            words = [WORD.findall(STAMP.sub('', text)) for text in x]
            if all(any(self.rust.get(word, word) != word for word in [text, *found]) for text, found in zip(x, words)):
                if any(sorted(x, reverse=way) == x and sorted(y, reverse=way) == y for way in (False, True)):
                    return True
        return False

    def answers(self, a, b):
        """The first difference between the answer of Go and that of Rust."""
        self.hear(' '.join([a[2].decode('utf-8', 'replace'), *(v for _, v in a[1])]), self.answered, self.given)
        # A browser sends the session of Go, which Rust knows by its own name.
        for x, y in zip(*([v.split(';')[0].split('=', 1) for k, v in head if k.lower() == 'set-cookie'] for _, head, _ in (a, b))):
            for go_has, rust_has in zip(x, y):
                if min(len(go_has), len(rust_has)) >= 16:
                    self.pair(go_has, rust_has)
        if a[0] != b[0]:
            return f'status {a[0]} {a[2][:300].decode("utf-8", "replace")} | {b[0]} {b[2][:300].decode("utf-8", "replace")}'
        x, y = ({k.lower(): v for k, v in side[1] if k.lower() in HEADERS} for side in (a, b))
        return self.differ(parsed(a[2]), parsed(b[2])) or self.differ(x, y, 'header')


def leaves(value, at=()):
    """The texts in an answer with their places."""
    if isinstance(value, str):
        yield at, value
    elif isinstance(value, (dict, list)):
        for key, item in value.items() if isinstance(value, dict) else enumerate(value):
            yield from leaves(item, (*at, key))


def parsed(data):
    try:
        text = data.decode()
    except ValueError:
        return data
    if text[:1] in ('{', '['):
        try:
            return json.loads(text)
        except ValueError:
            return text
    if text[:1] == '<' and '<html' not in text[:300].lower():
        try:
            def tree(node):
                return [node.tag, dict(node.attrib), (node.text or '').strip(), [tree(child) for child in node]]
            return tree(ElementTree.fromstring(text))
        except ElementTree.ParseError:
            return text
    return text


def routes():
    """The AWS catalog operations by X-Amz-Target and by signing name and path."""
    targets, paths = {}, collections.defaultdict(list)
    for file in sorted(Path(__file__).resolve().parents[1].glob('internal/aws/catalog/models/*.json')):
        model = json.loads(file.read_text())
        about = model['metadata']
        for name, described in model['operations'].items():
            if 'targetPrefix' in about:
                targets.setdefault(f"{about['targetPrefix']}.{name}", f'{file.stem}.{name}')
            uri, _, query = described.get('http', {}).get('requestUri', '').partition('?')
            parts = re.split(r'(\{[^}]+\})', uri)
            pattern = ''.join(('.+' if part.endswith('+}') else '[^/]+') if part[:1] == '{' else re.escape(part) for part in parts)
            paths[about.get('signingName', about['endpointPrefix'])].append(
                (len(parts), -len(query), re.compile(f"{described.get('http', {}).get('method')} {pattern}/?"), query, f'{file.stem}.{name}'))
    for known in paths.values():
        known.sort(key=lambda route: route[:2])
    return targets, paths


def asked(method, path, headers, body):
    """What a request asks for, as it stands in the request."""
    action = re.search(rb'(?:^|&)Action=(\w+)', body or b'')
    scope = re.search(r'/\d{8}/[\w-]+/([\w-]+)/aws4_request', headers.get('Authorization', ''))
    return {'target': headers.get('X-Amz-Target'), 'scope': scope.group(1) if scope else '',
            'action': action.group(1).decode() if action else None, 'method': method, 'path': path}


def reads(entry):
    """Whether the request surely changes nothing."""
    name = (entry['target'] or '').rpartition('.')[2] or entry['action']
    return bool(READS.match(name)) if name else entry['method'] in ('GET', 'HEAD')


def operation(entry, targets, paths):
    """The name of the operation, or the path with its IDs replaced."""
    if entry['target']:
        return targets.get(entry['target'], entry['target'])
    if entry['action']:
        return f"{entry['scope']}.{entry['action']}"
    where, _, query = entry['path'].partition('?')
    for _, _, pattern, wanted, known in paths.get(entry['scope'], ()):
        if pattern.fullmatch(f"{entry['method']} {where}") and wanted in query:
            return known
    where = re.sub(UUID + r'|(?<![0-9a-z])[0-9a-f]{8,}(?![0-9a-z])', '*', where)
    return f"{entry['scope']} {entry['method']} {where}".strip()


def without(options, name):
    """options without the option called name and its value."""
    kept, skip = [], False
    for index, option in enumerate(options):
        if skip and not option.startswith('--'):
            skip = False
            continue
        skip = option == name
        if not skip and not option.startswith(name + '='):
            kept.append(option)
    return kept


class Child:
    def __init__(self, binary, name, state, token, rest, refused):
        self.token_file = Path(f'{token}.{name}')
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            self.port = listener.getsockname()[1]
        self.address = f'127.0.0.1:{self.port}'
        said = Path(f'{state}.{name}.stderr')
        # A script that reads the database finds that of Go.
        self.state = kept = state if name == 'go' else f'{state}.{name}'
        command = [binary, '--listen', f'127.0.0.1:{self.port}', '--state', kept, '--token-file', str(self.token_file)]
        self.process = subprocess.Popen([*command, *rest], stderr=said.open('wb'))
        deadline = time.monotonic() + 30
        gaps = False
        while time.monotonic() < deadline:
            if self.process.poll() is not None:
                text = said.read_text(errors='replace')
                option = re.search(r'unsupported startup option: (--[\w-]+)', text)
                names = [option.group(1)] if option else [word for word in rest if word.startswith('--')] if gaps else []
                if name != 'rust' or not names:
                    raise SystemExit(f'{name} ended before it was ready: {text[:2000]}')
                # Rust knows the name of the option but not what it does, or
                # the options that are left make no sense without that one:
                # note them and measure the rest of the service.
                gaps = True
                for unknown in names:
                    refused(unknown)
                    rest = without(rest, unknown)
                self.process = subprocess.Popen([*command, *rest], stderr=said.open('wb'))
                continue
            try:
                self.token = self.token_file.read_text().strip()
                if self.send('GET', '/_simulator/health', {'Host': f'127.0.0.1:{self.port}', 'X-Simulator-Token': self.token}, b'')[0] == 200:
                    return
            except OSError:
                time.sleep(0.05)
        raise SystemExit(f'{name} did not become ready')

    def send(self, method, path, headers, body):
        connection = http.client.HTTPConnection('127.0.0.1', self.port, timeout=60)
        try:
            connection.putrequest(method, path, skip_host=True, skip_accept_encoding=True)
            for key, value in headers.items():
                if key.lower() not in HOPS:
                    connection.putheader(key, value)
            if body or method in ('POST', 'PUT', 'PATCH'):
                connection.putheader('Content-Length', str(len(body)))
            connection.endheaders(body or None)
            answer = connection.getresponse()
            return answer.status, list(answer.getheaders()), answer.read()
        finally:
            connection.close()

    def stop(self):
        self.process.send_signal(signal.SIGTERM)
        return self.process.wait(20)


def copy_data(source, target):
    """Give one running simulator the stored data of another one."""
    databases = [sqlite3.connect(f'file:{child.state}?mode=rw', uri=True, timeout=30) for child in (source, target)]
    try:
        databases[0].backup(databases[1])
    finally:
        for database in databases:
            database.close()


def serve(options, rest):
    state, token = options['--state'], options['--token-file']
    host, port = options['--listen'].rsplit(':', 1)
    log = open(os.environ.get('COMPARE_LOG', f'{state}.compare.jsonl'), 'a')

    def refused(option):
        log.write(json.dumps({**asked('start option', option, {}, b''), 'status': 0, 'result': 'missing', 'difference': option, 'request': option}) + '\n')
        log.flush()

    go = Child(os.environ['GO_SIMULATOR'], 'go', state, token, rest, refused)
    try:
        rust = Child(os.environ['RUST_SIMULATOR'], 'rust', state, token, rest, refused)
    except BaseException:
        go.stop()
        raise
    pairs = Pairs(Path(f'{state}.pairs'))
    pairs.pair(go.token, rust.token)
    tokens = {go.token: rust.token}  # each simulator accepts only those that it gave out itself
    offered = json.loads(rust.send('GET', '/_simulator/v1/capabilities', {'Host': 'localhost', 'X-Simulator-Token': rust.token}, b'')[2])
    log.write(json.dumps({'registered': offered.get('services', {}).get('catalog', {}).get('enabledOperations', {})}) + '\n')
    here = f'{host}:{port}'
    same = threading.Event()  # set while Rust holds a copy of the data of Go and has changed nothing

    class Handler(http.server.BaseHTTPRequestHandler):
        protocol_version = 'HTTP/1.1'

        def log_message(self, *_):
            pass

        def answer(self):
            size = int(self.headers.get('Content-Length') or 0)
            body = self.rfile.read(size)
            headers = dict(self.headers.items())
            method, path = self.command, self.path
            private = INFERENCE.search(path.partition('?')[0])
            wanted = asked(method, path, headers, b'' if private else body)
            with pairs.lock:
                if same.is_set():
                    copy_data(go, rust)
                    if not reads(wanted):
                        same.clear()
                heard = pairs.aside() if private else pairs
                try:
                    sent = pairs.translate(body.decode()).encode()
                except UnicodeDecodeError:
                    sent = body
                there = method, pairs.translate(path), {k: pairs.translate(v) for k, v in headers.items()}, sent
                heard.hear(' '.join([path, body.decode('utf-8', 'replace'), *headers.values()]), heard.given, heard.answered)
            # Both wait at the same time when a request waits for a message. Meanwhile others go on.
            with ThreadPoolExecutor(1) as worker:
                there = worker.submit(rust.send, *there)
                answers = [(go.send(method, path, headers, body), go.address), (there.result(), rust.address)]
            # Each puts its own address into the URLs that it gives out.
            a, b = ((status, [(k, v.replace(at, here)) for k, v in head], data.replace(at.encode(), here.encode()))
                    for (status, head, data), at in answers)
            with pairs.lock:
                found = heard.answers(a, b)
                said = body[:400].decode('utf-8', 'replace')
                if private:
                    said = '(not kept)'
                    found = found and (f'status {a[0]} | {b[0]}' if a[0] != b[0] else 'other content (not kept)')
                if path == '/_simulator/v1/access' and a[0] == b[0] == 200:
                    tokens[json.loads(a[2])['AccessToken']] = json.loads(b[2])['AccessToken']
                own = path.startswith('/_simulator/') and not path.startswith('/_simulator/providers/') and not CONTROL.fullmatch(path)
                if not own:
                    result = 'equal'
                    if found and (b[0] == 501 or CONTROL.fullmatch(path) and b[0] == 404 and a[0] < 400):
                        result = 'missing'
                    elif found and b[0] == 403 and a[0] != 403 and 'Signature' in headers.get('Authorization', '') + path:
                        result = 'signed'
                    elif found:
                        result = 'differ'
                    copied = result == 'missing' and a[0] < 400
                    if copied:
                        copy_data(go, rust)
                        pairs.same(tokens)
                        same.set()
                    log.write(json.dumps({**wanted, 'status': a[0], 'result': result,
                                          'difference': found, 'copied': copied, 'request': f'{method} {path} {said}'}) + '\n')
                    log.flush()
            self.send_response(a[0])
            for key, value in a[1]:
                if key.lower() not in HOPS:
                    self.send_header(key, value)
            data = a[2]
            if method == 'HEAD':
                self.send_header('Content-Length', next((v for k, v in a[1] if k.lower() == 'content-length'), '0'))
            elif a[0] not in (204, 304):
                self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            if method != 'HEAD' and a[0] not in (204, 304):
                self.wfile.write(data)

        do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = do_HEAD = do_OPTIONS = answer

    server = http.server.ThreadingHTTPServer((host, int(port)), Handler)
    server.daemon_threads = True
    Path(token).write_text(go.token + '\n')
    os.chmod(token, 0o600)
    signal.signal(signal.SIGTERM, lambda *_: threading.Thread(target=server.shutdown).start())
    server.serve_forever()
    pairs.save()
    codes = go.stop(), rust.stop()
    if any(codes):
        raise SystemExit(f'stopped with {codes}')


RESULTS = ('differ', 'missing', 'behind', 'signed', 'equal')


def report(files):
    """Print the differences, the count of operations by their result, and the
    AWS catalog operations that Rust offers but that no request has compared."""
    operations, shown, registered = collections.defaultdict(set), set(), set()
    targets, paths = routes()
    for file in files:
        gap = None
        for line in open(file):
            entry = json.loads(line)
            if 'registered' in entry:
                registered = {f'{service}.{name}' for service, names in entry['registered'].items() for name in names}
                continue
            name, result = operation(entry, targets, paths), entry['result']
            if result == 'missing' and not gap and entry['status'] < 400 and not entry.get('copied'):
                gap = name
            if result == 'differ' and gap:
                result = 'behind'
            operations[name].add(result)
            kind = (name, result, re.sub(r'\d+', '0', str(entry['difference']))[:120])
            if result in ('differ', 'behind') and kind not in shown:
                shown.add(kind)
                print(f"{result} {name}{f' (first missing: {gap})' if gap else ''}\n  {entry['request'][:300]}\n  Go | Rust: {entry['difference']}")
    worst = {name: next(r for r in RESULTS if r in results) for name, results in operations.items()}
    count = collections.Counter(worst.values())
    missing = sorted(name for name, results in operations.items() if 'missing' in results)
    if missing:
        print('Missing in Rust:', ', '.join(missing))
    print(f"{len(operations)} operations: {count['equal']} equal, {count['differ']} differ, {count['missing']} missing, "
          f"{count['behind']} differ after a missing one, {count['signed']} not comparable")
    services = {name.split('.')[0] for name in operations}
    left = sorted(name for name in registered if name.split('.')[0] in services and name not in worst)
    if left:
        print('Not compared:', ', '.join(left))
    for title, wanted in (('of the measured services', services), ('of the whole catalog', None)):
        offered = [name for name in registered if wanted is None or name.split('.')[0] in wanted]
        state = collections.Counter(worst.get(name, 'not compared') for name in offered)
        print(f"Registered {title}: {len(offered)}, equal {state['equal']}, remaining {len(offered) - state['equal']} "
              f"(differ {state['differ']}, partly missing {state['missing']}, differ after a missing one {state['behind']}, "
              f"not comparable {state['signed']}, not compared {state['not compared']})")
    return 1 if count['differ'] else 0


def main(arguments):
    if arguments[:1] == ['--report']:
        raise SystemExit(report(arguments[1:]))
    options, rest = {}, []
    words = iter(arguments)
    for word in words:
        if word in ('--listen', '--state', '--token-file'):
            options[word] = next(words)
        else:
            rest.append(word)
    serve(options, rest)


if __name__ == '__main__':
    main(sys.argv[1:])

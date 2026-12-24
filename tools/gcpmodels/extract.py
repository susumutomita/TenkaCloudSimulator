"""Extract documentation-free subsets of official Google API discovery documents.

Development-only. The simulator binary never imports Python. Discovery
documents come from the pinned google-api-python-client package (Apache-2.0).
For every selected API the output keeps the reviewed methods, the HTTP
binding of every method (so unreviewed methods are refused explicitly) and the
schemas reachable from the reviewed methods. Field descriptions are reduced to
`required` (official "Required." marker), `requiredBy` (official per-method
`annotations.required`), `readOnly` ("Output only" or "[Output Only]") flags
and official `default` values.

An API that the package lacks is read from a copy of the document that Google
publishes for it (PUBLISHED). Without a copy its present output is kept, and a
changed selection of that API is refused.

Usage: python tools/gcpmodels/extract.py [lustre.v1=/path/to/document.json]
(selection: internal/gcp/catalog/selection.json)
"""
import hashlib
import json
import sys
from pathlib import Path

import importlib.metadata

import googleapiclient

ROOT = Path(__file__).resolve().parents[2]
SELECTION = ROOT / 'internal/gcp/catalog/selection.json'
OUTPUT = ROOT / 'internal/gcp/catalog/models'
PINNED = '2.199.0'
DOCUMENTS = Path(googleapiclient.__file__).parent / 'discovery_cache' / 'documents'
# Google serves only the newest revision at such an address and orders its keys
# anew for every reader, so the hash is that of the document with sorted keys.
PUBLISHED = {
    'lustre.v1': {'file': 'https://lustre.googleapis.com/$discovery/rest?version=v1', 'revision': '20261209',
                  'sha256': '7def56a76f95451b3e0de4a04d104ffeac46a6b787763108bc84a4c8c245157c',
                  'license': 'none stated; Google publishes the API definition google/cloud/lustre/v1 under Apache-2.0'},
}


def flags(prop):
    text = (prop.get('description') or '').lstrip()
    out = {k: prop[k] for k in ('type', 'format', 'enum', '$ref', 'pattern', 'default') if k in prop}
    # AIP documents say "Output only."; Compute-style documents say "[Output Only]".
    if prop.get('readOnly') or text.startswith('Output only') or text.lower().startswith('[output only]'):
        out['readOnly'] = True
    if text.startswith('Required') or '(Required)' in text[:40]:
        out['required'] = True
    # Compute-style documents mark per-method requirements in annotations.
    if prop.get('annotations', {}).get('required'):
        out['requiredBy'] = sorted(prop['annotations']['required'])
    if 'items' in prop:
        out['items'] = flags(prop['items'])
    if 'additionalProperties' in prop:
        out['additionalProperties'] = flags(prop['additionalProperties'])
    if 'properties' in prop:
        out['properties'] = {k: flags(v) for k, v in prop['properties'].items()}
    return out


def methods(resources, prefix=''):
    for name, resource in resources.items():
        for mname, method in resource.get('methods', {}).items():
            yield f'{prefix}{name}.{mname}', method
        yield from methods(resource.get('resources', {}), f'{prefix}{name}.')


def refs(schema, out):
    if isinstance(schema, dict):
        if '$ref' in schema:
            out.add(schema['$ref'])
        for value in schema.values():
            refs(value, out)


def packaged(key):
    raw = (DOCUMENTS / f'{key}.json').read_bytes()
    doc = json.loads(raw)
    return doc, {'package': 'google-api-python-client', 'version': importlib.metadata.version('google-api-python-client'),
                 'file': f'googleapiclient/discovery_cache/documents/{key}.json',
                 'sha256': hashlib.sha256(raw).hexdigest(), 'license': 'Apache-2.0', 'revision': doc.get('revision', '')}


def published(key, path):
    doc, pin = json.loads(Path(path).read_bytes()), PUBLISHED[key]
    digest = hashlib.sha256(json.dumps(doc, sort_keys=True).encode()).hexdigest()
    if (doc.get('revision'), digest) != (pin['revision'], pin['sha256']):
        raise SystemExit(f"{key}: the document is revision {doc.get('revision')} with SHA-256 {digest}; review it and change its pin")
    return doc, {'package': 'published discovery document', 'version': doc['version'], **pin}


def extract(key, wanted, doc, source):
    every = dict(methods(doc['resources']))
    missing = sorted(set(wanted) - set(every))
    if missing:
        raise SystemExit(f'{key}: unknown official methods {missing}')
    selected, roots = {}, set()
    for name in sorted(wanted):
        method = every[name]
        entry = {k: method[k] for k in ('httpMethod', 'path', 'flatPath', 'parameterOrder') if k in method}
        entry['parameters'] = {p: {k: v for k, v in spec.items() if k in ('type', 'location', 'required', 'repeated', 'format', 'enum', 'pattern')}
                               for p, spec in method.get('parameters', {}).items()}
        for part in ('request', 'response'):
            if part in method:
                entry[part] = method[part]['$ref']
                roots.add(method[part]['$ref'])
        selected[name] = entry
    schemas, stack = {}, list(roots)
    while stack:
        name = stack.pop()
        if name in schemas:
            continue
        schemas[name] = flags(doc['schemas'][name])
        found = set()
        refs(schemas[name], found)
        stack.extend(found - set(schemas))
    routes = {name: {'httpMethod': m['httpMethod'], 'flatPath': m.get('flatPath', m['path'])} for name, m in sorted(every.items())}
    return {'source': source,
            'name': doc['name'], 'version': doc['version'], 'title': doc.get('title', ''), 'rootUrl': doc['rootUrl'],
            'servicePath': doc.get('servicePath', ''), 'routes': routes, 'methods': selected, 'schemas': dict(sorted(schemas.items()))}


def main():
    version = importlib.metadata.version('google-api-python-client')
    if version != PINNED:
        raise SystemExit(f'google-api-python-client {PINNED} is required; found {version}')
    copies = dict(argument.split('=', 1) for argument in sys.argv[1:])
    if set(copies) - set(PUBLISHED):
        raise SystemExit(f'only {sorted(PUBLISHED)} are read from a copy')
    selection = json.loads(SELECTION.read_text())
    OUTPUT.mkdir(parents=True, exist_ok=True)
    wanted = set()
    for key, names in sorted(selection.items()):
        target = OUTPUT / f'{key}.json'
        wanted.add(target.name)
        if key in PUBLISHED and key not in copies:
            if not target.exists() or sorted(json.loads(target.read_text())['methods']) != sorted(names):
                raise SystemExit(f"{key}: pass {key}=PATH with a copy of {PUBLISHED[key]['file']}")
            continue
        doc, source = published(key, copies[key]) if key in copies else packaged(key)
        target.write_text(json.dumps(extract(key, names, doc, source), sort_keys=True, separators=(',', ':')) + '\n')
    for stale in OUTPUT.glob('*.json'):
        if stale.name not in wanted:
            stale.unlink()
    print(f'Extracted {len(selection)} official discovery subsets into {OUTPUT.relative_to(ROOT)}')


if __name__ == '__main__':
    sys.exit(main())

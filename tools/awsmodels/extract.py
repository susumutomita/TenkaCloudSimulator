"""Extract a minimal, documentation-free subset of official botocore models.

Development-only. The simulator binary never imports Python or botocore. The
output under internal/aws/catalog/models keeps only the shapes reachable from
the implemented operations, plus routing metadata for every official operation
so the runtime can refuse real-but-unimplemented operations explicitly.

Usage: python tools/awsmodels/extract.py. The selection is
internal/aws/catalog/selection.json. A run writes only the models that belong to
the installed botocore. versions.json names the pinned version
(scripts/requirements-test.txt) and the models that come from a newer one
(test/e2e/requirements-newer-models.txt).

contracts.json selects operations that the catalog does not serve, but that
applications call with values this simulator makes. Their models, under
internal/aws/catalog/contracts, let the start check hold those values against the
limits of AWS (internal/aws/catalog/handover.go).
"""
import gzip
import hashlib
import json
import os
import sys
from pathlib import Path

import botocore

ROOT = Path(__file__).resolve().parents[2]
SELECTION = ROOT / 'internal/aws/catalog/selection.json'
OUTPUT = ROOT / 'internal/aws/catalog/models'
CONTRACT_SELECTION = Path(__file__).with_name('contracts.json')
CONTRACTS = ROOT / 'internal/aws/catalog/contracts'
# The models under "newer" are those that the pinned version lacks or holds in an
# older form, with the version each comes from. The others stay: later versions have
# dropped services that the simulator serves.
VERSIONS = json.loads(Path(__file__).with_name('versions.json').read_text())
PINNED, NEWER = VERSIONS['pinned'], VERSIONS['newer']
# The protocols the engine speaks, in the order in which botocore prefers them.
SPOKEN = ('json', 'rest-json', 'rest-xml', 'query', 'ec2')
KEEP = {'type', 'members', 'member', 'key', 'value', 'required', 'enum', 'min', 'max',
        'pattern', 'location', 'locationName', 'idempotencyToken', 'timestampFormat',
        'jsonvalue', 'payload', 'streaming', 'sensitive', 'flattened', 'xmlName',
        'queryName', 'error', 'exception', 'document', 'union', 'hostLabel', 'box',
        'xmlNamespace', 'xmlAttribute', 'eventstream', 'requiresLength', 'default'}
MEMBER_KEEP = {'shape', 'location', 'locationName', 'idempotencyToken', 'jsonvalue',
               'timestampFormat', 'flattened', 'xmlName', 'queryName', 'streaming',
               'hostLabel', 'xmlNamespace', 'xmlAttribute', 'eventpayload', 'box', 'default'}


def load(path):
    if path.exists():
        data = path.read_bytes()
    else:
        data = gzip.decompress((path.parent / (path.name + '.gz')).read_bytes())
    return data, json.loads(data)


def model_dir(service):
    root = Path(botocore.__file__).parent / 'data' / service
    if not root.is_dir():
        raise SystemExit(f'botocore {botocore.__version__} has no model {service}; versions.json can name a newer version for it')
    versions = sorted(v for v in os.listdir(root) if (root / v).is_dir())
    return root / versions[-1]


def spoken(service, metadata):
    """The service's main protocol, or the first other one it offers that the engine speaks."""
    offered = metadata.get('protocols', [])
    for protocol in (metadata['protocol'], *(p for p in SPOKEN if p in offered)):
        if protocol in SPOKEN:
            return protocol
    raise SystemExit(f'{service}: the engine speaks none of {offered or metadata["protocol"]}')


def clean_shape(shape):
    out = {k: v for k, v in shape.items() if k in KEEP}
    if 'members' in out:
        out['members'] = {name: {k: v for k, v in member.items() if k in MEMBER_KEEP}
                          for name, member in out['members'].items()}
    for key in ('member', 'key', 'value'):
        if key in out:
            out[key] = {k: v for k, v in out[key].items() if k in MEMBER_KEEP}
    return out


def closure(shapes, roots):
    seen, stack = set(), [r for r in roots if r]
    while stack:
        name = stack.pop()
        if name in seen:
            continue
        seen.add(name)
        shape = shapes[name]
        for member in shape.get('members', {}).values():
            stack.append(member['shape'])
        for key in ('member', 'key', 'value'):
            if key in shape:
                stack.append(shape[key]['shape'])
    return seen


def extract(service, operations):
    directory = model_dir(service)
    raw, model = load(directory / 'service-2.json')
    paginators = {}
    page_path = directory / 'paginators-1.json'
    if page_path.exists() or (directory / 'paginators-1.json.gz').exists():
        paginators = load(page_path)[1].get('pagination', {})
    missing = sorted(set(operations) - set(model['operations']))
    if missing:
        raise SystemExit(f'{service}: unknown official operations {missing}')
    routes = {}
    for name, op in sorted(model['operations'].items()):
        routes[name] = {'http': op.get('http', {})}
    selected = {}
    roots = []
    for name in sorted(operations):
        op = model['operations'][name]
        entry = {'http': op.get('http', {})}
        for key in ('input', 'output'):
            if key in op:
                entry[key] = op[key]['shape']
                roots.append(op[key]['shape'])
        # The Query protocol wraps output members in this element.
        if op.get('output', {}).get('resultWrapper'):
            entry['resultWrapper'] = op['output']['resultWrapper']
        entry['errors'] = [e['shape'] for e in op.get('errors', [])]
        roots.extend(entry['errors'])
        if name in paginators:
            entry['paginator'] = paginators[name]
        if op.get('endpoint'):
            entry['endpoint'] = op['endpoint']
        selected[name] = entry
    shapes = {name: clean_shape(model['shapes'][name])
              for name in sorted(closure(model['shapes'], roots))}
    metadata = {k: v for k, v in model['metadata'].items()
                if k in ('apiVersion', 'endpointPrefix', 'jsonVersion', 'protocol', 'serviceFullName',
                         'serviceId', 'signingName', 'targetPrefix', 'globalEndpoint', 'xmlNamespace')}
    metadata['protocol'] = spoken(service, model['metadata'])
    return {'source': {'package': 'botocore', 'version': botocore.__version__,
                       'file': f'botocore/data/{service}/{directory.name}/service-2.json',
                       'sha256': hashlib.sha256(raw).hexdigest(), 'license': 'Apache-2.0'},
            'metadata': metadata, 'routes': routes, 'operations': selected, 'shapes': shapes}


def stale(model, version, operations):
    return model['source']['version'] != version or set(model['operations']) != set(operations)


def main():
    installed = botocore.__version__
    if installed not in (PINNED, *NEWER.values()):
        raise SystemExit(f'botocore {" or ".join(sorted({PINNED, *NEWER.values()}))} is required; found {installed}')
    waiting = {}
    for source, output in ((SELECTION, OUTPUT), (CONTRACT_SELECTION, CONTRACTS)):
        selection, written = json.loads(source.read_text()), 0
        output.mkdir(parents=True, exist_ok=True)
        for service, operations in sorted(selection.items()):
            target, version = output / f'{service}.json', NEWER.get(service, PINNED)
            if version == installed:
                target.write_text(json.dumps(extract(service, operations), sort_keys=True, separators=(',', ':')) + '\n')
                written += 1
            elif not target.exists() or stale(json.loads(target.read_text()), version, operations):
                waiting.setdefault(version, []).append(service)
        for model in output.glob('*.json'):
            if model.stem not in selection:
                model.unlink()
        print(f'Extracted {written} official service models of botocore {installed} into {output.relative_to(ROOT)}')
    if waiting:
        raise SystemExit('Run again with ' + ' and '.join(f'botocore {v} for {", ".join(names)}' for v, names in sorted(waiting.items())))


if __name__ == '__main__':
    sys.exit(main())

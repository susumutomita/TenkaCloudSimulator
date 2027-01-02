"""Derive from the registry which finite models each changed file belongs to.

Nothing is declared by hand: a file belongs to the models that name it in their
source_scope. A changed file that no model names must be of a known kind that
holds no simulator state, or the check fails. This shows declared scope, not
semantic coverage and not a review.
"""
import argparse
import fnmatch
import json
import re
import subprocess
from pathlib import Path

from formal_model_gate import GateError, load_json, load_registry, require

FORMAL_INFRA = {'formal/models.json', 'formal/tla2tools.sha256',
                'scripts/check-formal.py', 'scripts/formal_model_gate.py',
                'scripts/check-formal-applicability.py', 'scripts/formal_applicability.py',
                'scripts/test-formal-gate.py', 'scripts/test-formal-applicability.py',
                'scripts/formal_seed_replay.py',
                'scripts/formal_support/NICSessionSeedReachability.tla',
                'scripts/formal_support/NICSessionSeedReachability.cfg',
                'scripts/formal_support/ProbeOperationSeedReachability.tla',
                'scripts/formal_support/ProbeOperationSeedReachability.cfg',
                }
KNOWN_VALIDATION = {
    # Exact reviewed developer-only adapter paths, not a general scripts exemption.
    'scripts/verification/run.py', 'scripts/verification/vendor/verify.py',
    'scripts/verification/upstream.json', 'verification.json',
    'scripts/smithy-contracts.py',
    'scripts/factory_acceptance.py',  # Offline development-only executed acceptance evidence.
    'scripts/go_rust_compare.py',  # Development-only comparison of both builds, never simulator runtime.
    'scripts/software_factory.py',  # Local development evidence/claim gate, never simulator runtime.
    'scripts/check-sts-formal-candidate.py',
    'scripts/build-release.py', 'scripts/verify-release.py', 'scripts/verify-release-tag.py',
    'scripts/build-vulndb-snapshot.py', 'scripts/catalog-matrix.py',
    'scripts/check-assets.py', 'scripts/check-coverage.py', 'scripts/check-cross-build.py',
    'scripts/check-native-provenance.py',
    'scripts/get-audit-tools.py', 'scripts/test-coverage-gate.py', 'scripts/update-go-notices.py',
    'scripts/requirements-test.txt',
    'scripts/start-with.sh',  # Updates and builds a checkout, then runs a command. It keeps no simulator state.
    # Node dependencies for the external platform integration test runner.
    'tools/platform/package.json', 'tools/platform/package-lock.json',
    'scripts/requirements-azure-queue-test.txt',  # Test-only pinned SDK wheel; not a runtime dependency.
}
NONFORMAL = {
    'documentation': [
        'native/apple/README.md',
        'scripts/verification/vendor/LICENSE',
        'internal/workload/guesthvf/README.md',
        'internal/workload/probeclock/DARWIN.md',
        'tools/guesthvf-preflight/README.md',
        'tools/mac-hvf-probe/ARM-IMAGE-BUILD.md',
        'tools/mac-hvf-probe/README.md',
        'tools/mac-supervisor-test/README.md',
        'tools/mac-hvf-probe/arm-relay-preparation.json',
         'guest/ssm-relay/README.md', 'scripts/guest-image/SESSION-IMAGE.md', 'internal/aws/testdata/sts-original/README.md',
                      'internal/aws/testdata/sts-original/LICENSE', 'README.md', 'README.ja.md', 'SECURITY.md', 'AGENTS.md', 'docs/**', 'formal/README.md',
                      'LICENSE', 'NOTICE', 'third_party/**', 'internal/legal/assets/**', 'rust/crates/web/notices/**'],
    'presentation': ['internal/aws/catalog/application_scaling_reference.go',
                     'internal/aws/catalog/kinesisvideo_reference.go', 'tools/console/**', 'tools/scalar/**', 'internal/server/web/**',
                     'internal/server/apidocs/**', 'internal/server/reference_docs.go',
                     'internal/server/landing/index.html', 'internal/server/landing/landing.css'],
    'test-support': [
        'rust/crates/parity/**', 'rust/parity/**', 'rust/crates/browser/check.mjs',
        'tools/catalogspec/main.go', 'tools/catalogspec/export.go', 'tools/catalogspec/patterns.go',
        'internal/aws/kinesisvideo/testdata/two-frames.mkv',
        'scripts/verification/test_adapter.py',
        'scripts/verification/test_start_with.py',
        'tools/mac-hvf-probe/test_boot_probe.py',
        'tools/mac-hvf-probe/test_builder_launch.py',
        'tools/mac-hvf-probe/test_builder_plan.py',
        'tools/mac-hvf-probe/test_image_probe.py',
        'tools/mac-hvf-probe/test_probe.py',
        'tools/mac-supervisor-test/test_launchd_owned_child.py',
         'internal/aws/testdata/smithy/LICENSE.txt',
                     'internal/aws/testdata/smithy/NOTICE.txt',
                     'internal/aws/testdata/smithy/source.json',
                     'internal/aws/testdata/smithy/sqs.json',
                     'internal/aws/testdata/smithy/sqs-contracts.json', 'internal/aws/testdata/hello-world-battle-original.yaml', 'internal/aws/testdata/host-battle-bootstrap/provenance.json', 'internal/aws/testdata/host-battle-bootstrap/template.json', 'internal/server/testdata/battle-deployment-key-v1.json', 'scripts/guest-image/test_session_overlay.py', 'internal/aws/testdata/hello-world-battle-iam-fragment.yaml', 'internal/aws/testdata/sts-original/hello-world.yaml', 'test/**', '*_test.go', 'scripts/test-*.py',
                     'internal/aws/testdata/dynamodb_size_sdk.py'],
    'build-metadata': ['Makefile', '.gitignore', '.gitattributes', '.github/CODEOWNERS', '.github/dependabot.yml',
                       'rust/Cargo.toml', 'rust/Cargo.lock', 'rust/rust-toolchain.toml', 'rust/rustfmt.toml', 'rust/deny.toml', 'rust/clippy.toml', 'rust/crates/browser/build.rs',
                       'rust/crates/*/Cargo.toml', 'rust/generated/**',
                       '.github/PULL_REQUEST_TEMPLATE.md'],
}


def git(root, *args, optional=False):
    result = subprocess.run(['git', '-C', str(root), *args], capture_output=True, check=False)
    if result.returncode and optional:
        return None
    require(result.returncode == 0, 'Git could not resolve the requested tree')
    return result.stdout


def changes(root, base):
    """Every path that differs between base and HEAD, with its mode at HEAD (None when deleted)."""
    fields = git(root, 'diff', '--raw', '-z', '--no-renames', base, 'HEAD').split(b'\0')
    require(fields.pop() == b'' and len(fields) % 2 == 0, 'malformed Git change list')
    result = {}
    for entry, raw in zip(fields[::2], fields[1::2]):
        before, after, _, _, status = entry.decode().lstrip(':').split()
        path = raw.decode('utf-8')
        require(status in ('A', 'M', 'D', 'T'), 'unsupported Git change kind: ' + path)
        for mode in (before, after):
            require(mode in ('000000', '100644', '100755'), 'symlinks and submodules are not supported: ' + path)
            require(mode != '100755' or not prompt_documentation(path), 'prompt documentation must not be executable: ' + path)
        result[path] = None if status == 'D' else after
    return result


def prompt_documentation(path):
    # fnmatch '*' crosses '/', so keep these prompt-only categories one level.
    return path == 'CLAUDE.md' or re.fullmatch(
        r'\.claude/(?:agents/[^/]+\.md|rules/[^/]+\.md|skills/[^/]+/SKILL\.md)', path) is not None


def disposition(path):
    """The kind of a file that no model names, or None when it needs a model."""
    if prompt_documentation(path):
        return 'documentation'
    if path in FORMAL_INFRA or path.startswith('.github/workflows/'):
        return 'formal-infrastructure'
    if path in KNOWN_VALIDATION:
        return 'validation-tooling'
    for kind, patterns in NONFORMAL.items():
        if any(fnmatch.fnmatchcase(path, pattern) for pattern in patterns):
            return kind
    return None


def base_models(root, base):
    try:
        return {m['id']: m for m in load_json(git(root, 'show', base + ':formal/models.json'))['models']}
    except (ValueError, KeyError, TypeError) as error:
        raise GateError('the registry of the base is malformed') from error


def derive(root, base, registry=None):
    """Classify every file changed since base; fail when one has no place."""
    root = Path(root)
    git(root, 'diff', '--quiet', 'HEAD', '--')  # The registry is read from the worktree.
    base = git(root, 'rev-parse', '--verify', base + '^{commit}').decode().strip()
    models = {m['id']: m for m in (registry or load_registry(root))['models']}
    prior = base_models(root, base)
    require(set(prior) <= set(models), 'registered models cannot silently disappear: ' + ', '.join(sorted(set(prior) - set(models))))
    for mid, model in prior.items():
        require(set(model['properties']) <= set(models[mid]['properties']), 'registered invariants cannot silently disappear: ' + mid)
    owners = {}
    for registered, deleted_only in ((models, False), (prior, True)):
        for mid, model in registered.items():
            for path in {*model['source_scope'], model['model'], model['config']}:
                owners.setdefault((path, deleted_only), []).append(mid)
    result, unplaced = [], []
    for path, mode in sorted(changes(root, base).items()):
        # A deleted file still belongs to the models that named it; a file that stays needs a place now.
        named = sorted({*owners.get((path, False), []), *(owners.get((path, True), []) if mode is None else [])})
        kind = 'modeled' if named else disposition(path) or ('removed' if mode is None else None)
        if kind is None:
            unplaced.append(path)
        result.append({'path': path, 'disposition': kind, 'models': named})
    require(not unplaced, 'add these files to the source_scope of the model of their state in formal/models.json: ' + ', '.join(unplaced))
    return {'kind': 'derived-applicability-not-semantic-proof', 'base_sha': base,
            'head_sha': git(root, 'rev-parse', 'HEAD').decode().strip(), 'changes': result}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('command', choices=['check'])
    parser.add_argument('--base', default='HEAD^1', help='commit to compare HEAD with (default: its first parent)')
    options = parser.parse_args()
    try:
        evidence = derive(Path.cwd(), options.base)
    except (GateError, OSError, ValueError, KeyError, TypeError, IndexError) as error:
        parser.exit(1, 'Formal applicability failed: ' + str(error) + '\n')
    for item in evidence['changes']:
        print(item['disposition'].ljust(22), item['path'], ' '.join(item['models'][:3]) + (' +%d' % (len(item['models']) - 3) if len(item['models']) > 3 else ''))
    print(f'{len(evidence["changes"])} changed files placed against {evidence["base_sha"]}. This is not a proof of the implementation.')

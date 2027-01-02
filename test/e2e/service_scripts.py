"""Run every end-to-end script that no other CI step starts.

A script of this folder is run unless another script imports it as a module, a
workflow, `make e2e`, `make audit` or check.py starts it, or SPECIAL says why it
cannot run here. A new script needs no registration. Each script starts its own
simulators from the built binary. It gets an empty home folder and none of the
machine's AWS settings.

    python3 test/e2e/service_scripts.py              # all scripts
    python3 test/e2e/service_scripts.py swf_workflow # only these
    python3 test/e2e/service_scripts.py --list
    python3 test/e2e/service_scripts.py --newer      # what needs requirements-newer-models.txt
"""
import ast
from concurrent.futures import ThreadPoolExecutor, as_completed
import contextlib
import hashlib
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
WORKERS, LIMIT = 3, 300
LOOPBACK = 'a machine that has only a loopback network'
# A second environment of the job has this SDK: --newer starts these scripts there.
NEWER = 'the SDK of requirements-newer-models.txt'

# The job cannot start these by themselves. The value says what it does not have.
SPECIAL = {
    'apigateway_methods': 'a folder with the AWS Emulator',
    'apple_foundation_models': 'the Apple helper on a Mac',
    'azure_blob_structured_crc64_sdk': 'build receipts and a lock file of the SDK',
    'azure_queue_console_gui': LOOPBACK,
    'azure_queue_official': 'the packages of requirements-azure-queue-test.txt',
    'batch_job_definition_console': 'jsdom and a source revision',
    'claude_platform_console': 'the anthropic[aws] package, which the pinned requirements do not have',
    'claude_platform': 'the anthropic[aws] package, which the pinned requirements do not have',
    'codebuild_s3_download': 'a folder with the AWS Emulator, a container engine and an image with the AWS CLI',
    'codebuild_service_routes': 'a folder with the AWS Emulator',
    'cognito_password_console': LOOPBACK,
    'connect_health_appointments': NEWER,
    'connect_health_text': NEWER,
    'devops_agent_spaces': NEWER,
    'devops_investigations': NEWER,
    'documentdb_wire': 'the pymongo package',
    'evs_environment': NEWER,
    'gcp_dns_console_gui': LOOPBACK,
    'gcp_earth_engine_sdk': 'the earthengine-api package, which conflicts with the pinned google-api-python-client',
    'gcp_license_manager': 'the google-cloud-licensemanager package',
    'gcp_telco_automation': 'the google-cloud-telcoautomation package',
    'gcp_universal_ledger': 'the google-cloud-universalledger package, which needs a newer google-api-core than the pinned one',
    'github_app': 'the Forgejo binary, a folder with the AWS Emulator, a container engine and an image with git',
    'fsx_nfs': 'the tools and the library of libnfs',
    'keyspaces_cql': 'the cassandra-driver and cassandra-sigv4 packages',
    'kinesis_video_fragments': 'Java and its video libraries; the kinesis_video input of a manual run starts it',
    'kinesis_video_media_console': LOOPBACK + '; run_kinesis_video.py starts it in one',
    'marketplace_agreements': NEWER,
    'mediapackage_hls': 'ffmpeg and ffprobe',
    'run_kinesis_video': 'Java and its video libraries; the kinesis_video input of a manual run starts it',
    'network_security_manager': NEWER,

    'medialive_channel': 'ffmpeg and ffprobe',
    's3_multipart_paging': LOOPBACK + '; run_s3_multipart_paging.py starts it in one',
    's3_default_storage_class': 'a newer botocore than the pinned one',
    'sakura_server_console_gui': LOOPBACK,
    'security_agent_spaces': NEWER,
    'simpledb_crosssurface': 'jsdom and a source revision',
    'simpledb_terraform_provider': 'Terraform and its AWS provider',
    'sns_console_subscriptions': LOOPBACK,
    'ssm_documents_sdk': 'a running simulator; ssm_documents.py starts it with one',
    'storagegateway_nfs': 'the tools and the library of libnfs',
    'transfer_sftp': 'the paramiko package',
    'wafv2_original_http': 'the folder of another repository in CHALLENGE_ROOT',
    'wickr_networks': NEWER,
    'rosa': 'the official OpenShift Cluster Manager client, built from test/sdk/rosa',
    'vmware_cloud': 'the official Go client, built from test/sdk/vmware-cloud',
}
# These take the Query model of CloudWatch from the pinned SDK, whose data folder --newer gets in PINNED_SDK_DATA.
PINNED_MODELS = {'devops_investigations'}
# Without these a script leaves its console or its SDK out.
OPTIONS = {'gcp_error_reporting': ['--browser'], 'support_console': ['--sdk']}


def guarded(tree):
    """Whether the file has code for a start by itself."""
    return any(isinstance(node, ast.Compare) and {'__name__', '__main__'} <=
               {getattr(part, 'id', getattr(part, 'value', None)) for part in (node.left, *node.comparators)} for node in ast.walk(tree))


def idle(tree):
    """Whether a start of the file runs nothing: it only imports, defines and assigns."""
    setup = (ast.Import, ast.ImportFrom, ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef, ast.Assign, ast.AnnAssign)
    return all(isinstance(node, setup) or isinstance(node, ast.Expr) and (isinstance(node.value, ast.Constant) or ast.unparse(node.value).startswith('sys.path.'))
               for node in tree.body)


def startable():
    trees = {path.stem: ast.parse(path.read_text()) for path in HERE.glob('*.py')}
    imported = set()
    for name, tree in trees.items():
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                imported |= {alias.name for alias in node.names} - {name}
            elif isinstance(node, ast.ImportFrom) and node.module != name:
                imported.add(node.module)
    return {name for name, tree in trees.items() if guarded(tree) or name not in imported}


def commands():
    """The lines that start something in a full run or in a workflow, without comments and path filters."""
    makefile = (ROOT / 'Makefile').read_text()
    texts = [re.search(r'^%s:.*\n((?:\t.*\n?)*)' % target, makefile, re.M)[1] for target in ('e2e', 'audit')]
    texts += [path.read_text() for path in (ROOT / '.github/workflows').glob('*.yml')]
    return [line for text in texts for line in text.splitlines() if re.match(r'(?!\s*#).*(python3?|\$\(PYTHON\))"?\s', line)]


def started_elsewhere():
    check = ast.parse((HERE / 'check.py').read_text())
    names = {node.value for node in ast.walk(check) if isinstance(node, ast.Constant) and isinstance(node.value, str)}
    names |= {word.strip('"\'') for line in commands() for word in line.split()}
    return {Path(name).stem for name in names if re.fullmatch(r'(\$PWD/)?(test/e2e/)?\w+\.py', name)}


def scripts():
    return sorted(startable() - set(SPECIAL) - started_elsewhere())


def newer():
    """What runs with the newer SDK: these scripts, and the catalog fixtures of the services that only it knows."""
    return ['aws_catalog_fixtures', *sorted(name for name, need in SPECIAL.items() if need == NEWER)]


def environment(home, reports):
    import playwright
    from playwright.sync_api import sync_playwright
    env = {name: value for name, value in os.environ.items() if not name.startswith(('AWS_', 'BOTO_'))}
    binary = Path(env.get('SIMULATOR_BINARY', ROOT / 'dist/tenkacloud-simulator')).resolve(strict=True)
    if 'CHROMIUM_EXECUTABLE' not in env:
        with sync_playwright() as browsers:
            env['CHROMIUM_EXECUTABLE'] = browsers.chromium.executable_path
    # Playwright looks for its browsers in the home folder unless this is set.
    env.setdefault('PLAYWRIGHT_BROWSERS_PATH', str(Path.home() / '.cache/ms-playwright'))
    # Two scripts drive the browser from Node.js: give them the module that the Python package holds.
    module = home / 'node/playwright'
    module.parent.mkdir()
    module.symlink_to(Path(playwright.__file__).parent / 'driver/package')
    env.update(NODE_PATH=str(module.parent), PLAYWRIGHT_MODULE=str(module))
    # The names under which single scripts look for the accessibility check. Without them they leave it out.
    if 'AXE_SCRIPT' in env:
        env.update(AXE_CORE_JS=env['AXE_SCRIPT'], AXE_CORE=env['AXE_SCRIPT'], CLOUDMAP_BROWSER_REPORTS=str(reports))
    env.update(HOME=str(home), CHROMIUM_PATH=env['CHROMIUM_EXECUTABLE'], SIMULATOR_REPORTS=str(reports), E2E_REPORTS=str(reports),
               SIMULATOR_BINARY=str(binary), SIMULATOR_BINARY_SHA256=hashlib.sha256(binary.read_bytes()).hexdigest(),
               SOURCE_REVISION=subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=ROOT, text=True).strip(),
               CONSOLE_SHA256=hashlib.sha256((ROOT / 'internal/server/web/app.js').read_bytes()).hexdigest())
    return env


def run(name, env, reports):
    """Run one script and return its name, what went wrong ('' if nothing) and its time."""
    path, log, begun = HERE / (name + '.py'), reports / (name + '.txt'), time.monotonic()
    command = [sys.executable, '-B', str(path), *OPTIONS.get(name, [])]
    for option, variable in (('--binary', 'SIMULATOR_BINARY'), ('--binary-sha256', 'SIMULATOR_BINARY_SHA256'), ('--revision', 'SOURCE_REVISION')):
        if re.search(r'add_argument\(\s*[\'"]%s[\'"]' % option, path.read_text()):
            command += [option, env[variable]]
    with log.open('wb') as output:
        models = {'AWS_DATA_PATH': env['PINNED_SDK_DATA']} if name in PINNED_MODELS else {}
        # Unbuffered, so that the output of a script that is stopped can be read.
        process = subprocess.Popen(command, cwd=ROOT, env={**env, **models, 'PYTHONUNBUFFERED': '1'}, stdin=subprocess.DEVNULL, stdout=output,
                                   stderr=subprocess.STDOUT, start_new_session=True)
        try:
            code = process.wait(LIMIT)
            problem = '' if code == 0 else 'exit %d' % code
        except subprocess.TimeoutExpired:
            problem = 'no end after %d seconds' % LIMIT
        with contextlib.suppress(ProcessLookupError):
            os.killpg(process.pid, signal.SIGKILL)  # Also what a script left behind when it ended.
        process.wait()
    return name, problem, time.monotonic() - begun


def run_all(names, env, reports):
    failed = []
    with ThreadPoolExecutor(WORKERS) as pool:
        for future in as_completed([pool.submit(run, name, env, reports) for name in names]):
            name, problem, seconds = future.result()
            print('%-6s %s (%.0f s)' % ('FAILED' if problem else 'ok', name, seconds), flush=True)
            if problem:
                failed.append(name)
                lines = (reports / (name + '.txt')).read_text(errors='replace').splitlines()
                print('\n'.join(['    ' + problem] + ['    ' + line for line in lines[-40:]]), flush=True)
    return sorted(failed)


def main(arguments):
    if arguments == ['--list']:
        print('\n'.join(scripts()))
        return 0
    arguments = newer() if arguments == ['--newer'] else arguments
    unknown = sorted(set(arguments) - startable())
    if unknown:
        print('No such script: ' + ', '.join(unknown))
        return 2
    names = arguments or scripts()
    reports = ROOT / 'reports/service-scripts'
    reports.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as home:
        failed = run_all(names, environment(Path(home), reports), reports)
    print('%d of %d scripts passed.' % (len(names) - len(failed), len(names)) + (' Failed: ' + ', '.join(failed) if failed else ''))
    return 1 if failed else 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))

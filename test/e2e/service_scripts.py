"""Run every end-to-end script that no other CI step starts.

A script of this folder that can be started by itself is run unless a workflow,
the Makefile or check.py names it, or SPECIAL says why it cannot run here. A new
script needs no registration. Each script starts its own simulators from the
built binary. It gets an empty home folder and none of the machine's AWS settings.

    python3 test/e2e/service_scripts.py              # all scripts
    python3 test/e2e/service_scripts.py swf_workflow # only these
    python3 test/e2e/service_scripts.py --list
"""
from concurrent.futures import ThreadPoolExecutor, as_completed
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
MAIN = re.compile(r'''^if\s*\(?\s*__name__\s*==\s*['"]__main__['"]''', re.M)
LOOPBACK = 'a machine that has only a loopback network'

# Start these by hand. The value says what the job does not have.
SPECIAL = {
    'azure_blob_structured_crc64_sdk': 'build receipts and a lock file of the SDK',
    'azure_queue_console_gui': LOOPBACK,
    'azure_queue_official': 'the packages of requirements-azure-queue-test.txt',
    'batch_job_definition_console': 'jsdom and a source revision',
    'codebuild_service_routes': 'a folder with the AWS Emulator',
    'cognito_password_console': LOOPBACK,
    'gcp_dns_console_gui': LOOPBACK,
    'gcp_license_manager': 'the google-cloud-licensemanager package',
    'kinesis_video_media_console': LOOPBACK,
    's3_multipart_paging': 'a machine that has only a loopback network; run_s3_multipart_paging.py starts it in one',
    's3_default_storage_class': 'a newer botocore than the pinned one',
    'sakura_server_console_gui': LOOPBACK,
    'sakura_server_scalar_send': LOOPBACK,
    'simpledb_create_domain_reference_live': 'a source revision and its binary',
    'simpledb_crosssurface': 'jsdom and a source revision',
    'simpledb_select_sessions': 'a source revision and its binary',
    'simpledb_terraform_provider': 'Terraform and its AWS provider',
    'sns_console_subscriptions': LOOPBACK,
    'ssm_documents_sdk': 'a running simulator; ssm_documents.py starts it with one',
}


def startable():
    return {path.stem for path in HERE.glob('*.py') if MAIN.search(path.read_text())}


def started_elsewhere(name):
    texts = (path.read_text() for path in (ROOT / 'Makefile', ROOT / 'test/e2e/check.py', *(ROOT / '.github/workflows').glob('*.yml')))
    return any(re.search(r'(?<![\w-])%s\.py\b' % re.escape(name), text) for text in texts)


def scripts():
    return sorted(name for name in startable() - set(SPECIAL) if not started_elsewhere(name))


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
    env.update(HOME=str(home), CHROMIUM_PATH=env['CHROMIUM_EXECUTABLE'], SIMULATOR_REPORTS=str(reports), E2E_REPORTS=str(reports),
               SIMULATOR_BINARY=str(binary), SIMULATOR_BINARY_SHA256=hashlib.sha256(binary.read_bytes()).hexdigest(),
               CONSOLE_SHA256=hashlib.sha256((ROOT / 'internal/server/web/app.js').read_bytes()).hexdigest())
    return env


def run(name, env, reports):
    """Run one script and return its name, what went wrong ('' if nothing) and its time."""
    path, log, begun = HERE / (name + '.py'), reports / (name + '.txt'), time.monotonic()
    command = [sys.executable, '-B', str(path)]
    if "add_argument('--binary-sha256'" in path.read_text().replace('"', "'"):
        command += ['--binary', env['SIMULATOR_BINARY'], '--binary-sha256', env['SIMULATOR_BINARY_SHA256']]
    with log.open('wb') as output:
        process = subprocess.Popen(command, cwd=ROOT, env=env, stdin=subprocess.DEVNULL, stdout=output,
                                   stderr=subprocess.STDOUT, start_new_session=True)
        try:
            code = process.wait(LIMIT)
            problem = '' if code == 0 else 'exit %d' % code
        except subprocess.TimeoutExpired:
            problem = 'no end after %d seconds' % LIMIT
            os.killpg(process.pid, signal.SIGKILL)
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

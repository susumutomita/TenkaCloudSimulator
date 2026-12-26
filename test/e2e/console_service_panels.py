"""Use console panels of services in Chromium against the built binary.

DAGs of Amazon MWAA: pause, start with a conf, the states of the run and its
tasks. The answer of each change is compared with the API, and the focus of the
keyboard is not lost. Each panel is also shown 390 px wide. PANEL_SCREENSHOTS
names a folder for pictures, and an argument selects one of the panels.
"""
import contextlib
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team
from catalog_panel_transitions import select_service
from mwaa_environment import ACCOUNT_ROLE, environment, mwaa, rest, role, settled
from reflow import assert_reflow

DAG = '''
from airflow import DAG
from airflow.operators.python import PythonOperator


def check(dag_run):
    assert dag_run.conf["day"] == 3


with DAG("report", schedule=None, tags=["demo"]):
    PythonOperator(task_id="check", python_callable=check) >> PythonOperator(task_id="fail", python_callable=lambda: 1 / 0)
'''


class Console:
    def __init__(self, page, team):
        self.page, self.team = page, team

    def button(self, name):
        return self.page.get_by_role('button', name=name, exact=True)

    def press(self, name):
        """Press a button with the keyboard."""
        expect(self.button(name)).to_be_enabled()
        self.button(name).press('Enter')

    def keeps(self, name):
        """The button that was pressed still has the focus of the keyboard, also when it cannot be used now."""
        expect(self.button(name)).to_be_focused()

    def told(self, text):
        """The change removed its control: the message about it has the focus."""
        expect(self.page.locator('[role=status]:focus, [role=alert]:focus').filter(has_text=text)).to_be_visible()

    def row(self, table, text):
        return self.page.get_by_role('table', name=table, exact=True).get_by_role('row').filter(has_text=text)

    def choose(self, table, row):
        """Select a row with the control that has its name."""
        control = self.page.get_by_role('table', name=table, exact=True).get_by_role('radio', name=row)
        control.press('Space')
        expect(control).to_be_checked()

    def pick(self, label, option):
        self.page.get_by_role('button', name=re.compile('^' + label)).click()
        self.page.get_by_role('option', name=option).click()

    def picture(self, name):
        """Check the page at 390 px, and keep a picture of both widths when a folder is named."""
        folder = os.environ.get('PANEL_SCREENSHOTS')
        for width, height in ((390, 844), (1280, 1000)):
            self.page.set_viewport_size({'width': width, 'height': height})
            assert_reflow(self.page)
            if folder:
                self.page.screenshot(path=Path(folder) / f'{name}-{width}.png', full_page=True)

    def service(self, model):
        self.page.goto(self.team.endpoint + '/_simulator/console/#/catalog')
        discovery = self.team.control('GET', '/_simulator/v1/capabilities')
        select_service(self.page, self.team.control('GET', discovery['services']['catalog']['descriptors'])['services'], model)

    def detail(self, name):
        self.page.get_by_role('link', name=name, exact=True).click()


def dags(console):
    team, page = console.team, console.page
    s3, sdk = team.client('s3'), mwaa(team)
    s3.create_bucket(Bucket='dags')
    s3.put_object(Bucket='dags', Key='dags/report.py', Body=DAG.encode())
    s3.put_object(Bucket='dags', Key='dags/broken.py', Body=b'from airflow import DAG\nimport nothing_here\n')
    role(team, 'airflow', (['s3:GetObject*', 's3:GetBucket*', 's3:List*'], '*'))
    sdk.create_environment(Name='etl', AirflowVersion='2.10.3', **environment(ExecutionRoleArn=ACCOUNT_ROLE + 'airflow'))
    assert settled(sdk)['Status'] == 'AVAILABLE'
    console.service('mwaa')
    console.detail('etl')
    listed = 'DAGs of the environment'
    expect(console.row(listed, 'report')).to_contain_text('Paused')
    expect(console.button('/usr/local/airflow/dags/broken.py')).to_be_visible()
    console.choose(listed, 'report')
    expect(page.get_by_text('This DAG is paused. A new run waits until you unpause it.')).to_be_visible()
    console.press('Unpause DAG report')
    expect(page.get_by_text('The DAG report is active.')).to_be_visible()
    assert rest(sdk, 'GET', '/dags/report')['is_paused'] is False
    # A conf that is no object is not sent, and a second run of the same ID gets the answer of Airflow.
    page.get_by_label('Run ID', exact=True).fill('r1')
    page.locator('#mwaa-run-conf').fill('[3]')
    expect(console.button('Start run')).to_be_disabled()
    page.locator('#mwaa-run-conf').fill('{"day": 3}')
    console.press('Start run')
    expect(page.get_by_text('The run r1 was added.')).to_be_visible()
    console.keeps('Start run')
    expect(console.row('Runs of report', 'r1')).to_contain_text('failed', timeout=60000)
    expect(console.row('Tasks of r1', 'check')).to_contain_text('success', timeout=15000)
    expect(console.row('Tasks of r1', 'fail')).to_contain_text('failed')
    page.get_by_label('Run ID', exact=True).fill('r1')
    console.press('Start run')
    expect(page.get_by_text(re.compile("DAGRun with DAG ID: 'report'.*already exists"))).to_be_visible()
    console.press('Pause DAG report')
    expect(console.row(listed, 'report')).to_contain_text('Paused')
    console.keeps('Unpause DAG report')
    # The path to the tasks of this run is longer than InvokeRestApi takes.
    page.get_by_label('Run ID', exact=True).fill('a-run-with-an-id-of-more-than-29-characters')
    console.press('Start run')
    expect(page.get_by_text('The tasks of this run cannot be read here')).to_be_visible()
    expect(console.row('Runs of report', 'a-run-with')).to_contain_text('queued')
    console.choose('Runs of report', 'r1')
    expect(console.row('Tasks of r1', 'check')).to_be_visible()
    console.picture('mwaa')


PANELS = {'dags': dags}


@contextlib.contextmanager
def signed_in(browser, team, token, outside, errors):
    def local_only(route):
        target = urlsplit(route.request.url)
        if (target.scheme, target.netloc) != ('http', urlsplit(team.endpoint).netloc):
            outside.append(target.scheme)
            route.abort()
        else:
            route.continue_()

    context = browser.new_context(service_workers='block', viewport={'width': 1280, 'height': 1000})
    context.route('**/*', local_only)
    page = context.new_page()
    page.on('pageerror', lambda error: errors.append(type(error).__name__))
    page.goto(team.endpoint + '/_simulator/console/')
    page.get_by_label('Access token', exact=True).fill(token)
    page.get_by_role('button', name='Open sandbox', exact=True).click()
    page.get_by_role('button', name='Services', exact=True).wait_for()
    yield page
    context.close()


def main():
    names = sys.argv[1:] or list(PANELS)
    outside, errors = [], []
    with tempfile.TemporaryDirectory(prefix='tcsim-panels-') as directory, sync_playwright() as p, p.chromium.launch(
            executable_path=os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium'), chromium_sandbox=True) as browser:
        team = Team(directory)
        try:
            team.start()
            for name in names:
                with signed_in(browser, team, team.token, outside, errors) as page:
                    PANELS[name](Console(page, team))
        finally:
            if team.process is not None:
                team.stop()
    assert not outside and not errors, (outside, errors)
    print('Console panels passed: ' + ', '.join(names))


if __name__ == '__main__':
    main()

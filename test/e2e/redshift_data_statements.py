"""Run a Redshift Data API statement through the SDK and the console, across a restart."""
import os
import re
import tempfile
import time
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def available(warehouse, cluster):
    deadline = time.monotonic() + 30
    while warehouse.describe_clusters(ClusterIdentifier=cluster)['Clusters'][0]['ClusterStatus'] != 'available':
        assert time.monotonic() < deadline, 'the cluster did not become available'
        time.sleep(0.25)


def console(pw, team):
    browser = pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE'))
    ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
    outside, errors = [], []

    def guard(route):
        parts = urlsplit(route.request.url)
        if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
            route.continue_()
        else:
            outside.append(parts.hostname)
            route.abort()
    ctx.route('**/*', guard)
    assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
    page = ctx.new_page()
    page.on('pageerror', lambda error: errors.append(str(error)))
    page.goto(team.endpoint + '/_simulator/console/#/catalog')
    choose(page, 'Catalog service', 'Amazon Redshift Data API')
    return browser, page, outside, errors


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            warehouse, data = team.client('redshift'), team.client('redshift-data')
            warehouse.create_cluster(ClusterIdentifier='e2e-wh', NodeType='ra3.xlplus', MasterUsername='dbadmin')
            available(warehouse, 'e2e-wh')
            sdk_id = data.execute_statement(ClusterIdentifier='e2e-wh', Database='dev', DbUser='dbadmin', Sql='SELECT 1', StatementName='sdk')['Id']
            assert data.describe_statement(Id=sdk_id)['Status'] == 'FINISHED'
            result = data.get_statement_result(Id=sdk_id)
            assert result['Records'] == [[{'longValue': 1}]] and result['ColumnMetadata'][0]['typeName'] == 'int4', result

            browser, page, outside, errors = console(pw, team)
            expect(page.get_by_text(sdk_id, exact=True)).to_be_visible()
            page.get_by_label('Cluster identifier').fill('e2e-wh')
            page.get_by_label('Database user').fill('dbadmin')
            page.get_by_label('Statement name (optional)').fill('console')
            page.get_by_label('SQL').fill('SELECT 42 AS answer')
            page.get_by_role('button', name='Run statement', exact=True).click()
            expect(page.get_by_text('Statement submitted: ')).to_be_visible()
            expect(page.get_by_text('answer (int4)', exact=True)).to_be_visible()
            expect(page.get_by_role('cell', name='42', exact=True)).to_be_visible()
            [listed] = data.list_statements(StatementName='console')['Statements']
            assert listed['QueryString'] == 'SELECT 42 AS answer', listed
            console_id = listed['Id']
            assert data.get_statement_result(Id=console_id)['Records'] == [[{'longValue': 42}]]
            assert not outside and not errors, (outside, errors)
            browser.close()

            team.stop()
            team.start()
            assert data.describe_statement(Id=sdk_id)['ResultRows'] == 1
            assert data.get_statement_result(Id=console_id)['Records'] == [[{'longValue': 42}]]
            browser, page, outside, errors = console(pw, team)
            expect(page.get_by_text(console_id, exact=True)).to_be_visible()
            page.get_by_role('row', name=re.compile(re.escape(sdk_id))).get_by_role('radio').click()
            expect(page.get_by_text('?column? (int4)', exact=True)).to_be_visible()
            assert not outside and not errors, (outside, errors)
            browser.close()
            print('Redshift Data API statements passed through the SDK and the console across a restart')
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    main()

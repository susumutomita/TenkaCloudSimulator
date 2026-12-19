"""Ingest local text documents into an Amazon Kendra index and search them.

Run by hand against the built binary (no CI step runs it):
python -B test/e2e/kendra_documents.py
"""
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team

HANDBOOK = {
    'vpn': ('VPN setup', 'Install the VPN client, then sign in with your badge number. Restart the VPN client after updates.'),
    'leave': ('Leave policy', 'Request annual leave in the HR portal two weeks ahead.'),
    'badge': ('', 'A lost badge is replaced at the front desk.'),
}


def refused(code, call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == 400, error.response
        return
    raise AssertionError('expected ' + code)


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('kendra')
            index = sdk.create_index(Name='handbook', RoleArn='arn:aws:iam::000000000000:role/kendra-local')['Id']
            assert sdk.describe_index(Id=index)['Status'] == 'ACTIVE'
            documents = [{'Id': key, 'ContentType': 'PLAIN_TEXT', 'Blob': text.encode(), **({'Title': title} if title else {})}
                         for key, (title, text) in HANDBOOK.items()]
            assert sdk.batch_put_document(IndexId=index, Documents=documents)['FailedDocuments'] == []
            stats = sdk.describe_index(Id=index)['IndexStatistics']['TextDocumentStatistics']
            assert stats == {'IndexedTextDocumentsCount': 3, 'IndexedTextBytes': sum(len(t.encode()) for _, t in HANDBOOK.values())}, stats
            result = sdk.query(IndexId=index, QueryText='vpn client')
            assert [r['DocumentId'] for r in result['ResultItems']] == ['vpn'] and result['TotalNumberOfResults'] == 1, result
            excerpt = result['ResultItems'][0]['DocumentExcerpt']
            assert [excerpt['Text'][h['BeginOffset']:h['EndOffset']] for h in excerpt['Highlights']] == ['VPN', 'client', 'VPN', 'client']
            assert [r['DocumentId'] for r in sdk.query(IndexId=index, QueryText='badge')['ResultItems']] == ['badge', 'vpn']
            passage = sdk.retrieve(IndexId=index, QueryText='annual leave')['ResultItems'][0]
            assert passage['DocumentId'] == 'leave' and passage['DocumentTitle'] == 'Leave policy', passage
            refused('ValidationException', sdk.batch_put_document, IndexId=index,
                    Documents=[{'Id': 'pdf', 'ContentType': 'PDF', 'Blob': b'%PDF'}])
            refused('ValidationException', sdk.query, IndexId=index, QueryText='vpn', QueryResultTypeFilter='ANSWER')
            # Another Region of the same team does not see the index. A participant
            # without permissions is covered by the catalog fixture runner.
            other = team.client('kendra', region='ap-northeast-1')
            refused('ResourceNotFoundException', other.query, IndexId=index, QueryText='vpn')
            # The documents survive a restart of the binary.
            team.stop()
            team.start()
            sdk = team.client('kendra')
            assert [r['DocumentId'] for r in sdk.query(IndexId=index, QueryText='restart')['ResultItems']] == ['vpn']
            with sync_playwright() as pw, pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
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
                choose(page, 'Catalog service', 'Amazon Kendra')
                page.get_by_role('link', name='handbook', exact=True).click()
                page.get_by_label('Document ID', exact=True).fill('console')
                page.get_by_label('Document title').fill('Console note')
                page.get_by_label('Document text').fill('The console adds a parking permit document.')
                page.get_by_role('button', name='Add document', exact=True).click()
                expect(page.get_by_text('Indexed console')).to_be_visible()
                page.get_by_label('Query text').fill('parking permit')
                page.get_by_role('button', name='Search', exact=True).click()
                expect(page.get_by_role('cell', name='console', exact=True)).to_be_visible()
                page.get_by_label('Document ID to check').fill('console')
                page.get_by_role('button', name='Check status', exact=True).click()
                expect(page.get_by_text('console: INDEXED')).to_be_visible()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not outside and not errors, (outside, errors)
                ctx.close()
            assert [r['DocumentId'] for r in sdk.query(IndexId=index, QueryText='parking')['ResultItems']] == ['console']
            sdk.batch_delete_document(IndexId=index, DocumentIdList=['console', 'vpn', 'leave', 'badge'])
            statuses = sdk.batch_get_document_status(IndexId=index, DocumentInfoList=[{'DocumentId': 'vpn'}])['DocumentStatusList']
            assert statuses == [{'DocumentId': 'vpn', 'DocumentStatus': 'NOT_FOUND'}], statuses
            sdk.delete_index(Id=index)
            assert sdk.list_indices()['IndexConfigurationSummaryItems'] == []
        finally:
            team.stop()
    print('Kendra ingest, Query and Retrieve ranking, refusals, Region isolation, restart, console add/search/status and cleanup passed.')


if __name__ == '__main__':
    main()

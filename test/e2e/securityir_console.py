"""Drive a self-managed Security Incident Response case through the real Cloudscape console and read it back with the SDK."""
import os
import re
import tempfile

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('security-ir')
            sdk.create_membership(membershipName='console-ir', incidentResponseTeam=[
                {'name': 'Alice', 'jobTitle': 'Lead', 'email': 'alice@example.com'},
                {'name': 'Bobby', 'jobTitle': 'Engineer', 'email': 'bob@example.com'}])
            case = sdk.create_case(resolverType='Self', title='Console case', description='d', engagementType='Investigation',
                                   reportedIncidentStartDate='2026-11-01T00:00:00Z', impactedAccounts=[],
                                   watchers=[{'email': 'w@example.com'}])['caseId']
            with pw.chromium.launch(executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1280, 'height': 900})
                errors = []
                assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(team.endpoint + '/_simulator/console/#/catalog')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^AWS Security Incident Response')).first.click()
                page.get_by_role('tab', name='Cases', exact=True).click()
                page.get_by_role('link', name=case).click()
                page.get_by_role('button', name='Move to Detection and Analysis').click()
                expect(page.get_by_text('Status updated')).to_be_visible()
                assert sdk.get_case(caseId=case)['caseStatus'] == 'Detection and Analysis'
                page.get_by_label('Watcher email').fill('new@example.com')
                page.get_by_role('button', name='Add watcher').click()
                expect(page.get_by_text('Watcher added')).to_be_visible()
                assert {w['email'] for w in sdk.get_case(caseId=case)['watchers']} == {'w@example.com', 'new@example.com'}
                page.get_by_role('button', name='Close case').click()
                page.get_by_role('button', name='Confirm close').click()
                expect(page.get_by_text('This case is closed and read-only.')).to_be_visible()
                assert sdk.get_case(caseId=case)['caseStatus'] == 'Closed'
                assert not errors, errors
                ctx.close()
        finally:
            team.stop()
    print('Security Incident Response case status, watcher and close actions in the console matched the SDK readback.')


if __name__ == '__main__':
    main()

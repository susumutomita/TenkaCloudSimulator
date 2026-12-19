"""Renew and revoke an AWS Certificate Manager certificate in the Cloudscape panel.

Run by hand (no CI step runs it): make build, then with boto3 and the Python
playwright package installed,
  CHROMIUM_EXECUTABLE=<chromium> <venv>/bin/python -B test/e2e/acm_certificate_console.py
Optional ACM_SHOTS=<directory> keeps screenshots at 1440x960 and 390x844.

The browser signs in with the team's local token and uses only same-origin
requests. The SDK issues a private certificate from a local Private CA root
and exports it; the panel renews it and then revokes it, and the SDK and a
Scalar Send of DescribeCertificate read the same stored state back. Both
widths are checked for horizontal overflow.
"""
import json
import os
from pathlib import Path
import re
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team
from reflow import assert_reflow

ROOT_TEMPLATE = 'arn:aws:acm-pca:::template/RootCACertificate/V1'
TARGET = 'CertificateManager.DescribeCertificate'


def active_root(team):
    pca = team.client('acm-pca')
    root = pca.create_certificate_authority(CertificateAuthorityType='ROOT', CertificateAuthorityConfiguration={
        'KeyAlgorithm': 'EC_prime256v1', 'SigningAlgorithm': 'SHA256WITHECDSA', 'Subject': {'CommonName': 'Console Root'}})['CertificateAuthorityArn']
    csr = pca.get_certificate_authority_csr(CertificateAuthorityArn=root)['Csr']
    issued = pca.issue_certificate(CertificateAuthorityArn=root, Csr=csr, SigningAlgorithm='SHA256WITHECDSA', TemplateArn=ROOT_TEMPLATE,
                                   Validity={'Value': 3650, 'Type': 'DAYS'})['CertificateArn']
    pem = pca.get_certificate(CertificateAuthorityArn=root, CertificateArn=issued)['Certificate']
    pca.import_certificate_authority_certificate(CertificateAuthorityArn=root, Certificate=pem)
    return root


def scalar_describe(context, team, arn):
    """Reads the certificate through the embedded API reference's Send button."""
    with context.new_page() as page:
        spec_url = team.endpoint + '/_simulator/docs/catalog/acm.json'
        with page.expect_response(lambda r: r.url == spec_url) as loaded:
            page.goto(team.endpoint + '/_simulator/docs/catalog.html?api=acm')
        operation = loaded.value.json()['paths']['/']['post']
        page.get_by_role('link', name='post /', exact=True).click()
        page.get_by_test_id('example-picker').click()
        page.get_by_role('option', name='X-Amz-Target: ' + TARGET, exact=True).click()
        page.get_by_role('button', name='Test Request (post /)', exact=True).click()
        dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        request = dialog.get_by_role('region', name='Request: ' + operation['summary'], exact=True)
        request.get_by_role('tab', name='Headers', exact=True).press('Enter')
        row = request.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
        row.get_by_role('button', name=re.compile('^CertificateManager')).click()
        page.get_by_role('menuitem', name=TARGET, exact=True).click()
        expect(row.get_by_role('checkbox')).to_be_checked()
        request.get_by_role('tab', name='Body', exact=True).press('Enter')
        editor = request.locator('.cm-content[contenteditable=true]:visible')
        editor.click()
        editor.press('ControlOrMeta+a')
        payload = {'CertificateArn': arn}
        page.keyboard.insert_text(json.dumps(payload))
        with page.expect_response(lambda r: r.url == team.endpoint + '/' and r.request.method == 'POST') as sent:
            dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
        response = sent.value
        assert response.status == 200 and response.request.post_data_json == payload
        assert response.request.header_value('x-amz-target') == TARGET
        return response.json()['Certificate']


def check_acm_certificate_console(browser, team, shots=None):
    acm = team.client('acm')
    root = active_root(team)
    arn = acm.request_certificate(DomainName='console.lab.example', CertificateAuthorityArn=root, KeyAlgorithm='EC_prime256v1')['CertificateArn']
    acm.export_certificate(CertificateArn=arn, Passphrase=b'passphrase')
    serial = acm.describe_certificate(CertificateArn=arn)['Certificate']['Serial']
    context = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
    try:
        origin = urlsplit(team.endpoint)
        context.route('**/*', lambda route: route.continue_() if urlsplit(route.request.url)[:2] == origin[:2] else route.abort())
        assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
        page = context.new_page()
        page.goto(team.endpoint + '/_simulator/console/')
        page.get_by_role('button', name='Services', exact=True).click()
        page.get_by_role('menuitem', name='Service catalog', exact=True).click()
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        page.get_by_role('option', name=re.compile(r'^AWS Certificate Manager \d')).click()
        page.get_by_role('link', name=re.compile(re.escape(arn.split('/')[-1]) + '|console\\.lab\\.example')).first.click()
        # The panel's key-value pairs are dd elements; the generic detail above is not.
        value = lambda text: page.locator('dd').filter(has_text=re.compile('^' + re.escape(text) + '$'))
        expect(value('ELIGIBLE')).to_be_visible()
        page.get_by_role('button', name='Renew', exact=True).click()
        expect(page.get_by_text('Certificate renewed')).to_be_visible()
        renewed = acm.describe_certificate(CertificateArn=arn)['Certificate']
        assert renewed['Serial'] != serial, renewed
        # The panel and the generic detail above it show the renewed serial.
        expect(value(renewed['Serial'])).to_be_visible()
        expect(page.get_by_text(serial, exact=True)).to_have_count(0)
        assert_reflow(page)
        if shots:
            page.screenshot(path=str(Path(shots) / 'acm-certificate-1440.png'), full_page=True)

        page.get_by_role('button', name=re.compile('^Revocation reason')).click()
        page.get_by_role('option', name='SUPERSEDED', exact=True).click()
        page.get_by_role('button', name='Revoke', exact=True).click()
        expect(page.get_by_text('Certificate revoked')).to_be_visible()
        expect(value('REVOKED')).to_be_visible()
        expect(value('SUPERSEDED')).to_be_visible()
        expect(page.get_by_role('button', name='Renew', exact=True)).to_be_disabled()
        detail = acm.describe_certificate(CertificateArn=arn)['Certificate']
        assert detail['Status'] == 'REVOKED' and detail['RevocationReason'] == 'SUPERSEDED', detail
        sent = scalar_describe(context, team, arn)
        assert sent['Status'] == 'REVOKED' and sent['Serial'] == renewed['Serial'], sent

        page.set_viewport_size({'width': 390, 'height': 844})
        assert_reflow(page)
        expect(value('REVOKED')).to_be_visible()
        if shots:
            page.screenshot(path=str(Path(shots) / 'acm-certificate-390.png'), full_page=True)
    finally:
        context.close()
        acm.delete_certificate(CertificateArn=arn)


if __name__ == '__main__':
    executable = Path(os.environ['CHROMIUM_EXECUTABLE']).resolve(strict=True)
    with TemporaryDirectory(prefix='acm-browser-') as directory, sync_playwright() as playwright:
        team = Team(directory)
        team.start()
        try:
            with playwright.chromium.launch(
                    executable_path=str(executable), chromium_sandbox=True,
                    args=['--proxy-server=http://127.0.0.1:9', '--proxy-bypass-list=127.0.0.1',
                          '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']) as browser:
                check_acm_certificate_console(browser, team, os.environ.get('ACM_SHOTS'))
        finally:
            team.stop()
    print('ACM renewal and revocation in the console at 1440x960 and 390x844, SDK readback and Scalar Send passed')

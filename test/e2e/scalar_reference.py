"""Send requests from the embedded API reference of a running team, as a learner does.

    with Reference(team) as reference:
        reference.rest('fis', 'GetExperiment', 'GET', '/experiments/{id}', {'id': experiment})
        reference.target('datasync', 'DescribeTaskExecution', {'TaskExecutionArn': execution})
        with reference.console('AWS Fault Injection Service') as page:
            ...

A request is made in Chromium from the page of the model with the login cookie
only: no signature, no token and no edited routing header. Each call returns
the decoded JSON answer. CHROMIUM_EXECUTABLE may name the browser binary.
"""
from contextlib import contextmanager
import json
import os
import re
from urllib.parse import parse_qsl, unquote, urlsplit
from xml.etree import ElementTree

from playwright.sync_api import expect, sync_playwright


def xml(response):
    """The document of a Query answer without its namespace."""
    return ElementTree.fromstring(re.sub(r' xmlns="[^"]*"', '', response.text(), count=1))


class Reference:
    def __init__(self, team, playwright=None):
        # A script that already runs Playwright passes it: one thread has one.
        self.team, self.given = team, playwright

    def __enter__(self):
        self.playwright = self.given or sync_playwright().start()
        try:
            self.browser = self.playwright.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1', executable_path=os.environ.get('CHROMIUM_EXECUTABLE'))
            self.context = self.browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
            login = self.context.request.post(self.team.endpoint + '/_simulator/login', form={'token': self.team.token}, max_redirects=0)
            assert login.status == 303, login.status
        except BaseException:
            self.playwright.stop()
            raise
        return self

    def __exit__(self, *_):
        self.browser.close()
        if not self.given:
            self.playwright.stop()

    @contextmanager
    def console(self, title):
        """The catalog page of the console with the service chosen; page errors fail the script."""
        page, errors = self.context.new_page(), []
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(self.team.endpoint + '/_simulator/console/#/catalog')
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        # The option reads "<title> <bound> / <official>"; other titles share the prefix.
        page.get_by_role('option', name=re.compile('^' + re.escape(title) + ' [0-9]')).click()
        yield page
        assert not errors, errors
        page.close()

    def _page(self, model):
        page = self.context.new_page()
        page.sent, page.errors = [], []
        page.on('pageerror', lambda error: page.errors.append(str(error)))
        page.on('request', lambda r: page.sent.append(r) if not urlsplit(r.url).path.startswith('/_simulator/') else None)
        page.goto(f'{self.team.endpoint}/_simulator/docs/catalog.html?api={model}')
        return page

    def _body(self, page, area, body):
        area.get_by_role('tab', name='Body', exact=True).press('Enter')
        editor = area.locator('.cm-content[contenteditable=true]:visible')
        editor.click()
        editor.press('ControlOrMeta+a')
        page.keyboard.insert_text(json.dumps(body))

    def _send(self, page, dialog, method, path, body, status, decode=lambda response: response.json()):
        assert not page.sent, 'the reference sent a request before Send'
        with page.expect_response(lambda r: unquote(urlsplit(r.url).path) == path and r.request.method == method) as observed:
            dialog.get_by_role('button', name=re.compile(f'^Send {method.lower()} request to ')).click()
        response, request = observed.value, observed.value.request
        assert len(page.sent) == 1 and not page.errors, (page.sent, page.errors)
        assert request.header_value('cookie') and not request.header_value('authorization') and not request.header_value('x-simulator-token')
        assert body is None or (dict(parse_qsl(request.post_data)) if decode is xml else request.post_data_json) == body, request.post_data
        assert response.status == status, (response.status, response.text())
        out = decode(response)
        page.close()
        return out

    def rest(self, model, operation, method, template, params=None, body=None, headers=None, status=200):
        """Fill the path parameters, optional headers and the body of a REST entry and send it."""
        page = self._page(model)
        page.get_by_text(operation, exact=True).first.click()
        page.get_by_role('button', name=f'Test Request ({method.lower()} {template})', exact=True).click()
        dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        path = template.partition('#')[0]
        for name, value in {**(params or {}), **(headers or {})}.items():
            row = dialog.get_by_role('row').filter(has=page.get_by_role('checkbox', name=f'Include {name} in request', exact=True))
            field = row.get_by_role('combobox', name='Value', exact=True)
            field.fill(value)
            field.press('Tab')
            expect(field).to_have_text(value)
            path = path.replace('{' + name + '}', value)
        if body is not None:
            self._body(page, dialog.get_by_role('region', name='Request: ' + operation, exact=True), body)
        return self._send(page, dialog, method, path, body, status)

    def query(self, model, operation, version, status=200):
        """Send the entry of an operation of a Query service as it is served, and return the XML answer."""
        page = self._page(model)
        page.get_by_text(operation, exact=True).first.click()
        page.get_by_role('button', name=re.compile(r'^Test Request ?\(post .#Action=' + operation + r'\)$')).click()
        dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        expect(dialog.get_by_text('X-Simulator-Service').first).to_be_visible()
        return self._send(page, dialog, 'POST', '/', {'Action': operation, 'Version': version}, status, xml)

    def target(self, model, operation, body, status=200):
        """Choose the X-Amz-Target of an operation of a JSON service, write the body and send it."""
        page = self._page(model)
        page.get_by_role('link', name='post /', exact=True).click()
        page.get_by_test_id('example-picker').click()
        option = page.get_by_role('option', name=re.compile(r'^X-Amz-Target: .*\.' + operation + '$'))
        target = option.inner_text().removeprefix('X-Amz-Target: ')
        option.click()
        page.get_by_role('button', name='Test Request (post /)', exact=True).click()
        dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
        area = dialog.get_by_role('region', name=re.compile('^Request: '))
        area.get_by_role('tab', name='Headers', exact=True).press('Enter')
        row = area.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
        row.get_by_role('button', name=re.compile('^' + re.escape(target.rpartition('.')[0]) + r'\.')).click()
        page.get_by_role('menuitem', name=target, exact=True).click()
        expect(row.get_by_role('checkbox')).to_be_checked()
        self._body(page, area, body)
        return self._send(page, dialog, 'POST', '/', body, status)

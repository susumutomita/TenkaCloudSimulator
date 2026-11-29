"""Read operator model aliases and saved DRAFT guardrails on two real local CLIs."""
from contextlib import closing
import json
import os
import re
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from bedrock_runtime import REPORTS, control_client, error, free_port, runtime_client, simulator

MODEL = 'local.workshop:1'
PEER = 'local.peer'
GUARD = 'catalog-workshop-guard'
ARN = 'arn:aws:bedrock:us-east-1::foundation-model/'


def mapping(alias):
    # No backend process is required or set up for read-only catalog metadata.
    return ['--bedrock-runtime-backend', 'ollama', '--bedrock-ollama-url', 'http://127.0.0.1:%d' % free_port(),
            '--bedrock-model', alias + '=workshop:latest', '--bedrock-model', 'us.anthropic.example=workshop:latest']


def row(alias):
    return {'modelId': alias, 'modelArn': ARN + alias}


def inventory(control, alias):
    assert control.list_foundation_models()['modelSummaries'] == [row(alias)]
    for identifier in (alias, ARN + alias):
        assert control.get_foundation_model(modelIdentifier=identifier)['modelDetails'] == row(alias)
    assert error(lambda: control.get_foundation_model(modelIdentifier='us.anthropic.example')) == (404, 'ResourceNotFoundException')
    assert error(lambda: control.list_foundation_models(byProvider='Example')) == (400, 'ValidationException')


def browser_reads(browser, url, token):
    with browser.new_context(locale='en-US', service_workers='block') as ctx:
        outside = []
        def local_only(route):
            request = urlsplit(route.request.url)
            if (request.scheme, request.netloc) == ('http', urlsplit(url).netloc):
                route.continue_()
            else:
                outside.append(request.hostname)
                route.abort()
        ctx.route('**/*', local_only)
        login = ctx.request.post(url + '/_simulator/login', form={'token': token}, max_redirects=0)
        assert login.status == 303
        login.dispose()
        console = ctx.new_page()
        console.goto(url + '/_simulator/console/')
        console.get_by_role('button', name='Services', exact=True).click()
        console.get_by_role('menuitem', name='Service catalog', exact=True).click()
        console.get_by_role('button', name=re.compile('^Catalog service')).click()
        console.get_by_role('option', name=re.compile(r'^Amazon Bedrock(?:\s|$)(?!AgentCore)')).first.click()
        expect(console.get_by_role('link', name=GUARD, exact=True)).to_be_visible()
        with console.expect_response(lambda r: r.url == url+'/foundation-models' and r.request.method == 'GET') as listed:
            console.get_by_role('tab', name=re.compile('foundation model', re.I)).click()
        assert listed.value.status == 200 and listed.value.json()['modelSummaries'] == [row(MODEL)]
        with console.expect_response(lambda r: r.url.startswith(url+'/foundation-models/') and r.request.method == 'GET') as detail:
            console.get_by_role('link', name=MODEL, exact=True).click()
        assert detail.value.status == 200 and detail.value.json()['modelDetails'] == row(MODEL)
        expect(console.get_by_text(ARN + MODEL, exact=True).first).to_be_visible()
        assert console.get_by_role('button', name='Edit', exact=True).count() == 0
        assert console.get_by_role('button', name='Add tag', exact=True).count() == 0

        scalar = ctx.new_page()
        scalar.goto(url+'/_simulator/docs/catalog.html?api=bedrock')
        expect(scalar.get_by_text('Amazon Bedrock (simulator catalog)', exact=True).first).to_be_visible()
        scalar.get_by_text('ListFoundationModels', exact=True).first.click()
        scalar.get_by_role('button', name='Test Request (get /foundation-models)', exact=True).click()
        with scalar.expect_response(lambda r: r.url == url+'/foundation-models' and r.request.method == 'GET') as result:
            scalar.get_by_role('button', name=re.compile('^Send get request to ')).click()
        response = result.value
        assert response.status == 200 and response.request.header_value('x-simulator-service') == 'bedrock'
        assert response.json()['modelSummaries'] == [row(MODEL)]
        expect(scalar.locator('.response-section-content-body').filter(
            has=scalar.get_by_role('link', name='Download Response Body', exact=True))).to_contain_text(MODEL)
        assert not outside


def main():
    with TemporaryDirectory() as a, TemporaryDirectory() as b, TemporaryDirectory() as disabled:
        with simulator(disabled, []) as (url, token), closing(control_client(url, token)) as control, closing(runtime_client(url, token)) as runtime:
            assert control.list_foundation_models()['modelSummaries'] == []
            assert error(lambda: control.get_foundation_model(modelIdentifier=MODEL)) == (404, 'ResourceNotFoundException')
            assert error(lambda: runtime.invoke_model(modelId=MODEL, body=b'{}', contentType='application/json')) == (501, 'UnknownOperationException')
        with simulator(b, mapping(PEER)) as (peer_url, peer_token), closing(control_client(peer_url, peer_token)) as peer:
            inventory(peer, PEER)
            flags = mapping(MODEL)
            with simulator(a, flags) as (url, token), closing(control_client(url, token)) as control:
                assert token != peer_token
                inventory(control, MODEL)
                assert error(lambda: peer.get_foundation_model(modelIdentifier=MODEL)) == (404, 'ResourceNotFoundException')
                guard = control.create_guardrail(name=GUARD, blockedInputMessaging='Input blocked.', blockedOutputsMessaging='Output blocked.')
                ident = guard['guardrailId']
                control.update_guardrail(guardrailIdentifier=ident, name=GUARD, description='saved after update',
                                         blockedInputMessaging='Updated input.', blockedOutputsMessaging='Updated output.')
                assert peer.list_guardrails()['guardrails'] == []
            with simulator(a, flags) as (url, token), closing(control_client(url, token)) as control:
                inventory(control, MODEL)
                saved = control.get_guardrail(guardrailIdentifier=ident, guardrailVersion='DRAFT')
                assert saved['description'] == 'saved after update' and saved['version'] == 'DRAFT'
                with sync_playwright() as pw:
                    with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                        browser_reads(browser, url, token)
                control.delete_guardrail(guardrailIdentifier=ident)
                assert control.list_guardrails()['guardrails'] == []
                assert error(lambda: control.get_guardrail(guardrailIdentifier=ident)) == (404, 'ResourceNotFoundException')
                inventory(peer, PEER)
            with simulator(a, []) as (url, token), closing(control_client(url, token)) as control:
                assert control.list_foundation_models()['modelSummaries'] == [] and control.list_guardrails()['guardrails'] == []
    REPORTS.mkdir(parents=True, exist_ok=True)
    (REPORTS/'bedrock-local-catalog.json').write_text(json.dumps({'modelIds': [MODEL, PEER], 'signedSDK': True,
        'consoleListAndRead': True, 'scalarListSend': True, 'twoTeamProcesses': True, 'guardrailDRAFTReopenAndCleanup': True,
        'disabledInvokeRejected': True, 'inferenceExecuted': False}, indent=2) + '\n')


if __name__ == '__main__':
    main()

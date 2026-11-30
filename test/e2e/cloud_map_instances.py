"""Exercise Cloud Map HTTP discovery through the real AWS SDK, Cloudscape and Scalar."""
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team


def run(team, browser):
    client = team.client('servicediscovery')
    client.meta.config.inject_host_prefix = False
    receipt = client.create_http_namespace(Name='browser-apps')['OperationId']
    ns = client.get_operation(OperationId=receipt)['Operation']['Targets']['NAMESPACE']
    service = client.create_service(Name='browser-service', NamespaceId=ns, Type='HTTP',
                                    HealthCheckCustomConfig={'FailureThreshold': 1})['Service']
    context = browser.new_context(viewport={'width': 1440, 'height': 900}, service_workers='block')
    external = []

    def route(request):
        if urlsplit(request.request.url).netloc == urlsplit(team.endpoint).netloc:
            return request.continue_()
        external.append(urlsplit(request.request.url).netloc)
        return request.abort()

    context.route('**/*', route)
    context.set_default_timeout(12000)
    assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token},
                                max_redirects=0).status == 303
    page = context.new_page()
    page.goto(team.endpoint + '/_simulator/console/')
    page.get_by_role('button', name='Services', exact=True).click()
    page.get_by_role('menuitem', name='Service catalog', exact=True).click()
    page.get_by_role('button', name=re.compile('^Catalog service')).click()
    page.get_by_role('option', name=re.compile('^AWS Cloud Map')).click()
    page.get_by_role('tab', name='Services', exact=True).click()
    page.get_by_role('row').filter(has_text='browser-service').get_by_role('link').first.click()
    expect(page.get_by_role('heading', name='Service instances')).to_be_visible()
    page.get_by_label('Instance ID', exact=True).fill('from-browser')
    attrs = page.get_by_label('Instance attributes (JSON)', exact=True)
    attrs.fill('{"color":')
    button = page.get_by_role('button', name='Register instance', exact=True)
    button.focus()
    button.press('Enter')
    expect(page.get_by_text(re.compile('Unexpected end of JSON input|Enter a JSON object with string values'))).to_be_visible()
    assert not client.list_instances(ServiceId=service['Id'])['Instances']
    attrs.fill('{"color":"blue"}')
    button.press('Enter')
    row = page.get_by_role('row').filter(has_text='from-browser')
    expect(row).to_contain_text('HEALTHY')
    assert client.get_instance(ServiceId=service['Id'], InstanceId='from-browser')['Instance']['Attributes'] == {'color': 'blue'}
    for width in (1440, 390):
        page.set_viewport_size({'width': width, 'height': 900})
        expect(row).to_contain_text('blue')
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth + 1')
        if out := os.getenv('CLOUDMAP_BROWSER_REPORTS'):
            folder = Path(out)
            folder.mkdir(exist_ok=True)
            page.screenshot(path=folder / f'cloud-map-{width}.png')
            if axe := os.getenv('AXE_CORE'):
                page.evaluate(Path(axe).read_text())
                violations = page.evaluate("""async () => (await axe.run(document, {runOnly: {type: 'tag',
                    values: ['wcag2a','wcag2aa','wcag21aa']}})).violations.map(v => ({id:v.id,
                    targets:v.nodes.map(n=>n.target)}))""")
                (folder / f'axe-{width}.json').write_text(json.dumps(violations))
                assert not violations, violations
    # A genuine POST issued by the shipped Scalar client must return the same membership.
    docs = context.new_page()
    docs.goto(team.endpoint + '/_simulator/docs/catalog.html?api=servicediscovery')
    docs.get_by_role('button', name='Test Request (post /)', exact=True).click()
    dialog = docs.get_by_role('dialog').filter(has=docs.get_by_role('button', name='Close Client', exact=True))
    area = dialog.get_by_role('region', name=re.compile('^Request:'))
    area.get_by_role('tab', name='Headers', exact=True).press('Enter')
    header = area.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
    header.get_by_role('button', name=re.compile('^Route53AutoNaming_v20170314[.]')).click()
    target = 'Route53AutoNaming_v20170314.DiscoverInstances'
    docs.get_by_role('menuitem', name=target, exact=True).click()
    expect(header.get_by_role('checkbox')).to_be_checked()
    area.get_by_role('tab', name='Body', exact=True).press('Enter')
    editor = area.locator('.cm-content[contenteditable=true]:visible')
    editor.click()
    editor.press('ControlOrMeta+a')
    payload = {'NamespaceName':'browser-apps', 'ServiceName':'browser-service', 'HealthStatus':'ALL'}
    docs.keyboard.insert_text(json.dumps(payload))
    with docs.expect_response(lambda r: r.url == team.endpoint + '/' and r.request.method == 'POST') as sent:
        dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
    assert sent.value.status == 200, sent.value.text()
    assert sent.value.request.all_headers()['x-amz-target'] == target
    assert sent.value.json() == {k:v for k,v in client.discover_instances(**payload).items() if k!='ResponseMetadata'}
    row.get_by_role('button', name='Mark unhealthy', exact=True).press('Enter')
    expect(page.get_by_text('Health update accepted. Refresh after 30 seconds.')).to_be_visible()
    row.get_by_role('button', name='Deregister', exact=True).press('Enter')
    expect(row).to_have_count(0)
    assert client.discover_instances(**payload)['Instances'] == []
    client.delete_service(Id=service['Id'])
    deletion = client.delete_namespace(Id=ns)['OperationId']
    assert client.get_operation(OperationId=deletion)['Operation']['Status'] == 'SUCCESS'
    assert client.list_namespaces()['Namespaces'] == [] and not external
    context.close()


if __name__ == '__main__':
    with tempfile.TemporaryDirectory(prefix='tcsim-cloudmap-ui-') as root, sync_playwright() as pw:
        owner = Team(root)
        owner.start()
        try:
            browser = pw.chromium.launch(executable_path=os.getenv('CHROMIUM_PATH', '/usr/bin/chromium'),
                                         headless=True, chromium_sandbox=True,
                                         args=['--disable-background-networking', '--disable-component-update'])
            try:
                run(owner, browser)
                print('Cloud Map real SDK, two-width Cloudscape, Scalar Send and cleanup passed')
            finally:
                browser.close()
        finally:
            owner.stop()

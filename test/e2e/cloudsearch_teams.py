"""Drive CloudSearch for two teams, two domains each, through boto3, the console and Scalar Send.

Each team is a separate simulator process with its own SQLite file and token
authority. The script checks: separate state with the same domain names,
per-domain search, a refused batch that stores nothing and its retry, update and
delete, a participant identity with allow, explicit deny and default deny on the
document and search endpoints, a token of the other team, an endpoint of
another domain or purpose, a restart of both teams, a Scalar Send readback of
DescribeDomains and DescribeIndexFields, the console panel at 1440x960 and
390x844, and cleanup.

Run by hand against dist/tenkacloud-simulator (CI does not run this script).
Needs boto3, playwright and a Chromium binary (CHROMIUM_EXECUTABLE;
CHROMIUM_NO_SANDBOX=1 when running as root).
"""
import os
import re
import socket
import tempfile
from pathlib import Path
from urllib.parse import parse_qsl, urlsplit
from xml.etree import ElementTree

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team, call
from cloudsearch_documents import data_client, ids, refused

NS = {'c': 'http://cloudsearch.amazonaws.com/doc/2013-01-01/'}
DOMAINS = ('example', 'movies')
DOCUMENTS = {
    'a': {'example': [('e1', 'alpha harbor'), ('e2', 'alpha ridge')], 'movies': [('m1', 'alpha heist')]},
    'b': {'example': [('x1', 'bravo harbor')], 'movies': [('y1', 'bravo heist'), ('y2', 'alpha comet')]},
}


def batch(*operations):
    """A JSON document batch built from (type, id, title-or-None) tuples."""
    parts = []
    for kind, doc, title in operations:
        if kind == 'add':
            parts.append('{"type":"add","id":"%s","fields":{"title":"%s"}}' % (doc, title))
        else:
            parts.append('{"type":"delete","id":"%s"}' % doc)
    return ('[' + ','.join(parts) + ']').encode()


def configure(team, name):
    """Create a deployed domain with one returned text field and return its endpoints."""
    config = team.client('cloudsearch')
    call(config, 'create_domain', DomainName=name)
    call(config, 'define_index_field', DomainName=name, IndexField={'IndexFieldName': 'title', 'IndexFieldType': 'text'})
    assert call(config, 'index_documents', DomainName=name)['FieldNames'] == ['title']
    domain = call(config, 'describe_domains', DomainNames=[name])['DomainStatusList'][0]
    return domain['DocService']['Endpoint'], domain['SearchService']['Endpoint']


def clients(team, endpoints, token=None):
    """Document and search clients for every domain of a team, optionally as another identity."""
    view = Team.__new__(Team)
    view.__dict__.update(team.__dict__)
    view.token = token or team.token
    return {name: (data_client(view, doc, 'cloudsearchdomain'), data_client(view, search, 'cloudsearchdomain'))
            for name, (doc, search) in endpoints.items()}


def snapshot(team, endpoints):
    """Every document id visible in each domain of a team, by searching its distinct words."""
    found = {}
    for name, (_, search) in clients(team, endpoints).items():
        hits = set()
        for word in ('alpha', 'bravo', 'charlie'):
            hits.update(ids(search.search(query=word, size=100)))
        found[name] = sorted(hits)
    return found


def interrupted_upload(team, doc_endpoint, body):
    """Send a complete, valid batch, announce 20 bytes more than it holds, then close the connection."""
    parts = urlsplit(doc_endpoint)
    head = (f'POST {parts.path}/2013-01-01/documents/batch HTTP/1.1\r\nHost: {parts.netloc}\r\n'
            f'X-Simulator-Token: {team.token}\r\nX-Simulator-Service: cloudsearch\r\nX-Simulator-Region: us-east-1\r\n'
            f'Content-Type: application/json\r\nContent-Length: {len(body) + 20}\r\nConnection: close\r\n\r\n')
    with socket.create_connection((parts.hostname, parts.port), timeout=5) as connection:
        connection.sendall(head.encode() + body)
        connection.shutdown(socket.SHUT_WR)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    return reply.split(b'\r\n', 1)[0]


def browser_context(browser, team, viewport):
    context = browser.new_context(service_workers='block', viewport=viewport)
    outside = []

    def guard(route):
        parts = urlsplit(route.request.url)
        if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
            route.continue_()
        else:
            outside.append(parts.hostname)
            route.abort()
    context.route('**/*', guard)
    assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
    return context, outside


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).first.click()


def scalar_send(page, operation):
    """Open the operation's Test Request in the served reference and press Send once."""
    page.get_by_text(operation, exact=True).first.click()
    page.get_by_role('button', name=re.compile(r'^Test Request ?\(post .#Action=' + operation + r'\)$')).click()
    expect(page.get_by_text('X-Simulator-Service').first).to_be_visible()
    page.wait_for_timeout(500)
    with page.expect_response(lambda r: r.request.method == 'POST' and urlsplit(r.url).path == '/') as pending:
        page.get_by_role('button', name=re.compile('^Send post request to ')).click()
    response = pending.value
    request = response.request
    headers = request.all_headers()
    assert headers['x-simulator-service'] == 'cloudsearch' and headers.get('cookie'), headers
    assert {'x-simulator-token', 'authorization'}.isdisjoint(headers), headers
    fields = dict(parse_qsl(request.post_data, strict_parsing=True))
    assert fields['Action'] == operation and fields['Version'] == '2013-01-01', fields
    assert response.status == 200, (response.status, response.text())
    page.keyboard.press('Escape')
    return fields, ElementTree.fromstring(response.body())


def browser_readback(browser, team, endpoints):
    """The console and the Scalar reference read the same stored domains the SDK wrote."""
    sdk = {d['DomainName']: d for d in team.client('cloudsearch').describe_domains()['DomainStatusList']}
    context, outside = browser_context(browser, team, {'width': 1440, 'height': 960})
    errors = []
    try:
        reference = context.new_page()
        reference.on('pageerror', lambda error: errors.append(str(error)))
        reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=cloudsearch')
        fields, root = scalar_send(reference, 'DescribeDomains')
        assert set(fields) == {'Action', 'Version'}, fields
        rows = root.findall('c:DescribeDomainsResult/c:DomainStatusList/c:member', NS)
        assert sorted(r.findtext('c:DomainName', namespaces=NS) for r in rows) == sorted(DOMAINS)
        for row in rows:
            name = row.findtext('c:DomainName', namespaces=NS)
            assert row.findtext('c:ARN', namespaces=NS) == sdk[name]['ARN']
            assert row.findtext('c:DocService/c:Endpoint', namespaces=NS) == endpoints[name][0] == sdk[name]['DocService']['Endpoint']
            assert row.findtext('c:SearchService/c:Endpoint', namespaces=NS) == endpoints[name][1]
            assert row.findtext('c:RequiresIndexDocuments', namespaces=NS) == 'false'
        # The reference's own example names the domain "example", which this team created.
        fields, root = scalar_send(reference, 'DescribeIndexFields')
        assert fields.get('DomainName') == 'example', fields
        names = [m.findtext('c:Options/c:IndexFieldName', namespaces=NS)
                 for m in root.findall('c:DescribeIndexFieldsResult/c:IndexFields/c:member', NS)]
        assert names == ['title'], names
        reference.close()

        page = context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/catalog')
        choose(page, 'Catalog service', 'Amazon CloudSearch')
        page.get_by_label('Domain name').fill('movies')
        page.get_by_role('button', name='Load domain', exact=True).click()
        expect(page.get_by_text(endpoints['movies'][1], exact=True)).to_be_visible()
        expect(page.get_by_text(endpoints['movies'][0], exact=True)).to_be_visible()
        expect(page.get_by_role('cell', name='title', exact=True)).to_be_visible()
        page.screenshot(path=str(Path(os.environ.get('CLOUDSEARCH_SCREENSHOTS', tempfile.gettempdir())) / 'cloudsearch-1440.png'))
        page.set_viewport_size({'width': 390, 'height': 844})
        expect(page.get_by_text(endpoints['movies'][1], exact=True)).to_be_visible()
        assert page.locator('html').evaluate('el => el.scrollWidth <= window.innerWidth + 1')
        page.screenshot(path=str(Path(os.environ.get('CLOUDSEARCH_SCREENSHOTS', tempfile.gettempdir())) / 'cloudsearch-390.png'))
        assert not outside and not errors, (outside, errors)
    finally:
        context.close()


def denial(team, endpoints):
    """A participant identity gets exactly what its policy allows on each domain."""
    arn = 'arn:aws:cloudsearch:us-east-1:000000000000:domain/'
    team.control('PUT', '/_simulator/v1/iam/principals/searcher/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['cloudsearch:search', 'cloudsearch:DescribeDomains'], 'Resource': '*'},
        {'Effect': 'Allow', 'Action': 'cloudsearch:document', 'Resource': arn + 'example'},
        {'Effect': 'Deny', 'Action': 'cloudsearch:search', 'Resource': arn + 'movies'}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'searcher'})['AccessToken']
    before = snapshot(team, endpoints)
    limited = clients(team, endpoints, token)
    assert ids(limited['example'][1].search(query='alpha')) == ['e1', 'e2']
    refused(lambda: limited['movies'][1].search(query='alpha'), 'AccessDeniedException', 403)  # explicit deny
    refused(lambda: limited['movies'][0].upload_documents(documents=batch(('add', 'm9', 'charlie')),
                                                          contentType='application/json'), 'AccessDeniedException', 403)  # no allow
    result = limited['example'][0].upload_documents(documents=batch(('add', 'e3', 'charlie')), contentType='application/json')
    assert result['adds'] == 1, result
    refused(lambda: team.client('cloudsearch', token=token).delete_domain(DomainName='movies'), 'AccessDenied', 403)
    after = snapshot(team, endpoints)
    assert after['movies'] == before['movies'] and after['example'] == before['example'] + ['e3'], (before, after)
    limited['example'][0].upload_documents(documents=batch(('delete', 'e3', None)), contentType='application/json')
    assert snapshot(team, endpoints) == before


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        teams = {}
        for key in ('a', 'b'):
            (Path(directory) / key).mkdir()
            teams[key] = Team(Path(directory) / key)
        try:
            for team in teams.values():
                team.start()
            assert teams['a'].token != teams['b'].token and teams['a'].database != teams['b'].database
            endpoints = {key: {name: configure(team, name) for name in DOMAINS} for key, team in teams.items()}
            for key, team in teams.items():
                for name, (docs, _) in clients(team, endpoints[key]).items():
                    rows = DOCUMENTS[key][name]
                    result = docs.upload_documents(documents=batch(*[('add', d, t) for d, t in rows]), contentType='application/json')
                    assert result['status'] == 'success' and result['adds'] == len(rows), result
            expected = {key: {name: sorted(d for d, _ in rows) for name, rows in domains.items()} for key, domains in DOCUMENTS.items()}
            assert {key: snapshot(team, endpoints[key]) for key, team in teams.items()} == expected

            # Each domain answers only for its own documents; same names in team B hold B's documents.
            a, b = clients(teams['a'], endpoints['a']), clients(teams['b'], endpoints['b'])
            assert ids(a['example'][1].search(query='harbor')) == ['e1']
            assert ids(a['movies'][1].search(query='harbor')) == []
            assert ids(b['example'][1].search(query='harbor')) == ['x1']
            assert ids(b['movies'][1].search(query='alpha')) == ['y2']

            # A token of team A is not accepted by team B's process; a document endpoint does not search.
            a_on_b = clients(teams['b'], endpoints['b'], teams['a'].token)
            try:
                a_on_b['movies'][1].search(query='alpha')
                raise AssertionError('team B accepted the token of team A')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401, error.response
            swapped = clients(teams['a'], {'movies': endpoints['a']['movies'][::-1]})['movies']
            refused(lambda: swapped[1].search(query='alpha'), 'SearchException', 404)
            refused(lambda: swapped[0].upload_documents(documents=batch(('add', 'z1', 'alpha')),
                                                        contentType='application/json'), 'SearchException', 404)  # unknown path
            other_domain = clients(teams['a'], {'x': (endpoints['a']['movies'][0].replace('/movies/', '/nosuch/'),
                                                      endpoints['a']['movies'][1].replace('/movies/', '/nosuch/'))})['x']
            refused(lambda: other_domain[1].search(query='alpha'), 'SearchException', 404)

            # A refused batch stores nothing; the corrected batch applies every operation in order.
            docs = a['movies'][0]
            bad = b'[{"type":"add","id":"m2","fields":{"title":"alpha sequel"}},{"type":"add","id":"m3","fields":{"plot":"alpha"}}]'
            refused(lambda: docs.upload_documents(documents=bad, contentType='application/json'), 'DocumentServiceException', 400)
            assert snapshot(teams['a'], endpoints['a'])['movies'] == ['m1']
            result = docs.upload_documents(documents=batch(('add', 'm2', 'alpha sequel'), ('add', 'm3', 'charlie prequel')),
                                           contentType='application/json')
            assert result['adds'] == 2 and result['deletes'] == 0, result
            # A connection that closes before the announced body ends stores nothing of a batch that is
            # itself valid; resending exactly that batch applies it once.
            interrupted = batch(('add', 'm4', 'alpha cut'), ('delete', 'm2', None))
            status = interrupted_upload(teams['a'], endpoints['a']['movies'][0], interrupted)
            assert status.startswith(b'HTTP/1.1 400'), status
            assert snapshot(teams['a'], endpoints['a'])['movies'] == ['m1', 'm2', 'm3']
            result = docs.upload_documents(documents=interrupted, contentType='application/json')
            assert result['adds'] == 1 and result['deletes'] == 1, result
            assert snapshot(teams['a'], endpoints['a'])['movies'] == ['m1', 'm3', 'm4']
            # Update replaces the whole document; delete removes it.
            result = docs.upload_documents(documents=batch(('add', 'm1', 'charlie remake'), ('delete', 'm3', None)),
                                           contentType='application/json')
            assert result['adds'] == 1 and result['deletes'] == 1, result
            search = a['movies'][1]
            assert ids(search.search(query='heist')) == [] and ids(search.search(query='remake')) == ['m1']
            assert ids(search.search(query='alpha')) == ['m4'] and ids(search.search(query='sequel')) == []
            assert ids(search.search(query='prequel')) == []
            assert search.search(query='remake')['hits']['hit'][0]['fields'] == {'title': ['charlie remake']}

            denial(teams['a'], endpoints['a'])
            before = {key: snapshot(team, endpoints[key]) for key, team in teams.items()}
            assert before['b'] == expected['b'] and before['a']['movies'] == ['m1', 'm4']

            for team in teams.values():
                team.stop()
                team.start()
            assert {key: snapshot(team, endpoints[key]) for key, team in teams.items()} == before

            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1',
                                    executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                browser_readback(browser, teams['a'], endpoints['a'])

            # Deleting team A's domains leaves team B's domains and documents in place.
            for name in DOMAINS:
                call(teams['a'].client('cloudsearch'), 'delete_domain', DomainName=name)
                refused(lambda: a[name][1].search(query='alpha'), 'SearchException', 404)
            assert teams['a'].client('cloudsearch').describe_domains()['DomainStatusList'] == []
            assert snapshot(teams['b'], endpoints['b']) == expected['b']
            for name in DOMAINS:
                call(teams['b'].client('cloudsearch'), 'delete_domain', DomainName=name)
            assert teams['b'].client('cloudsearch').describe_domains()['DomainStatusList'] == []
        finally:
            for team in teams.values():
                if team.process:
                    team.stop()
    print('CloudSearch two teams, two domains each, failed and interrupted batches and retry, update, delete, identity allow/deny, '
          'restart, Scalar Send, console 1440x960 and 390x844, and cleanup passed.')


if __name__ == '__main__':
    main()

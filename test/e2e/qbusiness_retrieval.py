"""Drive Amazon Q Business document ingestion and retrieval with boto3 against the built binary.

Two teams run as separate simulator processes with their own SQLite file and
token authority. The script creates an anonymous application, a native index
and a NATIVE_INDEX retriever per team, ingests local text fixtures with
BatchPutDocument, lists them, retrieves source-backed passages with
SearchRelevantContent (attribute filter, pagination), refuses a batch that
the simulator cannot index and checks that it stored nothing, replaces and
deletes documents, checks a participant identity with allow, explicit deny
and default deny, restarts both teams, reads the same results back, confirms
that conversations answer 501, and deletes everything.

Run by hand against dist/tenkacloud-simulator (CI does not run this script).
Needs boto3 and botocore at the versions pinned in scripts/requirements-test.txt.
"""
import os
import tempfile

from aws_catalog import Team, call, refused

FIXTURES = {
    'a': [
        ('travel', 'Travel handbook', 'Employees book flights through the travel portal.\n\nHotel stays are limited to three nights without approval.',
         'https://intranet.example.com/travel', 'finance'),
        ('menu', 'Cafeteria menu', 'The cafeteria serves soup on Fridays and noodles on Mondays.', 'file:///fixtures/menu.txt', 'facilities'),
        ('security', 'Badge policy', 'Lost badges are reported to security. Hotel guests receive visitor badges.', 'https://intranet.example.com/badges', 'security'),
    ],
    'b': [
        ('travel', 'Team B travel', 'Team B travels by train only.', 'https://b.example.com/travel', 'finance'),
    ],
}


def document(doc_id, title, text, uri, department):
    return {'id': doc_id, 'title': title, 'contentType': 'PLAIN_TEXT', 'content': {'blob': text.encode()},
            'attributes': [{'name': '_source_uri', 'value': {'stringValue': uri}},
                           {'name': 'department', 'value': {'stringValue': department}}]}


def setup(team, name):
    q = team.client('qbusiness')
    app = call(q, 'create_application', displayName=name, identityType='ANONYMOUS')['applicationId']
    index = call(q, 'create_index', applicationId=app, displayName=name + '-index')['indexId']
    retriever = call(q, 'create_retriever', applicationId=app, type='NATIVE_INDEX', displayName=name + '-retriever',
                     configuration={'nativeIndexConfiguration': {'indexId': index}})['retrieverId']
    assert call(q, 'get_index', applicationId=app, indexId=index)['status'] == 'ACTIVE'
    return {'app': app, 'index': index, 'retriever': retriever}


def search(q, scene, text, **extra):
    return call(q, 'search_relevant_content', applicationId=scene['app'], queryText=text,
                contentSource={'retriever': {'retrieverId': scene['retriever']}}, **extra)


def passages(q, scene, text, **extra):
    return [(r['documentId'], r.get('documentUri')) for r in search(q, scene, text, **extra)['relevantContent']]


def listed(q, scene):
    out, token = [], None
    while True:
        page = call(q, 'list_documents', applicationId=scene['app'], indexId=scene['index'], maxResults=2,
                    **({'nextToken': token} if token else {}))
        out += [(d['documentId'], d['status']) for d in page['documentDetailList']]
        token = page.get('nextToken')
        if not token:
            return out


def readback(team, scene):
    q = team.client('qbusiness')
    return passages(q, scene, 'hotel'), listed(q, scene)


def denial(team, scene):
    app_arn = 'arn:aws:qbusiness:us-east-1:000000000000:application/' + scene['app']
    team.control('PUT', '/_simulator/v1/iam/principals/reader/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['qbusiness:SearchRelevantContent', 'qbusiness:ListDocuments'], 'Resource': '*'},
        {'Effect': 'Deny', 'Action': 'qbusiness:ListDocuments', 'Resource': app_arn + '/index/' + scene['index']}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken']
    reader = team.client('qbusiness', token=token)
    before = listed(team.client('qbusiness'), scene)
    assert sorted(d for d, _ in passages(reader, scene, 'hotel')) == ['menu', 'travel']
    refused('AccessDeniedException', lambda: reader.list_documents(applicationId=scene['app'], indexId=scene['index']), 403)  # explicit deny
    refused('AccessDeniedException', lambda: reader.batch_put_document(applicationId=scene['app'], indexId=scene['index'],
            documents=[document('intruder', 'x', 'hotel hotel hotel', 'https://x.example.com', 'x')]), 403)  # no allow
    refused('AccessDeniedException', lambda: reader.batch_put_document(applicationId=scene['app'], indexId='0' * 36,
            documents=[document('intruder', 'x', 'x', 'https://x.example.com', 'x')]), 403)  # no disclosure of a missing index
    assert listed(team.client('qbusiness'), scene) == before


def main():
    with tempfile.TemporaryDirectory() as root:
        teams = {}
        for name in ('a', 'b'):
            os.mkdir(f'{root}/{name}')
            teams[name] = Team(f'{root}/{name}')
            teams[name].start()
        try:
            scenes = {name: setup(team, 'team-' + name) for name, team in teams.items()}
            for name, team in teams.items():
                q = team.client('qbusiness')
                result = call(q, 'batch_put_document', applicationId=scenes[name]['app'], indexId=scenes[name]['index'],
                              documents=[document(*fixture) for fixture in FIXTURES[name]])
                assert result['failedDocuments'] == [], result

            qa, qb = teams['a'].client('qbusiness'), teams['b'].client('qbusiness')
            a, b = scenes['a'], scenes['b']
            hotel = passages(qa, a, 'hotel approval')
            assert hotel == [('travel', 'https://intranet.example.com/travel'), ('security', 'https://intranet.example.com/badges')], hotel
            top = search(qa, a, 'hotel approval')['relevantContent'][0]
            assert top['content'] == 'Hotel stays are limited to three nights without approval.' and top['documentTitle'] == 'Travel handbook', top
            assert passages(qb, b, 'hotel') == [] and passages(qb, b, 'train') == [('travel', 'https://b.example.com/travel')]
            filtered = passages(qa, a, 'hotel', attributeFilter={'equalsTo': {'name': 'department', 'value': {'stringValue': 'security'}}})
            assert filtered == [('security', 'https://intranet.example.com/badges')], filtered
            first = search(qa, a, 'hotel', maxResults=1)
            second = search(qa, a, 'hotel', maxResults=1, nextToken=first['nextToken'])
            assert [r['documentId'] for r in first['relevantContent'] + second['relevantContent']] == ['travel', 'security'] and 'nextToken' not in second
            assert listed(qa, a) == [('travel', 'INDEXED'), ('menu', 'INDEXED'), ('security', 'INDEXED')]
            stats = call(qa, 'get_index', applicationId=a['app'], indexId=a['index'])['indexStatistics']['textDocumentStatistics']
            assert stats['indexedTextDocumentCount'] == 3, stats

            before = listed(qa, a)
            refused('ValidationException', lambda: qa.batch_put_document(applicationId=a['app'], indexId=a['index'], documents=[
                document('new', 'New', 'fresh words', 'https://x.example.com/new', 'x'),
                {'id': 'scan', 'contentType': 'PDF', 'content': {'blob': b'%PDF-1.7'}}]), 400)
            assert listed(qa, a) == before and passages(qa, a, 'fresh') == []

            call(qa, 'batch_put_document', applicationId=a['app'], indexId=a['index'],
                 documents=[document('menu', 'Cafeteria menu', 'The cafeteria now serves hotel breakfast.', 'file:///fixtures/menu.txt', 'facilities')])
            assert listed(qa, a)[1] == ('menu', 'UPDATED') and ('menu', 'file:///fixtures/menu.txt') in passages(qa, a, 'breakfast')
            deleted = call(qa, 'batch_delete_document', applicationId=a['app'], indexId=a['index'],
                           documents=[{'documentId': 'security'}, {'documentId': 'absent'}])
            assert [f['id'] for f in deleted['failedDocuments']] == ['absent'], deleted
            assert sorted(d for d, _ in passages(qa, a, 'hotel')) == ['menu', 'travel']

            denial(teams['a'], a)
            refused('UnknownOperationException', lambda: qa.chat_sync(applicationId=a['app'], userMessage='Where do I book hotels?'), 501)
            refused('UnknownOperationException', lambda: qa.list_conversations(applicationId=a['app']), 501)

            expected = {name: readback(team, scenes[name]) for name, team in teams.items()}
            for team in teams.values():
                team.stop()
                team.start()
            for name, team in teams.items():
                assert readback(team, scenes[name]) == expected[name], name

            for name, team in teams.items():
                q, scene = team.client('qbusiness'), scenes[name]
                call(q, 'delete_retriever', applicationId=scene['app'], retrieverId=scene['retriever'])
                call(q, 'delete_index', applicationId=scene['app'], indexId=scene['index'])
                call(q, 'delete_application', applicationId=scene['app'])
                assert call(q, 'list_applications')['applications'] == []
        finally:
            for team in teams.values():
                if team.process is not None:
                    team.stop()
    print('Amazon Q Business: two teams, inline ingestion, source-backed retrieval with filter and pages, refused batch, '
          'replace and delete, identity allow and deny, 501 conversations, restart readback and cleanup passed.')


if __name__ == '__main__':
    main()

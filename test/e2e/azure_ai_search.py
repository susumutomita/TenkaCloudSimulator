"""Azure AI Search through the official azure-search-documents client.

Every served operation is called on the built simulator: the normal use, the
refusals, a restart, a second team, and the deletion of a service.
"""
from contextlib import closing
import sqlite3
import time
from urllib.parse import urlsplit

from azure.core import MatchConditions
from azure.core.credentials import AccessToken, AzureKeyCredential
from azure.core.pipeline.transport import RequestsTransport
from azure.core.rest import HttpRequest
from azure.search.documents import SearchClient
from azure.search.documents.indexes import SearchIndexClient
from azure.search.documents.indexes.models import (
    AnalyzeTextOptions, ComplexField, CustomAnalyzer, ScoringProfile, SearchableField, SearchField, SearchFieldDataType as Type,
    SearchIndex, SearchSuggester, SimpleField, SynonymMap, TextWeights)
import requests
from requests.adapters import HTTPAdapter

from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider, refused, teams

SERVICE = 'search-1'
API = 'api-version=2026-10-01'
HOTELS = [
    {'id': '1', 'name': 'Purple Palace', 'text': 'A quiet hotel near the river. The pool is warm!', 'ja': '東京都の静かなホテル。', 'tags': ['pool', 'view'], 'rating': 4.5, 'address': {'city': 'Tokyo'}},
    {'id': '2', 'name': 'River Inn', 'text': 'The river runs by.', 'ja': '京都の宿', 'tags': ['view'], 'rating': 3.0, 'address': {'city': 'Kyoto'}},
    {'id': '3', 'name': 'Purple Hotel', 'text': 'A hotel with a warm pool.', 'tags': [], 'rating': 5.0},
]


class NoSignIn:
    """The simulator does not read the token, so no identity service is asked."""

    def get_token(self, *scopes, **options):
        assert scopes == ('https://search.azure.com/.default',), scopes
        return AccessToken('public-fixture-not-a-token', int(time.time()) + 3600)


class Simulator(HTTPAdapter):
    """Sends https://<service>.search.windows.net/... to the simulator of the team."""

    def __init__(self, team):
        super().__init__()
        self.base = team.endpoint + '/_simulator/providers/azure-search'

    def send(self, request, **options):
        target = urlsplit(request.url)
        service, _, zone = target.hostname.partition('.')
        assert zone == 'search.windows.net', 'the client left its simulator'
        request.url = f'{self.base}/{service}{target.path}?{target.query}'
        return super().send(request, **options)


def connect(kind, team, *index, service=SERVICE, token=None, credential=None):
    session = requests.Session()
    session.trust_env = False
    session.adapters.clear()
    session.mount('https://', Simulator(team))
    if token != '':
        session.headers['X-Simulator-Token'] = token or team.token
    return kind(f'https://{service}.search.windows.net', *index, credential or NoSignIn(),
                transport=RequestsTransport(session=session, use_env_settings=False), retry_total=0)


def hotels(**more):
    fields = [
        SimpleField(name='id', type=Type.String, key=True, filterable=True),
        SearchableField(name='name', sortable=True),
        SearchableField(name='text', synonym_map_names=['words']),
        SearchableField(name='ja', analyzer_name='japanese'),
        SearchField(name='tags', type=Type.Collection(Type.String), searchable=True, filterable=True, facetable=True),
        SimpleField(name='rating', type=Type.Double, filterable=True, sortable=True, facetable=True),
        ComplexField(name='address', fields=[SearchableField(name='city', filterable=True)]),
    ]
    return SearchIndex(name='hotels', fields=fields + more.pop('fields', []), suggesters=[SearchSuggester(name='sg', source_fields=['name'])],
                       analyzers=[CustomAnalyzer(name='japanese', tokenizer_name='standard_v2', token_filters=['cjk_width', 'lowercase', 'cjk_bigram'])],
                       scoring_profiles=[ScoringProfile(name='byName', text_weights=TextWeights(weights={'name': 5}))], **more)


def ids(results):
    return [r['id'] for r in results]


def indexes(team):
    c = connect(SearchIndexClient, team)
    refused(404, c.get_index, 'hotels')
    refused(400, c.create_index, hotels())  # the synonym map does not exist yet
    words = c.create_synonym_map(SynonymMap(name='words', synonyms=['pool, swimming bath', 'inn => hotel']))
    assert c.get_synonym_map('words').synonyms == words.synonyms and c.get_synonym_map_names() == ['words']
    c.create_or_update_synonym_map(SynonymMap(name='words', synonyms=['pool, swimming bath']))
    refused(412, c.create_or_update_synonym_map, words, match_condition=MatchConditions.IfNotModified)
    made = c.create_index(hotels())
    assert [f.name for f in made.fields] == ['id', 'name', 'text', 'ja', 'tags', 'rating', 'address'] and made.fields[3].analyzer_name == 'japanese'
    refused(409, c.create_index, hotels())
    changed = c.create_or_update_index(hotels(fields=[SimpleField(name='later', type=Type.Int32)]))
    assert changed.fields[-1].name == 'later' and changed.e_tag != made.e_tag
    refused(412, c.create_or_update_index, made, match_condition=MatchConditions.IfNotModified)
    refused(400, c.create_or_update_index, hotels())  # a field cannot be deleted
    refused(400, c.create_index, SearchIndex(name='other', fields=[SimpleField(name='id', type=Type.String, key=True), SearchableField(name='ja', analyzer_name='ja.lucene')]))
    assert list(c.list_index_names()) == ['hotels'] and [i.name for i in c.list_indexes(select=['name'])] == ['hotels']
    tokens = c.analyze_text('hotels', AnalyzeTextOptions(text='東京都', analyzer_name='japanese')).tokens
    assert [(t.token, t.start_offset, t.end_offset) for t in tokens] == [('東京', 0, 2), ('京都', 1, 3)]
    refused(501, lambda: list(c.list_aliases()))
    c.create_index(SearchIndex(name='short-lived', fields=[SimpleField(name='id', type=Type.String, key=True)]))
    c.delete_index('short-lived')
    refused(404, c.get_index, 'short-lived')


def documents(team):
    c = connect(SearchClient, team, 'hotels')
    assert [(r.key, r.succeeded, r.status_code) for r in c.upload_documents(HOTELS)] == [('1', True, 201), ('2', True, 201), ('3', True, 201)]
    assert c.get_document_count() == 3
    results = c.merge_documents([{'id': '2', 'rating': 3.5}, {'id': 'none', 'rating': 1}])
    assert [(r.key, r.succeeded, r.status_code) for r in results] == [('2', True, 200), ('none', False, 404)]
    assert c.get_document('2')['name'] == 'River Inn' and c.get_document('2', selected_fields=['rating'])['rating'] == 3.5
    c.merge_or_upload_documents([{'id': '4', 'name': 'Old Mill'}])
    c.delete_documents([{'id': '4'}])
    refused(404, c.get_document, '4')
    refused(400, c.upload_documents, [{'id': '5', 'unknown': 1}])


def search(team):
    c = connect(SearchClient, team, 'hotels')
    assert ids(c.search('*')) == ['1', '2', '3']
    found = c.search('warm pool', search_fields=['text'], include_total_count=True, highlight_fields='text', facets=['tags', 'rating,values:4|5'], select=['id', 'name'])
    first = next(found)
    assert (first['id'], first['name'], found.get_count()) == ('3', 'Purple Hotel', 2) and 'text' not in first
    assert first['@search.score'] > 0 and first['@search.highlights'] == {'text': ['A hotel with a <em>warm</em> <em>pool</em>.']}
    assert found.get_facets() == {'tags': [{'count': 1, 'value': 'pool'}, {'count': 1, 'value': 'view'}],
                                  'rating': [{'count': 0, 'to': 4.0}, {'count': 1, 'from': 4.0, 'to': 5.0}, {'count': 1, 'from': 5.0}]}
    assert ids(c.search('"swimming bath"', search_fields=['text'])) == ['3', '1'], 'a synonym'
    assert ids(c.search('東京', search_fields=['ja'])) == ['1'] and ids(c.search('京都', search_fields=['ja'])) == ['2', '1']
    assert ids(c.search('name:purple AND NOT hotel~1', query_type='full', search_fields=['name'])) == ['1']
    assert ids(c.search('pur*', order_by=['rating desc'], search_fields=['name'])) == ['3', '1']
    assert ids(c.search(filter="rating ge 3.5 and tags/any(t: t eq 'view')", order_by=['rating'])) == ['2', '1']
    assert ids(c.search(filter="address/city eq 'Kyoto' or search.ismatch('purple hotel', 'name', 'simple', 'all')")) == ['2', '3']
    plain, weighted = next(c.search('river', search_fields=['name'])), next(c.search('river', search_fields=['name'], scoring_profile='byName'))
    assert abs(weighted['@search.score'] / plain['@search.score'] - 5) < 1e-6
    for options in ({'query_type': 'semantic', 'semantic_configuration_name': 'x'}, {'vector_queries': [{'kind': 'vector', 'vector': [1.0], 'fields': 'v'}]},
                    {'filter': 'text eq 1'}, {'order_by': ['tags']}, {'facets': ['name']}):
        refused(400, lambda: list(c.search('x', **options)))

    assert [(r['@search.text'], r['id']) for r in c.suggest('pur', 'sg', highlight_pre_tag='[', highlight_post_tag=']')] == [('[Pur]ple Palace', '1'), ('[Pur]ple Hotel', '3')]
    assert [r['id'] for r in c.suggest('parple', 'sg', use_fuzzy_matching=True, top=1)] == ['1']
    assert [(r.text, r.query_plus_text) for r in c.autocomplete('a pur', 'sg')] == [('purple', 'a purple')]

    # The client only sends the POST form. These are the GET forms and the statistics.
    def get(path):
        response = c.send_request(HttpRequest('GET', f"https://{SERVICE}.search.windows.net/{path}{'&' if '?' in path else '?'}{API}"))
        response.raise_for_status()
        return response.json()

    assert ids(get("indexes('hotels')/docs?search=river&$orderby=rating")['value']) == ['2', '1']
    assert get("indexes('hotels')/docs/search.suggest?search=riv&suggesterName=sg")['value'][0]['@search.text'] == 'River Inn'
    assert get("indexes('hotels')/docs/search.autocomplete?search=riv&suggesterName=sg")['value'][0]['text'] == 'river'

    # More than one page, through the continuation of the client.
    c.upload_documents([{'id': f'page-{n:03}', 'name': 'Many'} for n in range(120)])
    assert len(list(c.search('many'))) == 120 and len(list(c.search('many', top=70))) == 70
    c.delete_documents([{'id': f'page-{n:03}'} for n in range(120)])
    statistics = connect(SearchIndexClient, team)
    assert statistics.get_index_statistics('hotels').document_count == 3
    assert statistics.get_service_statistics().counters.document_counter.usage == 3
    assert [(s.name, s.document_count) for s in statistics.list_index_stats_summary()] == [('hotels', 3)]


def main():
    with teams() as (a, b):
        services = management(a, 'search').services
        body = {'location': 'eastus', 'sku': {'name': 'basic'}}
        refused(404, connect(SearchIndexClient, a).get_index, 'hotels')
        services.begin_create_or_update(GROUP, SERVICE, body).result()
        indexes(a)
        documents(a)
        search(a)
        for token, status in ((outsider(a), 403), ('', 401), (b.token, 401)):
            refused(status, connect(SearchClient, a, 'hotels', token=token).get_document, '1')
            refused(status, connect(SearchClient, a, 'hotels', token=token).upload_documents, [{'id': '9'}])
            refused(status, connect(SearchIndexClient, a, token=token).delete_index, 'hotels')
        refused(403, connect(SearchClient, a, 'hotels', credential=AzureKeyCredential('public-fixture-not-a-key')).get_document, '1')
        management(b, 'search').services.begin_create_or_update(GROUP, SERVICE, body).result()
        assert not list(connect(SearchIndexClient, b).list_index_names()), 'a team sees the index of another team'

        a.stop()
        a.start()
        kept = connect(SearchClient, a, 'hotels')
        assert ids(kept.search('warm pool', search_fields=['text'])) == ['3', '1'] and kept.get_document('1')['ja'] == '東京都の静かなホテル。'

        services = management(a, 'search').services
        services.begin_create_or_update(GROUP, 'search-2', {**body, 'properties': {'publicNetworkAccess': 'Disabled'}}).result()
        refused(403, lambda: list(connect(SearchIndexClient, a, service='search-2').list_index_names()))
        connect(SearchIndexClient, a).delete_synonym_map('words')
        refused(404, lambda: list(kept.search('pool', search_fields=['text'])))
        services.delete(GROUP, SERVICE)
        refused(404, kept.get_document, '1')
        services.begin_create_or_update(GROUP, SERVICE, body).result()
        assert not list(connect(SearchIndexClient, a).list_index_names())
        a.stop()
        with closing(sqlite3.connect(a.database)) as state:
            assert state.execute('SELECT (SELECT count(*) FROM azure_search_indexes)+(SELECT count(*) FROM azure_search_documents)+(SELECT count(*) FROM azure_search_synonyms)').fetchone() == (0,)
    print('AI Search passed: indexes, synonyms, documents, search, filters, facets, highlights, suggestions, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()

"""Azure Container Registry through the official azure-containerregistry client.

An image for two platforms is pushed to the built simulator, read back, locked
and deleted, with the refusals, a restart and a second team.
"""
from hashlib import sha256
from io import BytesIO
import json

from azure.containerregistry import ArtifactManifestOrder, ArtifactTagOrder, ContainerRegistryClient
from azure.core.pipeline.policies import SansIOHTTPPolicy
import requests

from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider, refused, teams, transport

REGISTRY = 'workshopimages'
IMAGE = 'application/vnd.oci.image.manifest.v1+json'
INDEX = 'application/vnd.oci.image.index.v1+json'
CONFIG = 'application/vnd.oci.image.config.v1+json'
LAYER = 'application/vnd.oci.image.layer.v1.tar'
REPOSITORY = 'team/web-app'


class LocalHttp(SansIOHTTPPolicy):
    def on_request(self, request):
        request.context['enforce_https'] = False


def connect(team, token=None, registry=REGISTRY):
    return ContainerRegistryClient(f'{team.endpoint}/_simulator/providers/azure-acr/{registry}', None, retry_total=0, per_call_policies=[LocalHttp()],
                                   transport=transport(team, team.token if token is None else token))


def digest_of(content):
    return 'sha256:' + sha256(content).hexdigest()


def push_image(client, architecture, layer, tag):
    config = json.dumps({'os': 'linux', 'architecture': architecture}).encode()
    parts = []
    for media, content in ((CONFIG, config), (LAYER, layer)):
        digest, size = client.upload_blob(REPOSITORY, BytesIO(content))
        assert (digest, size) == (digest_of(content), len(content))
        parts.append({'mediaType': media, 'digest': digest, 'size': size})
    manifest = {'schemaVersion': 2, 'mediaType': IMAGE, 'config': parts[0], 'layers': parts[1:]}
    digest = client.set_manifest(REPOSITORY, manifest, tag=tag)
    return {'mediaType': IMAGE, 'digest': digest, 'size': len(json.dumps(manifest).encode()), 'platform': {'os': 'linux', 'architecture': architecture}}


def lifecycle(client):
    assert not list(client.list_repository_names())
    # Two chunks of the client, 4 MiB each, and a rest.
    layer = b'0123456789abcdef' * (9 << 16) + b'end'
    intel, arm = push_image(client, 'amd64', layer, 'v1-amd64'), push_image(client, 'arm64', b'small', 'v1-arm64')
    index = client.set_manifest(REPOSITORY, {'schemaVersion': 2, 'mediaType': INDEX, 'manifests': [intel, arm]}, tag='v1', media_type=INDEX)

    got = client.get_manifest(REPOSITORY, 'v1')
    assert (got.digest, got.media_type) == (index, INDEX) and [m['digest'] for m in got.manifest['manifests']] == [intel['digest'], arm['digest']]
    image = client.get_manifest(REPOSITORY, intel['digest']).manifest
    assert b''.join(client.download_blob(REPOSITORY, image['layers'][0]['digest'])) == layer, 'the layer changed'

    assert list(client.list_repository_names()) == [REPOSITORY]
    properties = client.get_repository_properties(REPOSITORY)
    assert (properties.manifest_count, properties.tag_count, properties.can_delete) == (3, 3, True), properties
    listed = {m.digest: m for m in client.list_manifest_properties(REPOSITORY, order_by=ArtifactManifestOrder.LAST_UPDATED_ON_DESCENDING)}
    assert set(listed) == {index, intel['digest'], arm['digest']}
    assert (str(listed[arm['digest']].architecture.value), listed[arm['digest']].tags) == ('arm64', ['v1-arm64']), listed
    assert listed[intel['digest']].size_in_bytes > len(layer)
    pages = [[tag.name for tag in page] for page in client.list_tag_properties(REPOSITORY, order_by=ArtifactTagOrder.LAST_UPDATED_ON_ASCENDING, results_per_page=2).by_page()]
    assert pages == [['v1-amd64', 'v1-arm64'], ['v1']], pages

    # An image that is locked stays, and its tag does not move.
    client.update_tag_properties(REPOSITORY, 'v1', can_write=False)
    assert client.get_tag_properties(REPOSITORY, 'v1').can_write is False
    refused(405, client.set_manifest, REPOSITORY, image, tag='v1')
    refused(405, client.delete_tag, REPOSITORY, 'v1')
    refused(405, client.delete_repository, REPOSITORY)
    client.update_tag_properties(REPOSITORY, 'v1', can_write=True)
    client.update_manifest_properties(REPOSITORY, arm['digest'], can_delete=False)
    refused(405, client.delete_manifest, REPOSITORY, arm['digest'])
    client.update_manifest_properties(REPOSITORY, arm['digest'], can_delete=True)

    refused(404, client.get_manifest, REPOSITORY, 'absent')
    refused(400, client.set_manifest, REPOSITORY, {**image, 'layers': [{**image['layers'][0], 'digest': digest_of(b'absent')}]})
    refused(400, client.upload_blob, 'Upper', BytesIO(b'content'))
    client.delete_tag(REPOSITORY, 'v1-arm64')
    assert client.get_manifest_properties(REPOSITORY, arm['digest']).tags is None, 'the deletion of a tag deleted its manifest'
    return index, image, layer


def attach(team, index):
    """Referrers are not in the client, so the test sends them itself."""
    session = requests.Session()
    session.trust_env = False
    session.headers['X-Simulator-Token'] = team.token
    base = f'{team.endpoint}/_simulator/providers/azure-acr/{REGISTRY}'
    empty = b'{}'
    descriptor = {'mediaType': 'application/vnd.oci.empty.v1+json', 'digest': digest_of(empty), 'size': 2}
    answer = session.post(f'{base}/v2/{REPOSITORY}/blobs/uploads/', params={'digest': digest_of(empty)}, data=empty)
    assert answer.status_code == 201, answer.text
    bill = json.dumps({'schemaVersion': 2, 'mediaType': IMAGE, 'artifactType': 'application/spdx+json', 'config': descriptor, 'layers': [descriptor],
                       'subject': {'mediaType': INDEX, 'digest': index, 'size': 1}, 'annotations': {'made': 'by a test'}}).encode()
    answer = session.put(f'{base}/v2/{REPOSITORY}/manifests/{digest_of(bill)}', data=bill, headers={'Content-Type': IMAGE})
    assert (answer.status_code, answer.headers['OCI-Subject']) == (201, index), answer.text
    listed = session.get(f'{base}/v2/{REPOSITORY}/referrers/{index}', params={'artifactType': 'application/spdx+json'}).json()['manifests']
    assert [(m['digest'], m['annotations']) for m in listed] == [(digest_of(bill), {'made': 'by a test'})]
    return digest_of(bill)


def main():
    with teams() as (a, b):
        for team in (a, b):
            management(team, 'containerregistry').registries.begin_create(GROUP, REGISTRY, {'location': 'eastus', 'sku': {'name': 'Premium'}}).result()
        index, image, layer = lifecycle(connect(a))
        bill = attach(a, index)
        for token, status in ((outsider(a), 403), ('', 401), (b.token, 401)):
            client = connect(a, token)
            refused(status, client.get_manifest, REPOSITORY, 'v1')
            refused(status, client.upload_blob, REPOSITORY, BytesIO(b'content'))
            refused(status, client.list_repository_names)
        assert not list(connect(b).list_repository_names()), 'a team sees the images of another team'
        refused(404, connect(a, registry='absentregistry').list_repository_names)
        a.stop()
        a.start()
        client = connect(a)
        assert b''.join(client.download_blob(REPOSITORY, image['layers'][0]['digest'])) == layer, 'the restart changed the layer'
        client.delete_manifest(REPOSITORY, 'v1')
        refused(404, client.get_manifest, REPOSITORY, bill)
        assert [tag.name for tag in client.list_tag_properties(REPOSITORY)] == ['v1-amd64']
        client.delete_repository(REPOSITORY)
        assert not list(client.list_repository_names())
        refused(404, client.download_blob, REPOSITORY, image['layers'][0]['digest'])

        registries = management(a, 'containerregistry').registries
        push_image(client, 'amd64', b'small', 'v2')
        registries.begin_create(GROUP, REGISTRY, {'location': 'eastus', 'sku': {'name': 'Premium'}, 'public_network_access': 'Disabled'}).result()
        refused(403, client.get_manifest, REPOSITORY, 'v2')
        registries.begin_delete(GROUP, REGISTRY).result()
        registries.begin_create(GROUP, REGISTRY, {'location': 'eastus', 'sku': {'name': 'Basic'}}).result()
        assert not list(client.list_repository_names()), 'a new registry has old images'
    print('Container Registry passed: chunked uploads, images, an index, referrers, pages, locks, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()

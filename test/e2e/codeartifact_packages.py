"""AWS CodeArtifact generic packages through the real binary and the official SDK.

One team process publishes package versions with the SDK (including an
Unfinished version completed in two calls), downloads the exact bytes, changes
statuses, disposes and deletes versions, checks a denied caller and another
Region, restarts the process and reads the same state again. No AWS account or
network.
"""
import hashlib
import tempfile

from aws_catalog import Team, refused

DOMAIN, REPO = 'e2e-domain', 'e2e-repo'
BASE = dict(domain=DOMAIN, repository=REPO, format='generic', namespace='ns', package='tool')
PACKAGE_ARN = f'arn:aws:codeartifact:us-east-1:000000000000:package/{DOMAIN}/{REPO}/generic/ns/tool'


def sha(data):
    return hashlib.sha256(data).hexdigest()


def publish(client, version, name, data, **extra):
    return client.publish_package_version(**BASE, packageVersion=version, assetName=name, assetContent=data,
                                          assetSHA256=sha(data), **extra)


def download(client, version, name):
    response = client.get_package_version_asset(**BASE, packageVersion=version, asset=name)
    return response, response['asset'].read()


def main():
    binary = bytes(range(256)) * 17 + b'\x00\xff'
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            ca = team.client('codeartifact')
            ca.create_domain(domain=DOMAIN)
            ca.create_repository(domain=DOMAIN, repository=REPO)
            first = publish(ca, '1.0.0', 'tool.bin', binary)
            assert first['status'] == 'Published' and first['asset']['hashes']['SHA-256'] == sha(binary), first
            assert first['asset']['size'] == len(binary) and first['versionRevision'], first
            response, data = download(ca, '1.0.0', 'tool.bin')
            assert data == binary, 'the downloaded asset differs from the published bytes'
            assert response['assetName'] == 'tool.bin' and response['packageVersion'] == '1.0.0'
            assert response['packageVersionRevision'] == first['versionRevision'], response
            refused('ValidationException', lambda: ca.publish_package_version(
                **BASE, packageVersion='bad', assetName='x', assetContent=b'abc', assetSHA256=sha(b'other')))
            refused('ConflictException', lambda: publish(ca, '1.0.0', 'tool.bin', b'different'), 409)
            refused('ConflictException', lambda: publish(ca, '1.0.0', 'second.bin', b'late'), 409)
            assert publish(ca, '1.0.0', 'tool.bin', binary)['versionRevision'] == first['versionRevision']

            # An Unfinished version takes more assets until one is published without the flag.
            part = publish(ca, '2.0.0', 'a.txt', b'part a', unfinished=True)
            assert part['status'] == 'Unfinished'
            refused('ConflictException', lambda: download(ca, '2.0.0', 'a.txt'), 409)
            done = publish(ca, '2.0.0', 'b.txt', b'part b')
            assert done['status'] == 'Published' and done['versionRevision'] != part['versionRevision'], done
            names = [a['name'] for a in ca.list_package_version_assets(**BASE, packageVersion='2.0.0')['assets']]
            assert names == ['a.txt', 'b.txt'], names

            assert [v['version'] for v in ca.list_package_versions(**BASE)['versions']] == ['2.0.0', '1.0.0']
            assert ca.list_packages(domain=DOMAIN, repository=REPO)['packages'] == [{'format': 'generic', 'namespace': 'ns', 'package': 'tool'}]
            assert ca.describe_package(**BASE)['package']['name'] == 'tool'
            described = ca.describe_package_version(**BASE, packageVersion='1.0.0')['packageVersion']
            assert described['status'] == 'Published' and described['revision'] == first['versionRevision'], described
            assert described['publishedTime'].year >= 2026, described
            domain = ca.describe_domain(domain=DOMAIN)['domain']
            assert domain['assetSizeBytes'] == len(binary) + 12 and domain['repositoryCount'] == 1, domain

            team.control('PUT', '/_simulator/v1/iam/principals/ca-lister/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'codeartifact:ListPackageVersions', 'Resource': PACKAGE_ARN}]})
            lister = team.client('codeartifact', team.control('POST', '/_simulator/v1/access', {'Principal': 'ca-lister'})['AccessToken'])
            assert len(lister.list_package_versions(**BASE)['versions']) == 2
            refused('AccessDeniedException', lambda: download(lister, '1.0.0', 'tool.bin'), 403)
            refused('AccessDeniedException', lambda: publish(lister, '3.0.0', 'x', b'x'), 403)

            west = team.client('codeartifact', region='us-west-2')
            west.create_domain(domain=DOMAIN)
            west.create_repository(domain=DOMAIN, repository=REPO)
            refused('ResourceNotFoundException', lambda: west.describe_package(**BASE), 404)

            for operation in (lambda: ca.get_repository_endpoint(domain=DOMAIN, repository=REPO, format='generic'),
                              lambda: ca.get_authorization_token(domain=DOMAIN)):
                refused('UnknownOperationException', operation, 501)

            skipped = ca.update_package_versions_status(**BASE, versions=['1.0.0', 'missing'], targetStatus='Archived')
            assert skipped['successfulVersions'] == {}, skipped
            assert skipped['failedVersions']['missing']['errorCode'] == 'NOT_FOUND', skipped
            assert skipped['failedVersions']['1.0.0']['errorCode'] == 'SKIPPED', skipped
            assert download(ca, '1.0.0', 'tool.bin')[1] == binary, 'a refused batch changed a version'
            archived = ca.update_package_versions_status(**BASE, versions=['1.0.0'], targetStatus='Archived')
            assert archived['successfulVersions']['1.0.0']['status'] == 'Archived', archived
            assert archived['successfulVersions']['1.0.0']['revision'] == first['versionRevision'], archived
            refused('ConflictException', lambda: download(ca, '1.0.0', 'tool.bin'), 409)

            team.stop()
            team.start()
            ca = team.client('codeartifact')
            assert download(ca, '2.0.0', 'b.txt')[1] == b'part b', 'an asset changed across a restart'
            assert ca.describe_package_version(**BASE, packageVersion='1.0.0')['packageVersion']['status'] == 'Archived'

            ca.update_package_versions_status(**BASE, versions=['1.0.0'], targetStatus='Unlisted')
            assert download(ca, '1.0.0', 'tool.bin')[1] == binary
            disposed = ca.dispose_package_versions(**BASE, versions=['1.0.0'], expectedStatus='Unlisted')
            assert disposed['successfulVersions']['1.0.0']['status'] == 'Disposed', disposed
            refused('ResourceNotFoundException', lambda: download(ca, '1.0.0', 'tool.bin'), 404)
            assert ca.list_package_version_assets(**BASE, packageVersion='1.0.0')['assets'] == []
            assert ca.describe_domain(domain=DOMAIN)['domain']['assetSizeBytes'] == 12
            deleted = ca.delete_package_versions(**BASE, versions=['1.0.0', '2.0.0'])
            assert sorted(deleted['successfulVersions']) == ['1.0.0', '2.0.0'], deleted
            refused('ResourceNotFoundException', lambda: ca.describe_package(**BASE), 404)
            assert ca.list_packages(domain=DOMAIN, repository=REPO)['packages'] == []

            publish(ca, '9.9.9', 'again.bin', b'again')
            assert ca.delete_package(**BASE)['deletedPackage']['package'] == 'tool'
            publish(ca, '9.9.9', 'again.bin', b'again')
            ca.delete_repository(domain=DOMAIN, repository=REPO)
            assert ca.describe_domain(domain=DOMAIN)['domain']['assetSizeBytes'] == 0
            ca.delete_domain(domain=DOMAIN)
        finally:
            if team.process is not None:
                team.stop()
    print('CodeArtifact generic publish, byte-exact download, Unfinished versions, status changes, dispose, delete, '
          'denial, Region isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()

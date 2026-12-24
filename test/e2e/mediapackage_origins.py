"""Drive AWS Elemental MediaPackage origin endpoints and VOD packaging configurations with boto3.

Two teams run the built simulator. Team A creates a live channel with origin
endpoints and a VOD packaging group with packaging configurations, sees DRM
refused, the quotas enforced and parents protected, survives a restart and
cleans up. Team B sees none of it. A participant without permissions is
refused with ForbiddenException before anything is stored. Run by hand:

    python -B test/e2e/mediapackage_origins.py   (needs dist/tenkacloud-simulator)
"""
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team

SPEKE = {'ResourceId': 'r', 'RoleArn': 'arn:aws:iam::000000000000:role/speke', 'SystemIds': ['81376844-f976-481e-a84e-cc25d39b0b33'],
         'Url': 'https://keys.example.test'}


def refused(call, code, status, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError(f'{call.__name__} was not refused')


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-mp-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-mp-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            live, vod = a.client('mediapackage'), a.client('mediapackage-vod')
            a.control('PUT', '/_simulator/v1/iam/principals/mp-nobody/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            token = a.control('POST', '/_simulator/v1/access', {'Principal': 'mp-nobody'})['AccessToken']
            refused(a.client('mediapackage', token=token).create_channel, 'ForbiddenException', 403, Id='denied')
            assert live.list_channels()['Channels'] == []

            live.create_channel(Id='news')
            endpoint = live.create_origin_endpoint(Id='news-hls', ChannelId='news', HlsPackage={'SegmentDurationSeconds': 6}, Tags={'team': 'a'})
            assert endpoint['ManifestName'] == 'index' and endpoint['Origination'] == 'ALLOW' and endpoint['Url'].startswith(a.endpoint), endpoint
            refused(live.create_origin_endpoint, 'UnprocessableEntityException', 422, Id='news-drm', ChannelId='news',
                    HlsPackage={'Encryption': {'SpekeKeyProvider': SPEKE}})
            refused(live.create_origin_endpoint, 'NotFoundException', 404, Id='nowhere', ChannelId='missing', HlsPackage={})
            for i in range(1, 10):
                live.create_origin_endpoint(Id=f'news-{i}', ChannelId='news', DashPackage={'ManifestWindowSeconds': 60})
            refused(live.create_origin_endpoint, 'TooManyRequestsException', 429, Id='news-10', ChannelId='news', HlsPackage={})
            first = live.list_origin_endpoints(ChannelId='news', MaxResults=4)
            ids = [e['Id'] for e in first['OriginEndpoints']]
            token = first['NextToken']
            while token:
                page = live.list_origin_endpoints(ChannelId='news', MaxResults=4, NextToken=token)
                ids += [e['Id'] for e in page['OriginEndpoints']]
                token = page.get('NextToken')
            assert len(ids) == 10 and len(set(ids)) == 10, ids
            updated = live.update_origin_endpoint(Id='news-hls', DashPackage={'ManifestWindowSeconds': 30}, TimeDelaySeconds=5)
            assert 'HlsPackage' not in updated and 'Url' not in updated and updated['TimeDelaySeconds'] == 5, updated
            refused(live.delete_channel, 'UnprocessableEntityException', 422, Id='news')

            vod.create_packaging_group(Id='library')
            vod.create_packaging_configuration(Id='hls', PackagingGroupId='library', HlsPackage={'HlsManifests': [{'ManifestName': 'main'}]})
            refused(vod.create_packaging_configuration, 'UnprocessableEntityException', 422, Id='drm', PackagingGroupId='library',
                    DashPackage={'DashManifests': [{'ManifestName': 'd'}], 'Encryption': {'SpekeKeyProvider': {k: v for k, v in SPEKE.items() if k != 'ResourceId'}}})
            refused(vod.delete_packaging_group, 'UnprocessableEntityException', 422, Id='library')
            refused(vod.create_asset, 'UnknownOperationException', 501, Id='movie', PackagingGroupId='library',
                    SourceArn='arn:aws:s3:::media/movie.m3u8', SourceRoleArn='arn:aws:iam::000000000000:role/ingest')

            other_live, other_vod = b.client('mediapackage'), b.client('mediapackage-vod')
            assert other_live.list_origin_endpoints()['OriginEndpoints'] == [] and other_vod.list_packaging_configurations()['PackagingConfigurations'] == []

            a.stop()
            a.start()
            live, vod = a.client('mediapackage'), a.client('mediapackage-vod')
            assert live.describe_origin_endpoint(Id='news-hls')['DashPackage']['ManifestWindowSeconds'] == 30
            assert live.list_tags_for_resource(ResourceArn=endpoint['Arn'])['Tags'] == {'team': 'a'}
            assert vod.describe_packaging_configuration(Id='hls')['PackagingGroupId'] == 'library'

            for endpoint_id in ids:
                live.delete_origin_endpoint(Id=endpoint_id)
            live.delete_channel(Id='news')
            vod.delete_packaging_configuration(Id='hls')
            vod.delete_packaging_group(Id='library')
            assert live.list_origin_endpoints()['OriginEndpoints'] == [] and live.list_channels()['Channels'] == []
            assert vod.list_packaging_configurations()['PackagingConfigurations'] == [] and vod.list_packaging_groups()['PackagingGroups'] == []
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
    print('MediaPackage origin endpoints and VOD packaging configurations: denial, DRM refusal, quotas, paging, parent protection, isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()

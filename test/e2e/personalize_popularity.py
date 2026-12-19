"""Import, train, deploy and query Amazon Personalize Popularity-Count through the real binary.

Run by hand, not by test/e2e/check.py or CI: `python -B test/e2e/personalize_popularity.py`
with the pinned boto3 and a built dist/tenkacloud-simulator. The fixtures
personalize.json and personalize-runtime.json reuse fixture_values().
"""
import json
import tempfile

from botocore.config import Config
from aws_catalog import Team, refused

S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required',
            s3={'addressing_style': 'path'})
RECIPE = 'arn:aws:personalize:::recipe/aws-popularity-count'
TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'Service': 'personalize.amazonaws.com'}}]})
SCHEMA = json.dumps({'type': 'record', 'name': 'Interactions', 'namespace': 'com.amazonaws.personalize.schema', 'fields': [
    {'name': 'USER_ID', 'type': 'string'}, {'name': 'ITEM_ID', 'type': 'string'},
    {'name': 'EVENT_TYPE', 'type': 'string'}, {'name': 'TIMESTAMP', 'type': 'long'}], 'version': '1.0'})


def interactions():
    """40 synthetic users: user u interacts twice with items i00..i(u%25).
    u00 also clicks zz-spam 300 times, which must not make it popular."""
    rows, users = [], {}
    ts = 1_700_000_000
    for u in range(40):
        for i in range(u % 25 + 1):
            for _ in range(2):
                rows.append(f'u{u:02d},i{i:02d},{"purchase" if i % 3 == 0 else "click"},{ts}')
                users.setdefault(f'i{i:02d}', set()).add(f'u{u:02d}')
                ts += 1
    for _ in range(300):
        rows.append(f'u00,zz-spam,click,{ts}')
        users.setdefault('zz-spam', set()).add('u00')
        ts += 1
    ranking = sorted(users, key=lambda item: (-len(users[item]), item))
    return 'USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP\n' + '\n'.join(rows) + '\n', ranking


def fixture_values():
    csv, ranking = interactions()
    return {'interactions_csv': csv, 'top_item': ranking[0], 'third_item': ranking[2]}


def policy(bucket):
    return json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': f'arn:aws:s3:::{bucket}/*'},
        {'Effect': 'Allow', 'Action': 's3:ListBucket', 'Resource': f'arn:aws:s3:::{bucket}'}]})


def main():
    csv, ranking = interactions()
    with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
        team, other = Team(a), Team(b)
        team.start()
        other.start()
        try:
            pz, rt = team.client('personalize'), team.client('personalize-runtime')
            s3, iam = team.client('s3', config=S3), team.client('iam')
            s3.create_bucket(Bucket='events')
            s3.put_object(Bucket='events', Key='interactions.csv', Body=csv.encode())
            iam.create_role(RoleName='personalize-import', AssumeRolePolicyDocument=TRUST)
            iam.put_role_policy(RoleName='personalize-import', PolicyName='read', PolicyDocument=policy('events'))
            role = 'arn:aws:iam::000000000000:role/personalize-import'
            schema = pz.create_schema(name='events', schema=SCHEMA)['schemaArn']
            group = pz.create_dataset_group(name='shop')['datasetGroupArn']
            dataset = pz.create_dataset(name='events', schemaArn=schema, datasetGroupArn=group, datasetType='Interactions')['datasetArn']
            source = {'dataLocation': 's3://events/interactions.csv'}
            refused('InvalidInputException', lambda: pz.create_dataset_import_job(
                jobName='first-incremental', datasetArn=dataset, roleArn=role, dataSource=source, importMode='INCREMENTAL'))
            job = pz.create_dataset_import_job(jobName='load', datasetArn=dataset, roleArn=role, dataSource=source)['datasetImportJobArn']
            described = pz.describe_dataset_import_job(datasetImportJobArn=job)['datasetImportJob']
            assert described['status'] == 'ACTIVE' and described['importMode'] == 'FULL', described
            denied = pz.create_dataset_import_job(jobName='no-role', datasetArn=dataset, dataSource=source)['datasetImportJobArn']
            assert pz.describe_dataset_import_job(datasetImportJobArn=denied)['datasetImportJob']['status'] == 'CREATE FAILED'
            refused('InvalidInputException', lambda: pz.create_solution(name='auto', datasetGroupArn=group, recipeArn=RECIPE))
            solution = pz.create_solution(name='popular', datasetGroupArn=group, recipeArn=RECIPE, performAutoTraining=False)['solutionArn']
            version = pz.create_solution_version(solutionArn=solution)['solutionVersionArn']
            trained = pz.describe_solution_version(solutionVersionArn=version)['solutionVersion']
            assert trained['status'] == 'ACTIVE', trained
            purchases = pz.create_solution(name='purchases', datasetGroupArn=group, recipeArn=RECIPE,
                                           performAutoTraining=False, eventType='purchase')['solutionArn']
            failed = pz.create_solution_version(solutionArn=purchases)['solutionVersionArn']
            assert pz.describe_solution_version(solutionVersionArn=failed)['solutionVersion']['status'] == 'CREATE FAILED'
            campaign = pz.create_campaign(name='home', solutionVersionArn=version)['campaignArn']
            assert pz.describe_campaign(campaignArn=campaign)['campaign']['status'] == 'ACTIVE'
            items = [i['itemId'] for i in rt.get_recommendations(campaignArn=campaign, userId='u07')['itemList']]
            assert items == ranking[:25], items
            three = rt.get_recommendations(campaignArn=campaign, userId='new-user', numResults=3)['itemList']
            assert [i['itemId'] for i in three] == ranking[:3] and all('score' not in i for i in three), three
            refused('InvalidInputException', lambda: rt.get_recommendations(campaignArn=campaign, userId='u1', filterArn=campaign))
            refused('ResourceNotFoundException', lambda: other.client('personalize-runtime').get_recommendations(campaignArn=campaign, userId='u1'), 404)
            team.stop()
            team.start()
            rt, pz = team.client('personalize-runtime'), team.client('personalize')
            again = [i['itemId'] for i in rt.get_recommendations(campaignArn=campaign, userId='u07')['itemList']]
            assert again == items, again
            pz.delete_campaign(campaignArn=campaign)
            refused('ResourceNotFoundException', lambda: rt.get_recommendations(campaignArn=campaign, userId='u07'), 404)
            pz.delete_solution(solutionArn=solution)
            pz.delete_solution(solutionArn=purchases)
            pz.delete_dataset(datasetArn=dataset)
            pz.delete_dataset_group(datasetGroupArn=group)
            pz.delete_schema(schemaArn=schema)
            print('Personalize Popularity-Count import, training, campaign, recommendations and restart passed')
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()


if __name__ == '__main__':
    main()

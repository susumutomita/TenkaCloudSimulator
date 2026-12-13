"""Drive SageMaker projects and domain metadata with boto3 against the real binary.

Projects and domains are stored metadata: nothing is provisioned, no Studio
application runs and no compute starts. The script checks the wire shapes,
refusals that change nothing, pagination, Region isolation, restart persistence
and cleanup through the pinned SDK. Run it by hand after building the binary;
no CI step runs it (the catalog fixture runs in aws_catalog_fixtures.py).
"""
import tempfile

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/studio'


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-sagemaker-') as directory:
        team = Team(directory)
        team.start()
        try:
            sm = team.client('sagemaker')
            project = sm.create_project(ProjectName='ml-platform', ProjectDescription='first',
                                        Tags=[{'Key': 'team', 'Value': 'ml'}])
            assert project['ProjectArn'] == 'arn:aws:sagemaker:us-east-1:000000000000:project/ml-platform'
            described = sm.describe_project(ProjectName='ml-platform')
            assert described['ProjectStatus'] == 'CreateCompleted' and described['ProjectId'] == project['ProjectId']
            for name in ('ml-two', 'ml-three'):
                sm.create_project(ProjectName=name)
            names, token = [], None
            while True:
                page = sm.list_projects(MaxResults=2, **({'NextToken': token} if token else {}))
                names += [p['ProjectName'] for p in page['ProjectSummaryList']]
                token = page.get('NextToken')
                if not token:
                    break
            assert names == ['ml-platform', 'ml-two', 'ml-three'], names
            sm.update_project(ProjectName='ml-platform', ProjectDescription='second')
            assert sm.describe_project(ProjectName='ml-platform')['ProjectDescription'] == 'second'

            # Provisioning that nothing performs is refused, and changes nothing.
            refused('ValidationException', lambda: sm.create_project(
                ProjectName='provisioned', ServiceCatalogProvisioningDetails={'ProductId': 'prod-1'}), 400)
            refused('ResourceNotFoundException', lambda: sm.describe_project(ProjectName='provisioned'), 400)
            refused('ValidationException', lambda: sm.list_projects(NameContains='ml'), 400)

            domain = sm.create_domain(DomainName='studio', AuthMode='IAM', VpcId='vpc-0a1b2c', SubnetIds=['subnet-0a1b2c'],
                                      DefaultUserSettings={'ExecutionRole': ROLE, 'SecurityGroups': ['sg-0a1b2c']})
            domain_id = domain['DomainId']
            assert 'Url' not in domain
            assert sm.describe_domain(DomainId=domain_id)['Status'] == 'InService'
            refused('ValidationException', lambda: sm.create_domain(
                DomainName='sso', AuthMode='SSO', VpcId='vpc-1', SubnetIds=['subnet-1'], DefaultUserSettings={'ExecutionRole': ROLE}), 400)
            refused('ValidationException', lambda: sm.update_domain(DomainId=domain_id, DefaultSpaceSettings={}), 400)
            sm.update_domain(DomainId=domain_id, SubnetIds=['subnet-0d4e5f'])
            assert sm.describe_domain(DomainId=domain_id)['SubnetIds'] == ['subnet-0d4e5f']
            assert [d['DomainId'] for d in sm.list_domains()['Domains']] == [domain_id]
            for call in (lambda: sm.create_user_profile(DomainId=domain_id, UserProfileName='u'),
                         lambda: sm.create_training_job(TrainingJobName='j', RoleArn=ROLE, AlgorithmSpecification={'TrainingInputMode': 'File'},
                                                        OutputDataConfig={'S3OutputPath': 's3://b/o'},
                                                        ResourceConfig={'InstanceType': 'ml.m5.large', 'InstanceCount': 1, 'VolumeSizeInGB': 1},
                                                        StoppingCondition={'MaxRuntimeInSeconds': 60})):
                refused('UnknownOperationException', call, 501)

            tokyo = team.client('sagemaker', region='ap-northeast-1')
            assert tokyo.list_projects()['ProjectSummaryList'] == [] and tokyo.list_domains()['Domains'] == []
            refused('ResourceNotFoundException', lambda: tokyo.describe_project(ProjectName='ml-platform'), 400)

            team.stop()
            team.start()
            sm = team.client('sagemaker')
            assert sm.describe_project(ProjectName='ml-platform')['ProjectDescription'] == 'second'
            assert sm.describe_domain(DomainId=domain_id)['SubnetIds'] == ['subnet-0d4e5f']
            assert sm.list_tags(ResourceArn=project['ProjectArn'])['Tags'] == [{'Key': 'team', 'Value': 'ml'}]

            for name in ('ml-platform', 'ml-two', 'ml-three'):
                sm.delete_project(ProjectName=name)
            sm.delete_domain(DomainId=domain_id, RetentionPolicy={'HomeEfsFileSystem': 'Retain'})
            assert sm.list_projects()['ProjectSummaryList'] == [] and sm.list_domains()['Domains'] == []
            refused('ResourceNotFound', lambda: sm.describe_domain(DomainId=domain_id), 400)
        finally:
            if team.process is not None:
                team.stop()
    print('SageMaker projects and domain metadata, refusals, pagination, Region isolation, restart persistence and cleanup passed.')


if __name__ == '__main__':
    main()

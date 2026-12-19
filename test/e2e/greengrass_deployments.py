"""Drive AWS IoT Greengrass V2 components and deployments through the built binary.

Two teams run separate simulator processes. One team creates a component from
a JSON recipe and a second version from a YAML recipe, deploys them to an AWS
IoT thing, replaces the deployment, restarts, cancels and deletes. The other team sees
none of it. Run by hand with the pinned boto3; no CI step runs it.
"""
import json
import tempfile

from aws_catalog import Team, refused

JSON_RECIPE = json.dumps({'RecipeFormatVersion': '2020-01-25', 'ComponentName': 'com.example.Sensor', 'ComponentVersion': '1.0.0',
                          'ComponentPublisher': 'Example', 'Manifests': [{'Platform': {'os': 'linux'}, 'Lifecycle': {'run': 'echo reading'}}]})
YAML_RECIPE = """RecipeFormatVersion: '2020-01-25'
ComponentName: com.example.Sensor
ComponentVersion: 1.1.0
ComponentPublisher: Example
Manifests:
  - Platform:
      os: linux
    Lifecycle:
      run: echo reading v1.1
"""


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            gg, iot = team.client('greengrassv2'), team.client('iot')
            thing = iot.create_thing(thingName='line-1-core')['thingArn']
            v1 = gg.create_component_version(inlineRecipe=JSON_RECIPE.encode(), tags={'line': '1'})['arn']
            v2 = gg.create_component_version(inlineRecipe=YAML_RECIPE.encode())['arn']
            assert gg.get_component(arn=v2)['recipeOutputFormat'] == 'YAML'
            as_json = json.loads(gg.get_component(arn=v2, recipeOutputFormat='JSON')['recipe'])
            assert as_json['Manifests'][0]['Lifecycle']['run'] == 'echo reading v1.1'
            [component] = gg.list_components()['components']
            assert component['latestVersion']['componentVersion'] == '1.1.0'
            versions = [v['componentVersion'] for v in gg.list_component_versions(arn=component['arn'])['componentVersions']]
            assert versions == ['1.1.0', '1.0.0'], versions
            first_deployment = gg.create_deployment(targetArn=thing, deploymentName='line-1',
                                                    components={'com.example.Sensor': {'componentVersion': '1.0.0'}})['deploymentId']
            second_deployment = gg.create_deployment(targetArn=thing, deploymentName='line-1',
                                                     components={'com.example.Sensor': {'componentVersion': '1.1.0'}})['deploymentId']
            old = gg.get_deployment(deploymentId=first_deployment)
            assert old['deploymentStatus'] == 'CANCELED' and not old['isLatestForTarget']
            refused('ConflictException', lambda: gg.delete_deployment(deploymentId=second_deployment), 409)
            refused('ResourceNotFoundException', lambda: gg.create_deployment(targetArn=thing.replace('line-1-core', 'absent'),
                                                                             components={}), 404)
            refused('ValidationException', lambda: gg.list_components(scope='PUBLIC'), 400)
            gg.update_connectivity_info(thingName='line-1-core', connectivityInfo=[{'id': 'lan', 'hostAddress': '192.0.2.20', 'portNumber': 8883}])
            assert gg.list_core_devices()['coreDevices'] == []
            refused('ResourceNotFoundException', lambda: gg.get_core_device(coreDeviceThingName='line-1-core'), 404)

            other_gg = other.client('greengrassv2')
            assert other_gg.list_components()['components'] == [] and other_gg.list_deployments()['deployments'] == []
            refused('ResourceNotFoundException', lambda: other_gg.get_deployment(deploymentId=second_deployment), 404)

            team.stop()
            team.start()
            gg = team.client('greengrassv2')
            latest = gg.get_deployment(deploymentId=second_deployment)
            assert latest['deploymentStatus'] == 'ACTIVE' and latest['revisionId'] == '2', latest
            assert gg.describe_component(arn=v1)['tags'] == {'line': '1'}
            assert gg.get_connectivity_info(thingName='line-1-core')['connectivityInfo'][0]['hostAddress'] == '192.0.2.20'
            history = [d['deploymentId'] for d in gg.list_deployments(historyFilter='ALL')['deployments']]
            assert history == [first_deployment, second_deployment], history

            gg.cancel_deployment(deploymentId=second_deployment)
            for deployment in (first_deployment, second_deployment):
                gg.delete_deployment(deploymentId=deployment)
            for version in (v1, v2):
                gg.delete_component(arn=version)
            assert gg.list_components()['components'] == [] and gg.list_deployments(historyFilter='ALL')['deployments'] == []
            team.client('iot').delete_thing(thingName='line-1-core')
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()
    print('Greengrass V2 components from JSON and YAML recipes, a replaced deployment, restart, second team isolation and cleanup passed.')


if __name__ == '__main__':
    main()

"""Two teams and official Azure clients for the scripts of the Azure data planes.

Each team has its own simulator process, state file and tokens. The clients get
credentials that are public fixture data: the simulator checks its own access
token, which the transport adds, and nothing else. No Azure account is used.
"""
from contextlib import contextmanager
import tempfile
from urllib.parse import urlsplit

from azure.core.pipeline.transport import RequestsTransport
import requests

from aws_catalog import Team
from azure_catalog_fixtures import client as management

GROUP = 'data-planes'


def transport(team, token):
    """Send to the team's own simulator only, with a token or with none."""
    class Local(requests.Session):
        def send(self, request, **kwargs):
            target = urlsplit(request.url)
            assert (target.scheme, target.netloc) == ('http', f'127.0.0.1:{team.port}'), 'the client left its simulator'
            return super().send(request, **{**kwargs, 'allow_redirects': False})

    session = Local()
    session.trust_env = False
    if token:
        session.headers['X-Simulator-Token'] = token
    return RequestsTransport(session=session, use_env_settings=False)


def refused(status, call, *args, **kwargs):
    """Require that the service refuses the call with this status."""
    from azure.core.exceptions import HttpResponseError
    try:
        result = call(*args, **kwargs)
        if hasattr(result, 'by_page'):
            list(result)
    except HttpResponseError as error:
        assert error.status_code == status, (error.status_code, error.message)
        return error
    raise AssertionError(f'expected HTTP {status}')


def outsider(team):
    """A participant whose AWS policy allows everything. It is not the Azure owner."""
    team.control('PUT', '/_simulator/v1/iam/principals/azure-outsider/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': 'azure-outsider'})['AccessToken']


@contextmanager
def teams():
    with tempfile.TemporaryDirectory(prefix='tcsim-azure-a-') as a, tempfile.TemporaryDirectory(prefix='tcsim-azure-b-') as b:
        both = Team(a), Team(b)
        try:
            for team in both:
                team.start()
                management(team, 'resources').resource_groups.create_or_update(GROUP, {'location': 'eastus'})
            yield both
        finally:
            for team in both:
                if team.process is not None:
                    team.stop()

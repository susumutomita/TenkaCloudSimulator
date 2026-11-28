"""Verify native password clients with stock boto3 and independently check real JWTs."""
import base64
from contextlib import ExitStack, contextmanager
import json
import os
from pathlib import Path
import secrets
import tempfile
import time
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

import boto3
from botocore import UNSIGNED
from botocore.config import Config
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding, rsa

from azure_queue_cli import running_cli, verify_binary
from cognito_groups import client, refused

FLOWS = ['ALLOW_USER_PASSWORD_AUTH', 'ALLOW_REFRESH_TOKEN_AUTH']


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        raise ValueError('a local key document must not redirect')


def public_client(stack, session, team):
    sdk = session.client('cognito-idp', endpoint_url=team.endpoint, region_name='us-east-1',
        config=Config(signature_version=UNSIGNED, proxies={}, retries={'total_max_attempts': 1},
                      connect_timeout=3, read_timeout=6))
    stack.callback(sdk.close)

    def authorize_local(request, **kwargs):
        assert request.method == 'POST' and request.url == team.endpoint + '/'
        assert 'Authorization' not in request.headers and 'X-Simulator-Principal' not in request.headers
        assert request.headers['X-Amz-Target'].decode().split('.')[-1] in {
            'SignUp', 'InitiateAuth', 'GetUser', 'RevokeToken'}
        request.headers['X-Simulator-Token'] = team.token
    sdk.meta.events.register('before-send.cognito-identity-provider', authorize_local)
    return sdk


def b64url(text):
    return base64.b64decode(text + '=' * (-len(text) % 4), altchars=b'-_', validate=True)


def public_keys(team, pool):
    issuer = team.endpoint + '/_simulator/cognito/pools/' + pool
    opener = build_opener(ProxyHandler({}), NoRedirect())
    request = Request(issuer + '/.well-known/jwks.json', headers={'X-Simulator-Token': team.token})
    with opener.open(request, timeout=5) as response:
        assert response.status == 200 and response.geturl() == request.full_url
        keys = json.loads(response.read(8193))['keys']
    assert len(keys) == 2 and len({key['kid'] for key in keys}) == 2
    for key in keys:
        assert set(key) == {'kty', 'kid', 'use', 'alg', 'n', 'e'}
        assert (key['kty'], key['alg'], key['use']) == ('RSA', 'RS256', 'sig')
    return issuer, keys


def verify_token(raw, issuer, keys, purpose, cid, sub):
    header, payload, signature = raw.split('.')
    h = json.loads(b64url(header))
    assert h['alg'] == 'RS256'
    key, = [item for item in keys if item['kid'] == h['kid']]
    public = rsa.RSAPublicNumbers(int.from_bytes(b64url(key['e']), 'big'),
                                  int.from_bytes(b64url(key['n']), 'big')).public_key()
    assert public.key_size == 2048
    public.verify(b64url(signature), (header + '.' + payload).encode(), padding.PKCS1v15(), hashes.SHA256())
    claims = json.loads(b64url(payload))
    assert (claims['iss'], claims['sub'], claims['token_use']) == (issuer, sub, purpose)
    assert claims['auth_time'] <= claims['iat'] <= time.time() < claims['exp']
    assert claims['exp'] - claims['iat'] == 3600
    if purpose == 'access':
        assert claims['client_id'] == cid and claims['scope'] == 'aws.cognito.signin.user.admin'
    else:
        assert claims['aud'] == cid
    return h['kid'], claims


def login(sdk, cid, password):
    return sdk.initiate_auth(ClientId=cid, AuthFlow='USER_PASSWORD_AUTH',
        AuthParameters={'USERNAME': 'learner', 'PASSWORD': password})['AuthenticationResult']


def renew(sdk, cid, refresh):
    return sdk.initiate_auth(ClientId=cid, AuthFlow='REFRESH_TOKEN_AUTH',
                             AuthParameters={'REFRESH_TOKEN': refresh})['AuthenticationResult']


def remove_pool(admin, pool):
    admin.delete_user_pool(UserPoolId=pool)
    refused(admin.describe_user_pool, 'ResourceNotFoundException', 400, UserPoolId=pool)


@contextmanager
def retain_pool_until_restart(admin, pool):
    try:
        yield
    except BaseException:
        remove_pool(admin, pool)
        raise


def seed(admin, public):
    pool = admin.create_user_pool(PoolName='password-practice')['UserPool']['Id']
    with retain_pool_until_restart(admin, pool):
        cid = admin.create_user_pool_client(UserPoolId=pool, ClientName='practice', ExplicitAuthFlows=FLOWS,
            GenerateSecret=False, EnableTokenRevocation=True, PreventUserExistenceErrors='ENABLED')['UserPoolClient']['ClientId']
        desc = admin.describe_user_pool_client(UserPoolId=pool, ClientId=cid)['UserPoolClient']
        assert desc['ExplicitAuthFlows'] == FLOWS and desc['EnableTokenRevocation'] and 'ClientSecret' not in desc
        password = 'Aa1!' + secrets.token_hex(16)
        signup = public.sign_up(ClientId=cid, Username='learner', Password=password)
        assert signup['UserConfirmed'] is False and 'CodeDeliveryDetails' not in signup
        sub = signup['UserSub']
        assert admin.admin_get_user(UserPoolId=pool, Username=sub)['UserStatus'] == 'UNCONFIRMED'
        refused(public.initiate_auth, 'UserNotConfirmedException', 400, ClientId=cid,
                AuthFlow='USER_PASSWORD_AUTH', AuthParameters={'USERNAME':'learner', 'PASSWORD':password})
        admin.admin_confirm_sign_up(UserPoolId=pool, Username=sub)
        assert admin.admin_get_user(UserPoolId=pool, Username=sub)['UserStatus'] == 'CONFIRMED'
        return pool, cid, sub, password


def exercise(exe, base):
    session = boto3.Session()
    with running_cli(exe, base/'peer') as peer, ExitStack() as peerstack:
        peer_admin = client(peerstack, session, peer, 'cognito-idp')
        peer_public = public_client(peerstack, session, peer)
        pp, pc, ps, pw = seed(peer_admin, peer_public)
        peerstack.callback(remove_pool, peer_admin, pp)
        pt = login(peer_public, pc, pw)
        with running_cli(exe, base/'owner') as owner, ExitStack() as stack:
            admin = client(stack, session, owner, 'cognito-idp')
            public = public_client(stack, session, owner)
            pool, cid, sub, password = seed(admin, public)
            stack.enter_context(retain_pool_until_restart(admin, pool))
            assert owner.port != peer.port and owner.token != peer.token and sub != ps and cid != pc
            admin.create_group(UserPoolId=pool, GroupName='readers')
            admin.admin_add_user_to_group(UserPoolId=pool, GroupName='readers', Username=sub)
            a, b = login(public, cid, password), login(public, cid, password)
            assert a['ExpiresIn'] == b['ExpiresIn'] == 3600 and a['TokenType'] == 'Bearer'
            assert a['RefreshToken'] != b['RefreshToken']
            issuer, keys = public_keys(owner, pool)
            aid, ac = verify_token(a['AccessToken'], issuer, keys, 'access', cid, sub)
            iid, ic = verify_token(a['IdToken'], issuer, keys, 'id', cid, sub)
            _, bc = verify_token(b['AccessToken'], issuer, keys, 'access', cid, sub)
            assert aid != iid and ac['origin_jti'] == ic['origin_jti'] != bc['origin_jti']
            assert ac['cognito:groups'] == ic['cognito:groups'] == ['readers']
            assert public.get_user(AccessToken=a['AccessToken'])['UserAttributes'] == [{'Name':'sub', 'Value':sub}]
            refused(public.get_user, 'NotAuthorizedException', 400, AccessToken=a['IdToken'])
            refused(peer_public.get_user, 'NotAuthorizedException', 400, AccessToken=a['AccessToken'])
            admin.admin_remove_user_from_group(UserPoolId=pool, GroupName='readers', Username=sub)
            fresh = renew(public, cid, a['RefreshToken'])
            _, renewed = verify_token(fresh['AccessToken'], issuer, keys, 'access', cid, sub)
            assert 'RefreshToken' not in fresh and 'cognito:groups' not in renewed
            assert renewed['origin_jti'] == ac['origin_jti'] and renewed['jti'] != ac['jti']
            refused(public.revoke_token, 'UnsupportedTokenTypeException', 400, ClientId=cid, Token=a['IdToken'])
            refused(public.revoke_token, 'UnsupportedTokenTypeException', 400, ClientId=cid, Token=a['AccessToken'])
            refused(public.revoke_token, 'UnauthorizedException', 400, ClientId=pc, Token=a['RefreshToken'])
            assert public.get_user(AccessToken=a['AccessToken'])['Username'] == 'learner'
            public.revoke_token(ClientId=cid, Token=a['RefreshToken'])
            for previously_usable in (a, fresh):
                refused(public.get_user, 'NotAuthorizedException', 400, AccessToken=previously_usable['AccessToken'])
            verify_token(a['AccessToken'], issuer, keys, 'access', cid, sub)
            assert public.get_user(AccessToken=b['AccessToken'])['Username'] == 'learner'
        with running_cli(exe, base/'owner') as reopened, ExitStack() as stack:
            admin = client(stack, session, reopened, 'cognito-idp')
            public = public_client(stack, session, reopened)
            try:
                next_issuer, next_keys = public_keys(reopened, pool)
                assert next_keys == keys
                refused(public.initiate_auth, 'NotAuthorizedException', 400, ClientId=cid,
                        AuthFlow='REFRESH_TOKEN_AUTH', AuthParameters={'REFRESH_TOKEN':a['RefreshToken']})
                still = renew(public, cid, b['RefreshToken'])
                _, sc = verify_token(still['AccessToken'], next_issuer, next_keys, 'access', cid, sub)
                assert sc['origin_jti'] == bc['origin_jti']
                assert public.get_user(AccessToken=still['AccessToken'])['Username'] == 'learner'
                assert peer_public.get_user(AccessToken=pt['AccessToken'])['Username'] == 'learner'
                admin.delete_user_pool_client(UserPoolId=pool, ClientId=cid)
                refused(public.get_user, 'NotAuthorizedException', 400, AccessToken=still['AccessToken'])
            finally:
                remove_pool(admin, pool)
        assert peer_public.get_user(AccessToken=pt['AccessToken'])['Username'] == 'learner'


if __name__ == '__main__':
    binary = verify_binary(os.environ.get('SIMULATOR_BINARY', 'dist/tenkacloud-simulator'),
                           os.environ.get('SIMULATOR_BINARY_SHA256'))
    with tempfile.TemporaryDirectory(prefix='cognito-password-') as private:
        exercise(binary, Path(private))
    print('Cognito password: two independent families, verified public keys, online revocation, two teams, reopen and cleanup passed.')

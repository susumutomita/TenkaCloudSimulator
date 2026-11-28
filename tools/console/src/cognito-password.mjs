const prefix = 'AWSCognitoIdentityProviderService.';
const operations = ['SignUp', 'InitiateAuth', 'GetUser', 'RevokeToken'];
const errors = new Set(['InvalidParameterException', 'InvalidPasswordException', 'UsernameExistsException',
  'UserNotConfirmedException', 'UserNotFoundException', 'PasswordResetRequiredException', 'NotAuthorizedException',
  'UnauthorizedException', 'UnsupportedTokenTypeException', 'ResourceNotFoundException',
  'TooManyRequestsException', 'LimitExceededException']);

export function cognitoPasswordAvailable(capabilities) {
  const service = capabilities?.services?.['cognito-idp'];
  const profile = service?.passwordClient;
  return profile?.console === true && service.console === true && service.signIn === true && Array.isArray(service.operations)
    && operations.every(op => service.operations.includes(op))
    && Array.isArray(profile.flows) && ['USER_PASSWORD_AUTH', 'REFRESH_TOKEN_AUTH'].every(flow => profile.flows.includes(flow));
}

export function cognitoParticipantScope(capabilities) {
  if (capabilities?.consoleScope || !cognitoPasswordAvailable(capabilities)) return null;
  if (capabilities.identitySelection === true) return 'operator';
  return typeof capabilities.principal === 'string' && capabilities.principal
    ? 'participant:' + capabilities.principal : null;
}

export async function currentParticipantScope(signal) {
  const response = await fetch('/_simulator/v1/capabilities', {
    credentials:'same-origin', redirect:'error', cache:'no-store', signal
  });
  if (!response.ok || response.headers.get('X-Simulator-Authentication') !== 'required') return null;
  return cognitoParticipantScope(await response.json());
}

function malformed() { return new Error('InvalidResponse'); }
const subject = value => typeof value === 'string' && /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(value);
const present = value => typeof value === 'string' && value.length > 0;
function credentials(response, previousRefresh) {
  const data = response?.AuthenticationResult;
  if (data?.TokenType !== 'Bearer' || data.ExpiresIn !== 3600 || !present(data.AccessToken) ||
      !present(data.IdToken) || data.AccessToken === data.IdToken ||
      (previousRefresh ? data.RefreshToken !== undefined : !present(data.RefreshToken))) throw malformed();
  return {access: data.AccessToken, refresh: previousRefresh || data.RefreshToken};
}

export function passwordClient(send = globalThis.fetch) {
  async function call(operation, input, signal) {
    signal.throwIfAborted();
    const response = await send('/', {method: 'POST', credentials: 'same-origin', redirect: 'error', cache: 'no-store',
      headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': prefix + operation},
      body: JSON.stringify(input), signal});
    signal.throwIfAborted();
    if (!response.ok) {
      const problem = await response.json().catch(() => null);
      signal.throwIfAborted();
      const name = typeof problem?.__type === 'string' ? problem.__type.split('#').at(-1) : '';
      const error = new Error(errors.has(name) ? name : 'RequestFailed');
      error.status = response.status;
      error.definitive = response.status >= 400 && response.status < 500;
      throw error;
    }
    const text = await response.text();
    signal.throwIfAborted();
    if (operation === 'RevokeToken' && text === '') return {};
    return JSON.parse(text);
  }
  return {
    async signUp(client, username, password, signal) {
      const value = await call('SignUp', {ClientId:client, Username:username, Password:password}, signal);
      if (value?.UserConfirmed !== false || !subject(value.UserSub)) throw malformed();
      return value.UserSub;
    },
    async signIn(client, username, password, signal) {
      return credentials(await call('InitiateAuth', {ClientId:client, AuthFlow:'USER_PASSWORD_AUTH',
        AuthParameters:{USERNAME:username, PASSWORD:password}}, signal));
    },
    async renew(client, refresh, signal) {
      return credentials(await call('InitiateAuth', {ClientId:client, AuthFlow:'REFRESH_TOKEN_AUTH',
        AuthParameters:{REFRESH_TOKEN:refresh}}, signal), refresh);
    },
    async current(access, signal) {
      const value = await call('GetUser', {AccessToken:access}, signal);
      if (!present(value?.Username) || !Array.isArray(value.UserAttributes)) throw malformed();
      const ids = value.UserAttributes.filter(attr => attr?.Name === 'sub');
      if (ids.length !== 1 || !subject(ids[0].Value)) throw malformed();
      return {username:value.Username, sub:ids[0].Value};
    },
    async revoke(client, refresh, signal) {
      const value = await call('RevokeToken', {ClientId:client, Token:refresh}, signal);
      if (!value || Array.isArray(value) || typeof value !== 'object' || Object.keys(value).length) throw malformed();
    }
  };
}

"use strict";

(async () => {
  const spec = "/_simulator/docs/cognito-password.json";
  const prefix = "AWSCognitoIdentityProviderService.";
  const operations = ["SignUp", "InitiateAuth", "GetUser", "RevokeToken"];
  const client = document.getElementById("client");
  const username = document.getElementById("username");
  const password = document.getElementById("password");
  const status = document.getElementById("session-status");
  let active, session, subject, uncertain = false;

  function discard() {
    active?.abort();
    active = session = subject = undefined;
    uncertain = false;
    password.value = "";
    status.textContent = "No application session selected.";
  }
  client.addEventListener("input", discard);
  username.addEventListener("input", discard);
  document.getElementById("discard").addEventListener("click", discard);
  window.addEventListener("pagehide", discard);

  async function simulatorScope(signal) {
    const response = await fetch("/_simulator/v1/capabilities", {
      credentials:"same-origin", redirect:"error", cache:"no-store", signal
    });
    if (!response.ok || response.headers.get("X-Simulator-Authentication") !== "required") return null;
    const caps = await response.json();
    const service = caps.services?.["cognito-idp"];
    if (caps.consoleScope || service?.passwordClient?.scalar !== true || service?.scalar !== true ||
        !operations.every(op => service.operations?.includes(op))) return null;
    if (caps.identitySelection === true) return "operator";
    return typeof caps.principal === "string" && caps.principal ? "participant:" + caps.principal : null;
  }
  const mountedScope = await simulatorScope();
  if (!mountedScope) {
    status.textContent = "This simulator session does not offer the Cognito participant reference.";
    return;
  }
  document.getElementById("selection").disabled = false;

  const definition = await fetch(spec, {credentials:"same-origin", redirect:"error"});
  if (!definition.ok) throw Error("The local Cognito definition could not be loaded.");
  const schema = await definition.json();
  schema.servers = [{url:location.origin}];

  function requireInput(valid) {
    if (!valid) throw Error("Choose the matching target and example, enter the selected client and username, and use the password field for credentials.");
  }
  function keys(value, expected) {
    return value && typeof value === "object" && !Array.isArray(value) &&
      Object.keys(value).sort().join(",") === expected.sort().join(",");
  }
  function nativeBody(op, value, enteredPassword) {
    requireInput(client.value && username.value);
    if (op === "GetUser") {
      requireInput(keys(value, ["AccessToken"]) && value.AccessToken === "@current-access" && session);
      return {AccessToken:session.access};
    }
    requireInput(value?.ClientId === "@selected-client");
    if (op === "RevokeToken") {
      requireInput(keys(value, ["ClientId","Token"]) && value.Token === "@current-refresh" && session && !uncertain);
      return {ClientId:client.value, Token:session.refresh};
    }
    if (op === "InitiateAuth" && value.AuthFlow === "REFRESH_TOKEN_AUTH") {
      requireInput(keys(value, ["ClientId","AuthFlow","AuthParameters"]) &&
        keys(value.AuthParameters, ["REFRESH_TOKEN"]) && value.AuthParameters.REFRESH_TOKEN === "@current-refresh" && session && !uncertain);
      return {ClientId:client.value, AuthFlow:value.AuthFlow, AuthParameters:{REFRESH_TOKEN:session.refresh}};
    }
    requireInput(!session && !uncertain && enteredPassword);
    if (op === "SignUp") {
      requireInput(keys(value, ["ClientId","Username","Password"]) && value.Username === "@selected-user" && value.Password === "@entered-password");
      return {ClientId:client.value, Username:username.value, Password:enteredPassword};
    }
    requireInput(op === "InitiateAuth" && keys(value, ["ClientId","AuthFlow","AuthParameters"]) &&
      value.AuthFlow === "USER_PASSWORD_AUTH" && keys(value.AuthParameters, ["USERNAME","PASSWORD"]) &&
      value.AuthParameters.USERNAME === "@selected-user" && value.AuthParameters.PASSWORD === "@entered-password");
    return {ClientId:client.value, AuthFlow:value.AuthFlow, AuthParameters:{USERNAME:username.value, PASSWORD:enteredPassword}};
  }

  function presented(response, data) {
    return new Response(JSON.stringify(data), {status:response.status, statusText:response.statusText,
      headers:{"Content-Type":"application/x-amz-json-1.1", "Cache-Control":"no-store"}});
  }
  async function send(input, init) {
    const request = new Request(typeof input === "string" ? new URL(input, location.href) : input, init);
    const url = new URL(request.url);
    if (url.origin !== location.origin || url.username || url.password || url.hash || url.search)
      throw Error("Use this local simulator endpoint.");
    if (request.method === "GET" && url.pathname === spec)
      return fetch(url, {credentials:"same-origin", redirect:"error", signal:request.signal});
    const target = request.headers.get("X-Amz-Target") || "";
    const op = target.slice(prefix.length);
    if (request.method !== "POST" || url.pathname !== "/" || !target.startsWith(prefix) || !operations.includes(op))
      throw Error("Choose a supported participant operation.");
    if (active) throw Error("Another request is in progress.");
    const controller = new AbortController();
    const signal = AbortSignal.any([request.signal, controller.signal]);
    const chosenClient = client.value, chosenUser = username.value, enteredPassword = password.value;
    active = controller;
    let sent = false;
    try {
      let value;
      try { value = await request.json(); } catch { throw Error("Choose a valid JSON request example."); }
      if (active !== controller || signal.aborted || chosenClient !== client.value || chosenUser !== username.value)
        throw Error("The selected session changed.");
      const currentScope = await simulatorScope(signal);
      if (active !== controller || signal.aborted) throw Error("The selected session changed.");
      if (currentScope !== mountedScope) {
        discard();
        document.getElementById("selection").disabled = true;
        status.textContent = "The simulator session changed. Reload this reference to select a new application session.";
        throw Error("The simulator session changed.");
      }
      const body = nativeBody(op, value, enteredPassword);
      if ((body.Password || body.AuthParameters?.PASSWORD) && password.value === enteredPassword) password.value = "";
      if (op === "GetUser") status.textContent = "Checking the selected user.";
      sent = true;
      const response = await fetch(url, {method:"POST", credentials:"same-origin", redirect:"error", cache:"no-store",
        headers:{"Content-Type":"application/x-amz-json-1.1", "X-Amz-Target":target}, body:JSON.stringify(body), signal});
      const raw = await response.text();
      const emptyRevoke = op === "RevokeToken" && response.ok && raw === "";
      const data = emptyRevoke ? {} : JSON.parse(raw);
      if (active !== controller || signal.aborted || chosenClient !== client.value || chosenUser !== username.value)
        throw Error("The selected session changed.");
      if (!response.ok) {
        if (response.status === 401 || response.status === 403) discard();
        else if (op === "GetUser") status.textContent = "Cognito could not verify the selected user.";
        else status.textContent = "Cognito refused the selected request.";
        if (response.status >= 500 && op !== "GetUser") {
          uncertain = true;
          status.textContent = "Request outcome unknown. Check the current user or discard this local session.";
        }
        return presented(response, data);
      }
      if (op === "InitiateAuth") {
        const result = data.AuthenticationResult;
        const first = body.AuthFlow === "USER_PASSWORD_AUTH";
        const present = text => typeof text === "string" && text.length > 0;
        if (result?.TokenType !== "Bearer" || result.ExpiresIn !== 3600 || !present(result.AccessToken) ||
            !present(result.IdToken) || result.IdToken === result.AccessToken ||
            (first ? !present(result.RefreshToken) : result.RefreshToken !== undefined))
          throw Error("Invalid authentication response.");
        session = {access:result.AccessToken, refresh:first ? result.RefreshToken : session.refresh};
        status.textContent = "Cognito issued credentials for this selection. Send GetUser to verify its identity.";
        return presented(response, {AuthenticationResult:{TokenType:result.TokenType, ExpiresIn:result.ExpiresIn}});
      }
      if (op === "GetUser") {
        const ids = Array.isArray(data.UserAttributes) ? data.UserAttributes.filter(item => item?.Name === "sub") : [];
        if (data.Username !== chosenUser || ids.length !== 1 || !ids[0].Value || (subject && ids[0].Value !== subject)) {
          discard();
          throw Error("Cognito returned a different identity.");
        }
        subject = ids[0].Value;
        status.textContent = "Cognito verified the selected user.";
      } else if (op === "SignUp") {
        if (data.UserConfirmed !== false || typeof data.UserSub !== "string" || !data.UserSub) throw Error("Invalid sign-up response.");
        subject = data.UserSub;
        status.textContent = "User registered. A pool administrator must confirm this user before sign-in.";
      } else {
        if (!keys(data, [])) throw Error("Invalid revocation response.");
        status.textContent = "Cognito acknowledged revocation. Send GetUser to check the previous access token.";
      }
      return emptyRevoke ? new Response(null,{status:response.status, headers:response.headers}) : presented(response, data);
    } catch (error) {
      if (!sent) throw error;
      if (active === controller && op === "GetUser") status.textContent = "The current user could not be verified.";
      if (active === controller && op !== "GetUser") {
        uncertain = true;
        status.textContent = "Request outcome unknown. Check the current user or discard this local session.";
      }
      throw Error("The local Cognito response could not be verified.");
    } finally {
      if (active === controller) active = undefined;
    }
  }

  Scalar.createApiReference("#reference", {content:JSON.stringify(schema), plugins:[SimulatorAWSJSONRenderer],
    withDefaultFonts:false, persistAuth:false, telemetry:false, agent:{disabled:true}, proxyUrl:"", customFetch:send});
})();

"use strict";

(() => {
  const specPath = "/_simulator/docs/claude-platform.json";
  const routes = /^\/v1\/(organizations\/workspaces(\/\w+(\/archive)?)?|files(\/\w+(\/content)?)?|messages|models(\/[\w-]+)?)$/;
  const regions = new Set(["us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"]);
  const passed = ["accept", "content-type", "anthropic-version", "anthropic-workspace-id"];
  Scalar.createApiReference("#reference", {
    url: specPath,
    withDefaultFonts: false,
    hideClientButton: true,
    showDeveloperTools: "never",
    telemetry: false,
    agent: { disabled: true },
    proxyUrl: "",
    persistAuth: false,
    customFetch: async (input, init) => {
      const request = new Request(typeof input === "string" ? new URL(input, location.href) : input, init);
      const url = new URL(request.url);
      const deny = () => new Error("Select a documented operation on the local Claude Platform on AWS endpoint.");
      if (url.origin !== location.origin || url.hash || url.username || url.password) throw deny();
      const options = { credentials: "same-origin", mode: "same-origin", redirect: "error", signal: request.signal };
      if (request.method === "GET" && url.pathname === specPath) return fetch(url, options);
      const region = request.headers.get("x-simulator-region") || "us-east-1";
      if (!routes.test(url.pathname) || !regions.has(region)) throw deny();
      const headers = { "x-simulator-service": "aws-external-anthropic", "x-simulator-region": region };
      for (const name of passed) if (request.headers.has(name)) headers[name] = request.headers.get(name);
      const body = request.method === "POST" ? await request.arrayBuffer() : undefined;
      return fetch(url, { ...options, method: request.method, body, headers });
    },
  });
})();

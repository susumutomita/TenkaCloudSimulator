"use strict";

(() => {
  const specPath = "/_simulator/docs/codecatalyst.json";
  const routes = [
    ["POST", /^\/v1\/spaces$/],
    ["GET PATCH DELETE", /^\/v1\/spaces\/[\w.-]+$/],
    ["POST PUT", /^\/v1\/spaces\/[\w.-]+\/projects$/],
    ["GET PATCH DELETE", /^\/v1\/spaces\/[\w.-]+\/projects\/[\w.-]+$/],
    ["POST", /^\/v1\/spaces\/[\w.-]+\/projects\/[\w.-]+\/workflows$/],
    ["GET", /^\/v1\/spaces\/[\w.-]+\/projects\/[\w.-]+\/workflows\/[\da-f-]+$/i],
  ];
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
      const deny = () => new Error("Select a documented CodeCatalyst operation in this simulator.");
      if (url.origin !== location.origin || url.hash || url.username || url.password) throw deny();
      const options = { credentials: "same-origin", mode: "same-origin", redirect: "error", signal: request.signal };
      if (request.method === "GET" && url.pathname === specPath && !url.search) return fetch(url, options);
      if (!routes.some(([methods, path]) => methods.split(" ").includes(request.method) && path.test(url.pathname))) throw deny();
      const headers = { "x-simulator-service": "codecatalyst", "content-type": "application/json" };
      const body = ["POST", "PUT", "PATCH"].includes(request.method) ? await request.arrayBuffer() : undefined;
      return fetch(url, { ...options, method: request.method, body, headers });
    },
  });
})();

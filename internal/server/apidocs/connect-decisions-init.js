"use strict";

(() => {
  const spec = "/_simulator/docs/connect-decisions.json";
  const instances = /^\/_simulator\/v1\/connect-decisions\/[a-z0-9-]+\/instances$/;
  const insights = /^\/_simulator\/v1\/connect-decisions\/[a-z0-9-]+\/instances\/[a-f0-9-]+\/insights$/;
  const action = /^\/_simulator\/v1\/connect-decisions\/[a-z0-9-]+\/instances\/[a-f0-9-]+\/insights\/[\w-]+$/;
  Scalar.createApiReference("#reference", {
    url: spec,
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
      const path = url.pathname, method = request.method;
      const allowed = method === "GET" && (path === spec || instances.test(path) || insights.test(path))
        || method === "POST" && action.test(path);
      if (url.origin !== location.origin || url.username || url.password || url.search || url.hash || !allowed) {
        throw new Error("Select a local Connect Decisions operation.");
      }
      const options = { method, credentials:"same-origin", mode:"same-origin", cache:"no-store", redirect:"error", signal:request.signal };
      if (method === "POST") {
        options.headers = { "content-type":"application/json" };
        options.body = await request.arrayBuffer();
      }
      return fetch(url, options);
    },
  });
})();

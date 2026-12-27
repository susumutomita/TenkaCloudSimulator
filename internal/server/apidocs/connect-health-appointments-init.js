"use strict";

(() => {
  const spec = "/_simulator/docs/connect-health-appointments.json";
  const domains = /^\/_simulator\/v1\/connect-health-appointments\/[a-z0-9-]{1,64}\/domains$/;
  const practice = /^\/_simulator\/v1\/connect-health-appointments\/[a-z0-9-]{1,64}\/domains\/dom-[a-z0-9]{17}\/practice$/;
  const action = /^\/_simulator\/v1\/connect-health-appointments\/[a-z0-9-]{1,64}\/domains\/dom-[a-z0-9]{17}\/practice\/(interactions|end)$/;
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
      const allowed = method === "GET" && (path === spec || domains.test(path) || practice.test(path))
        || method === "POST" && (practice.test(path) || action.test(path));
      if (url.origin !== location.origin || url.username || url.password || url.search || url.hash || !allowed) {
        throw new Error("Select a local appointment practice operation.");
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

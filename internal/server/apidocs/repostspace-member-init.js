"use strict";

(() => {
  const spec = "/_simulator/docs/repostspace-member.json";
  const spaces = /^\/_simulator\/v1\/repostspace\/[a-z0-9-]+\/spaces$/;
  const channel = /^\/_simulator\/v1\/repostspace\/[a-z0-9-]+\/spaces\/[\w-]+\/channels\/[\w-]+\/questions$/;
  const question = /^\/_simulator\/v1\/repostspace\/[a-z0-9-]+\/spaces\/[\w-]+\/channels\/[\w-]+\/questions\/[\w-]+$/;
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
      const allowed = method === "GET" && (path === spec || spaces.test(path) || channel.test(path))
        || method === "POST" && channel.test(path) || method === "DELETE" && question.test(path);
      if (url.origin !== location.origin || url.username || url.password || url.search || url.hash || !allowed) {
        throw new Error("Select a local re:Post Private member operation.");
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

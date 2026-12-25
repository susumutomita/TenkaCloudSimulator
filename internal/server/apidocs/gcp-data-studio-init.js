"use strict";

(async () => {
  const root = document.getElementById("reference");
  const base = "/_simulator/providers/gcp/datastudio/v1";
  const localJSON = async (path) => {
    const response = await fetch(path, {credentials: "same-origin", redirect: "error"});
    if (!response.ok) throw new Error("Data Studio reference unavailable.");
    return response.json();
  };
  try {
    const [caps, spec] = await Promise.all([
      localJSON("/_simulator/v1/capabilities"),
      localJSON("/_simulator/docs/gcp-data-studio/datastudio.v1.json")
    ]);
    if (caps.gcpDataStudio?.endpoint !== base) throw new Error("The configured local project owner is required.");
    spec.servers = [{url: location.origin + base}];
    const routes = {
      GET: /^\/assets(:search|\/[A-Za-z0-9_-]+\/permissions)$/,
      PATCH: /^\/assets\/[A-Za-z0-9_-]+\/permissions$/,
      DELETE: /^\/assets\/[A-Za-z0-9_-]+$/,
      POST: /^\/assets(:purge|\/[A-Za-z0-9_-]+(:undelete|\/permissions:(addMembers|revokeAllPermissions)))$/
    };
    Scalar.createApiReference("#reference", {
      content: JSON.stringify(spec),
      withDefaultFonts: false,
      theme: "default",
      persistAuth: false,
      customFetch: async (input, init = {}) => {
        const request = new Request(input, init);
        const url = new URL(request.url, location.origin);
        if (url.origin !== location.origin || url.username || url.password || url.hash || !url.pathname.startsWith(base) ||
            !routes[request.method]?.test(url.pathname.slice(base.length))) {
          throw new Error("Unsupported local Data Studio request.");
        }
        const options = {method: request.method, credentials: "same-origin", redirect: "error", signal: request.signal};
        if (request.method === "POST" || request.method === "PATCH") {
          options.headers = {"Content-Type": "application/json"};
          options.body = await request.text();
        }
        return fetch(url.href, options);
      }
    });
  } catch (error) {
    const message = document.createElement("p");
    message.setAttribute("role", "alert");
    message.textContent = error.message;
    root.replaceChildren(message);
  }
})();

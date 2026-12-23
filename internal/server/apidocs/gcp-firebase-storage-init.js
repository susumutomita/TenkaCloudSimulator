"use strict";

(async () => {
  const root = document.getElementById("reference");
  const base = "/_simulator/providers/gcp/firebasestorage/v1beta";
  const localJSON = async (path) => {
    const response = await fetch(path, {credentials: "same-origin", redirect: "error"});
    if (!response.ok) throw new Error("Cloud Storage for Firebase reference unavailable.");
    return response.json();
  };
  try {
    const [caps, spec] = await Promise.all([
      localJSON("/_simulator/v1/capabilities"),
      localJSON("/_simulator/docs/gcp-firebase-storage/firebasestorage.v1beta.json")
    ]);
    const project = caps.gcpFirebaseStorage?.project;
    if (caps.gcpFirebaseStorage?.endpoint !== base || !/^[a-z][a-z0-9-]{4,28}[a-z0-9]$/.test(project ?? "")) {
      throw new Error("A project registered with --enable-firebase-storage and its owner are required.");
    }
    spec.servers = [{url: location.origin + base}];
    for (const item of Object.values(spec.paths)) {
      const parameter = item.parameters.find(({name}) => name === "project");
      parameter.example = parameter.schema.default = project;
    }
    // The project may be given by its ID or its number.
    const buckets = new RegExp("^" + base + "/projects/(?:" + project + "|[0-9]+)/buckets(.*)$");
    Scalar.createApiReference("#reference", {
      content: JSON.stringify(spec),
      withDefaultFonts: false,
      theme: "default",
      persistAuth: false,
      customFetch: async (input, init = {}) => {
        const request = new Request(input, init);
        const url = new URL(request.url, location.origin);
        const rest = buckets.exec(url.pathname)?.[1] ?? "?";
        if (url.origin !== location.origin || url.username || url.password || url.hash ||
            !(request.method === "GET" ? /^(\/[a-z0-9._-]+)?$/ : /^\/[a-z0-9._-]+:(add|remove)Firebase$/).test(rest) ||
            !["GET", "POST"].includes(request.method)) {
          throw new Error("Unsupported local Cloud Storage for Firebase request.");
        }
        const options = {method: request.method, credentials: "same-origin", redirect: "error", signal: request.signal};
        if (request.method === "POST") {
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

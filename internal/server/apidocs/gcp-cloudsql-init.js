"use strict";

(async () => {
  const root = document.getElementById("reference");
  const server = "/_simulator/providers/gcp/sqladmin/v1";
  const localJSON = async (path) => {
    const response = await fetch(path, {credentials: "same-origin", redirect: "error"});
    if (!response.ok) throw new Error("Cloud SQL reference unavailable.");
    return response.json();
  };
  try {
    const [caps, spec] = await Promise.all([
      localJSON("/_simulator/v1/capabilities"),
      localJSON("/_simulator/docs/gcp-cloudsql/sqladmin.v1.json")
    ]);
    const scope = caps.gcpCloudSQL;
    if (scope?.endpoint !== server || !/^[a-z][a-z0-9-]{4,28}[a-z0-9]$/.test(scope.project ?? "")) {
      throw new Error("The configured local project owner is required.");
    }
    const {project} = spec.components.parameters;
    project.schema = {type: "string", enum: [scope.project], default: scope.project};
    spec.components.schemas.DatabaseInstance.properties.region.enum = scope.regions;
    const base = server + "/projects/" + scope.project + "/";
    Scalar.createApiReference("#reference", {
      content: JSON.stringify(spec),
      withDefaultFonts: false,
      theme: "default",
      persistAuth: false,
      customFetch: async (input, init = {}) => {
        const request = new Request(input, init);
        const url = new URL(request.url, window.location.origin);
        if (url.origin !== window.location.origin || url.username || url.password || url.hash || !(url.pathname === server + "/flags" || url.pathname.startsWith(base)) ||
            !["GET", "POST", "PATCH", "DELETE"].includes(request.method)) {
          throw new Error("Unsupported local Cloud SQL destination.");
        }
        const options = {method: request.method, credentials: "same-origin", redirect: "error", signal: request.signal};
        if (["POST", "PATCH"].includes(request.method)) {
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

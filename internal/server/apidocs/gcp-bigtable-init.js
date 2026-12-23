"use strict";

(async () => {
  const root = document.getElementById("reference");
  const server = "/_simulator/providers/gcp";
  const localJSON = async (path) => {
    const response = await fetch(path, {credentials: "same-origin", redirect: "error"});
    if (!response.ok) throw new Error("Bigtable reference unavailable.");
    return response.json();
  };
  try {
    const [caps, spec] = await Promise.all([
      localJSON("/_simulator/v1/capabilities"),
      localJSON("/_simulator/docs/gcp-bigtable/bigtable.v2.json")
    ]);
    const scope = caps.gcpBigtable;
    if (scope?.endpoint !== server + "/bigtableadmin/v2/" || scope.dataEndpoint !== server + "/bigtable/v2/" ||
        !/^[a-z][a-z0-9-]{4,28}[a-z0-9]$/.test(scope.project ?? "")) {
      throw new Error("The configured local project owner is required.");
    }
    const {project} = spec.components.parameters;
    project.schema = {type: "string", enum: [scope.project], default: scope.project};
    spec.components.schemas.Cluster.properties.location.enum = scope.zones.map(zone => `projects/${scope.project}/locations/${zone}`);
    const bases = [scope.endpoint, scope.endpoint + "operations/", scope.dataEndpoint].map(base => `${base}projects/${scope.project}/`);
    Scalar.createApiReference("#reference", {
      content: JSON.stringify(spec).replaceAll("projects/tenkacloud-local/", `projects/${scope.project}/`),
      withDefaultFonts: false,
      theme: "default",
      persistAuth: false,
      customFetch: async (input, init = {}) => {
        const request = new Request(input, init);
        const url = new URL(request.url, window.location.origin);
        if (url.origin !== window.location.origin || url.username || url.password || url.hash || !bases.some(base => url.pathname.startsWith(base)) ||
            !["GET", "POST", "PATCH", "DELETE"].includes(request.method)) {
          throw new Error("Unsupported local Bigtable destination.");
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

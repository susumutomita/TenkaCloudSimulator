"use strict";

(async () => {
  const root = document.getElementById("reference");
  const server = "/_simulator/providers/gcp";
  const localJSON = async (path) => {
    const response = await fetch(path, {credentials: "same-origin", redirect: "error"});
    if (!response.ok) throw new Error("Workflows reference unavailable.");
    return response.json();
  };
  try {
    const [caps, spec] = await Promise.all([
      localJSON("/_simulator/v1/capabilities"),
      localJSON("/_simulator/docs/gcp-workflows/workflows.v1.json")
    ]);
    const scope = caps.gcpWorkflows;
    if (scope?.endpoint !== server + "/workflows/v1" || scope.executionsEndpoint !== server + "/workflowexecutions/v1" || !/^[a-z][a-z0-9-]{4,28}[a-z0-9]$/.test(scope.project ?? "")) {
      throw new Error("The configured local project owner is required.");
    }
    const {project, location} = spec.components.parameters;
    project.schema = {type: "string", enum: [scope.project], default: scope.project};
    location.schema = {type: "string", enum: scope.locations, default: scope.locations[0]};
    const bases = [server + "/workflows/v1", server + "/workflowexecutions/v1"].map((path) => path + "/projects/" + scope.project + "/");
    Scalar.createApiReference("#reference", {
      content: JSON.stringify(spec),
      withDefaultFonts: false,
      theme: "default",
      persistAuth: false,
      customFetch: async (input, init = {}) => {
        const request = new Request(input, init);
        const url = new URL(request.url, window.location.origin);
        if (url.origin !== window.location.origin || url.username || url.password || url.hash || !bases.some((base) => url.pathname.startsWith(base)) ||
            !["GET", "POST", "PATCH", "DELETE"].includes(request.method)) {
          throw new Error("Unsupported local Workflows destination.");
        }
        const options = {method: request.method, credentials: "same-origin", redirect: "error", signal: request.signal};
        if (request.method !== "GET") {
          options.headers = {"Content-Type": "application/json"};
          options.body = await request.text() || undefined;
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

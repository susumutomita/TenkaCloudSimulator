"use strict";
(async () => {
  const root = document.getElementById("reference");
  const base = "/_simulator/providers/gcp/telcoautomation";
  async function localJSON(path) {
    const response = await fetch(path, {credentials: "same-origin", redirect: "error"});
    if (!response.ok) throw Error("The local reference is unavailable.");
    return response.json();
  }
  try {
    const [caps, spec] = await Promise.all([
      localJSON("/_simulator/v1/capabilities"),
      localJSON("/_simulator/docs/gcp-telco-automation/telcoautomation.v1.json"),
    ]);
    const scope = caps.gcpTelcoAutomation;
    if (scope?.endpoint !== base + "/v1" || scope.cluster !== "lab" || !scope.regions?.includes("us-central1")) {
      throw Error("Enable Telco Automation and sign in as the local project owner.");
    }
    const example = {project: scope.project, location: "us-central1", cluster: scope.cluster,
      blueprint: "training", blueprintId: "training", publicBlueprint: scope.source, updateMask: "files"};
    for (const parameter of Object.values(spec.components.parameters)) {
      if (Object.hasOwn(example, parameter.name)) {
        parameter.example = parameter.schema.default = example[parameter.name];
      }
    }
    spec.servers = [{url: location.origin + base}];
    Scalar.createApiReference("#reference", {
      content: JSON.stringify(spec), withDefaultFonts: false, theme: "default", persistAuth: false,
      customFetch: async (input, init = {}) => {
        const request = new Request(input, init);
        const url = new URL(request.url);
        const prefix = base + "/v1/projects/" + scope.project + "/locations/";
        const [region, ...resource] = url.pathname.slice(prefix.length).split("/");
        const path = resource.join("/");
        const allowed = {
          GET: /^(?:publicBlueprints(?:\/local-example)?|orchestrationClusters\/lab\/blueprints(?:\/[a-z][a-z0-9-]*(?::listRevisions|(?:@|%40)[1-9][0-9]*)?)?)$/,
          POST: /^orchestrationClusters\/lab\/blueprints(?:\/[a-z][a-z0-9-]*:(?:propose|approve|reject))?$/,
          PATCH: /^orchestrationClusters\/lab\/blueprints\/[a-z][a-z0-9-]*$/,
          DELETE: /^orchestrationClusters\/lab\/blueprints\/[a-z][a-z0-9-]*$/,
        };
        if (url.origin !== location.origin || url.username || url.password || url.hash ||
            !url.pathname.startsWith(prefix) || !scope.regions.includes(region) || !allowed[request.method]?.test(path)) {
          throw Error("Unsupported local blueprint request.");
        }
        const options = {method: request.method, signal: request.signal, credentials: "same-origin", redirect: "error"};
        if (["POST", "PATCH"].includes(request.method)) {
          options.headers = {"Content-Type": "application/json"};
          options.body = await request.text();
        }
        return fetch(url.href, options);
      },
    });
  } catch (error) {
    const alert = document.createElement("p");
    alert.setAttribute("role", "alert");
    alert.textContent = error.message;
    root.replaceChildren(alert);
  }
})();

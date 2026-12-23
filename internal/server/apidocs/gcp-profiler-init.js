"use strict";

(async () => {
  const root = document.getElementById("reference");
  const server = "/_simulator/providers/gcp/cloudprofiler/v2";
  const collection = "/projects/{projectId}/profiles";
  const localJSON = async (path) => {
    const response = await fetch(path, {credentials: "same-origin", redirect: "error"});
    if (!response.ok) throw new Error("Cloud Profiler reference unavailable.");
    return response.json();
  };
  try {
    const [caps, spec] = await Promise.all([
      localJSON("/_simulator/v1/capabilities"),
      localJSON("/_simulator/docs/gcp-profiler/cloudprofiler.v2.json")
    ]);
    const project = caps.gcpProfiler?.project;
    if (caps.gcpProfiler?.endpoint !== server || !/^[a-z][a-z0-9-]{4,28}[a-z0-9]$/.test(project ?? "")) {
      throw new Error("The configured local project owner is required.");
    }
    for (const methods of Object.values(spec.paths)) {
      for (const operation of Object.values(methods)) {
        const parameter = operation.parameters.find((item) => item.name === "projectId");
        parameter.example = project;
        parameter.schema.default = project;
      }
    }
    // A complete profile with one CPU sample of a function named main.
    const profileBytes = "H4sIAAAAAAAC/+Ni4WAUYBJi42JkFGJkV2LjYFRi4mDUAokyGzEYMScXlBpx5yXm5RenJufnpRQbseQmZuYBAMzzYSI2AAAA";
    const deployment = {projectId: project, target: "sample-service", labels: {language: "go"}};
    const example = (path, method, value) => {
      spec.paths[path][method].requestBody.content["application/json"].example = value;
    };
    example(collection, "post", {deployment, profileType: ["CPU", "HEAP"]});
    example(collection + ":createOffline", "post", {profileType: "CPU", deployment, duration: "10s", profileBytes});
    example(collection + "/{profileId}", "patch", {profileBytes});
    const base = server + "/projects/" + project + "/profiles";
    Scalar.createApiReference("#reference", {
      content: JSON.stringify(spec),
      withDefaultFonts: false,
      theme: "default",
      persistAuth: false,
      customFetch: async (input, init = {}) => {
        const request = new Request(input, init);
        const url = new URL(request.url, location.origin);
        const member = url.pathname.startsWith(base + "/") && /^[A-Z0-9]+$/.test(url.pathname.slice(base.length + 1));
        if (url.origin !== location.origin || url.username || url.password || url.hash ||
            !((url.pathname === base && ["GET", "POST"].includes(request.method)) ||
              (url.pathname === base + ":createOffline" && request.method === "POST") ||
              (member && request.method === "PATCH"))) {
          throw new Error("Unsupported local Cloud Profiler destination.");
        }
        const options = {method: request.method, credentials: "same-origin", redirect: "error", signal: request.signal};
        if (request.method !== "GET") {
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

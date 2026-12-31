"use strict";
// One OpenAPI document per catalog service, generated from the embedded
// official botocore, Google discovery or Azure REST API specification subsets and local service operations. The page names its catalog directory from a fixed
// allowlist; requests stay on this simulator origin.
const catalogDirectory = ["gcp-catalog", "gcp-appengine", "azure-catalog", "azure-data", "vmware-cloud", "rosa", "sakura-network"].includes(
  document.getElementById("reference").dataset.catalog,
)
  ? document.getElementById("reference").dataset.catalog
  : "catalog";
fetch("/_simulator/docs/" + catalogDirectory + "/index.json", {
  credentials: "same-origin",
})
  .then((response) => {
    if (!response.ok) throw new Error("Catalog reference index unavailable.");
    return response.json();
  })
  .then((services) => {
    Scalar.createApiReference("#reference", {
      sources: services.map((service, index) => ({
        title: service.title,
        slug: service.model,
        url:
          "/_simulator/docs/" +
          catalogDirectory +
          "/" +
          service.model +
          ".json",
        default: index === 0,
      })),
      plugins: catalogDirectory === "catalog" ? [SimulatorAWSJSONRenderer] : [],
      withDefaultFonts: false,
      theme: "default",
      darkMode: false,
      hideDarkModeToggle: true,
      hideClientButton: true,
      showDeveloperTools: "never",
      telemetry: false,
      agent: { disabled: true },
      proxyUrl: "",
      persistAuth: false,
      customFetch: (input, init) => {
        const url = new URL(
          typeof input === "string"
            ? input
            : input instanceof URL
              ? input.href
              : input.url,
          location.href,
        );
        if (url.origin !== location.origin)
          return Promise.reject(
            new Error("Only this simulator origin is allowed."),
          );
        if (catalogDirectory === "sakura-network") {
          // Scalar uses this hook to load the OpenAPI document as well.
          if (url.pathname === "/_simulator/docs/sakura-network/network.json")
            return fetch(input, { ...init, redirect: "error" });
          // The public marker selects the Sakura protocol. Authorization still
          // requires the local session for the configured exercise owner.
          const path = /^\/_simulator\/providers\/sakura\/cloud\/zone\/[a-z0-9][a-z0-9-]{0,31}\/api\/cloud\/1\.1\/(switch|bridge|interface|packetfilter)(\/|$)/;
          if (!path.test(url.pathname))
            return Promise.reject(new Error("Only the local Sakura network API is available."));
          const headers = new Headers(init?.headers ?? input?.headers);
          headers.set("Authorization", "Basic " + btoa("TCSIMSAKURA:dummy-local-only"));
          return fetch(input, { ...init, headers, redirect: "error" });
        }
        return fetch(input, init);
      },
    });
  })
  .catch((error) => {
    const message = document.createElement("p");
    message.setAttribute("role", "alert");
    message.textContent = error.message;
    document.getElementById("reference").append(message);
  });

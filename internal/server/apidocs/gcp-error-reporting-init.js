"use strict";
(async () => {
  const root = document.getElementById("reference");
  const provider = "/_simulator/providers/gcp";
  const prefix = "/clouderrorreporting/v1beta1/projects/{project}";
  const groups = prefix + "/groups/{groupId}";
  const logs = "/logging/v2/entries:list";
  async function read(path) {
    const response = await fetch(path, {credentials:"same-origin", redirect:"error"});
    if (!response.ok) throw Error("Error Reporting reference unavailable.");
    return response.json();
  }
  try {
    const [caps, spec] = await Promise.all([
      read("/_simulator/v1/capabilities"), read("/_simulator/docs/gcp-error-reporting/clouderrorreporting.v1beta1.json")
    ]);
    const scope = caps.gcpErrorReporting;
    if (!scope || scope.endpoint !== provider + "/clouderrorreporting/v1beta1" || !/^[a-z][a-z0-9-]{4,28}[a-z0-9]$/.test(scope.project)) {
      throw Error("The configured project owner is required.");
    }
    const groupId = "AAAAAAAAAAAAAAAAAAAAAA";
    for (const path of Object.values(spec.paths)) for (const operation of Object.values(path)) {
      for (const param of operation.parameters || []) {
        if (param.name === "project") param.schema.default = scope.project;
        if (param.name === "groupId") param.schema.example = groupId;
      }
    }
    spec.paths[prefix + "/events:report"].post.requestBody.content["application/json"].example = {
      serviceContext:{service:"batch",version:"1"}, message:"Batch processing failed",
      context:{reportLocation:{functionName:"prepare",filePath:"worker.py",lineNumber:7}}
    };
    spec.paths[groups].put.requestBody.content["application/json"].example = {
      name:"projects/"+scope.project+"/groups/"+groupId,groupId,resolutionStatus:"ACKNOWLEDGED"
    };
    spec.paths[logs].post.requestBody.content["application/json"].example = {
      resourceNames:["projects/"+scope.project],filter:'logName="projects/'+scope.project+'/logs/clouderrorreporting.googleapis.com%2Freported_errors"'
    };
    const project = scope.endpoint + "/projects/" + scope.project;
    Scalar.createApiReference("#reference", {content:JSON.stringify(spec),withDefaultFonts:false,theme:"default",persistAuth:false,
      customFetch:async (input,init={}) => {
        const req=new Request(input,init), u=new URL(req.url);
        const known =
          (u.pathname===project+"/events:report" && req.method==="POST") ||
          (u.pathname===project+"/events" && ["GET","DELETE"].includes(req.method)) ||
          (u.pathname===project+"/groupStats" && req.method==="GET") ||
          (u.pathname.startsWith(project+"/groups/") && /^[A-Za-z0-9_-]{22}$/.test(u.pathname.slice((project+"/groups/").length)) && ["GET","PUT"].includes(req.method)) ||
          (u.pathname===provider+logs && req.method==="POST");
        if (u.origin!==location.origin || u.username || u.password || u.hash || !known) throw Error("Unsupported local destination.");
        const options={method:req.method,credentials:"same-origin",redirect:"error",signal:req.signal};
        if (req.method==="POST" || req.method==="PUT") {options.headers={"Content-Type":"application/json"};options.body=await req.text();}
        return fetch(u.href,options);
      }
    });
  } catch (error) {root.textContent = error.message;}
})();

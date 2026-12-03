"use strict";
(async () => {
  const root=document.getElementById("reference");
  const base="/_simulator/providers/gcp/licensemanager/v1";
  async function localJSON(path) {
    const response=await fetch(path,{credentials:"same-origin",redirect:"error"});
    if(!response.ok) throw Error("The local reference is unavailable.");
    return response.json();
  }
  try {
    const [caps,spec]=await Promise.all([localJSON("/_simulator/v1/capabilities"),localJSON("/_simulator/docs/gcp-license-manager/licensemanager.v1.json")]);
    const scope=caps.gcpLicenseManager;
    if(scope?.endpoint!==base || !/^[a-z][a-z0-9-]+$/.test(scope.project)||!Array.isArray(scope.regions)||!scope.products?.length)throw Error("An enrolled local project and its owner are required.");
    const region=scope.regions.includes("us-central1")?"us-central1":scope.regions[0];
    const sample={project:scope.project,location:region,configuration:"training-office",configurationId:"training-office"};
    for(const methods of Object.values(spec.paths)) for(const op of Object.values(methods)) {
      for(const arg of op.parameters||[]) if(Object.hasOwn(sample,arg.name)){arg.example=sample[arg.name];arg.schema.default=sample[arg.name];}
    }
    spec.paths["/projects/{project}/locations/{location}/configurations"].post.requestBody.content["application/json"].example={
      displayName:"Training configuration",product:"projects/"+scope.project+"/locations/"+region+"/products/"+scope.products[0],
      licenseType:"LICENSE_TYPE_PER_MONTH_PER_USER",currentBillingInfo:{userCountBilling:{userCount:1}},nextBillingInfo:{userCountBilling:{userCount:1}}
    };
    spec.servers=[{url:location.origin+base}];
    Scalar.createApiReference("#reference",{content:JSON.stringify(spec),withDefaultFonts:false,theme:"default",persistAuth:false,
      customFetch:async(input,init={})=>{
        const request=new Request(input,init);
        const url=new URL(request.url,location.origin);
        const path=url.pathname.slice(base.length+1).split("/");
        const collection=path.length===5;
        const item=path.length===6&&/^[a-z][a-z0-9-]*$/.test(path[5]);
        const configuration=path[4]==="configurations";
        const operation=path[4]==="operations";
        const valid=(request.method==="GET"&&(configuration||operation)&&(collection||item))||
          (configuration&&request.method==="POST"&&collection)||(configuration&&request.method==="PATCH"&&item)||
          ((configuration||operation)&&request.method==="DELETE"&&item);
        if(url.origin!==location.origin||url.username||url.password||url.hash||!url.pathname.startsWith(base+"/projects/")||
          path[1]!==scope.project||path[2]!=="locations"||!scope.regions.includes(path[3])||!valid)throw Error("Unsupported local License Manager request.");
        const options={method:request.method,credentials:"same-origin",redirect:"error",signal:request.signal};
        if(["POST","PATCH"].includes(request.method)){options.headers={"Content-Type":"application/json"};options.body=await request.text();}
        return fetch(url.href,options);
      }});
  } catch(error) {const alert=document.createElement("p");alert.setAttribute("role","alert");alert.textContent=error.message;root.replaceChildren(alert);}
})();

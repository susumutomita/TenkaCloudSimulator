// The job definition pages of AWS Batch.
export const namePattern=/^[A-Za-z0-9_-]{1,128}$/;
const imagePattern=/^[a-z0-9]+([._-][a-z0-9]+)*(\/[a-z0-9]+([._-][a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?$/;
export const quantity=(value,min)=>/^[1-9][0-9]{0,9}$/.test(value)&&Number(value)>=min&&Number(value)<=2147483647;

export function isBatchJobDefinition(service,resource){
 return service?.model==='batch'&&service?.signingName==='batch'&&service?.protocol==='rest-json'&&resource?.kind==='jobDefinition';
}

export function batchDefinitionOperations(service,resource){
 if(!isBatchJobDefinition(service,resource))return {};
 const {create,describe,update}=resource.operations||{};
 const matches=(op,name,uri)=>op?.name===name&&op.method==='POST'&&op.uri===uri;
 const member=(op,name,type)=>op.members?.some(m=>m.name===name&&m.type===type&&(!m.locationName||m.locationName===name)&&!m.location);
 return {
  create:matches(create,'RegisterJobDefinition','/v1/registerjobdefinition')&&
   member(create,'jobDefinitionName','string')&&member(create,'type','string')&&member(create,'platformCapabilities','list')&&
   member(create,'containerProperties','structure')?create:null,
  describe:matches(describe,'DescribeJobDefinitions','/v1/describejobdefinitions')&&describe.names==='jobDefinitions'&&
   describe.items==='jobDefinitions'&&member(describe,describe.names,'list')?describe:null,
  deregister:matches(update,'DeregisterJobDefinition','/v1/deregisterjobdefinition')&&update.lookup==='jobDefinition'&&
   member(update,update.lookup,'string')?update:null,
 };
}

// The family is never a console action target. Require a matching exact
// revision ARN from the current service/region and the row's saved identity.
export function batchDefinitionARN(service,resource,row,region){
 if(!isBatchJobDefinition(service,resource)||resource.arnWire!=='jobDefinitionArn'||
  typeof region!=='string'||!/^[a-z0-9-]{1,32}$/.test(region)||
  typeof service.account!=='string'||!/^\d{12}$/.test(service.account)||!row||
  typeof row.jobDefinitionName!=='string'||!namePattern.test(row.jobDefinitionName)||
  !Number.isSafeInteger(row.revision)||row.revision<1||row.revision>2147483647)return '';
 const expected='arn:aws:batch:'+region+':'+service.account+':job-definition/'+row.jobDefinitionName+':'+row.revision;
 return row.jobDefinitionArn===expected?expected:'';
}

// The sizes of Fargate resources in the ResourceRequirement reference.
const range=(from,to,step)=>Array.from({length:(to-from)/step+1},(_,i)=>String(from+i*step));
export const fargateSizes={'0.25':['512','1024','2048'],'0.5':range(1024,4096,1024),'1':range(2048,8192,1024),'2':range(4096,16384,1024),
 '4':range(8192,30720,1024),'8':range(16384,61440,4096),'16':range(32768,122880,8192),'32':['61440','122880','249856']};
// The image whose Python is the interpreter of the simulator.
export const runnableImage='python:3.12';
export const newDefinition={platform:'FARGATE',jobDefinitionName:'',program:'print("Hello from AWS Batch")\n',executionRoleArn:'',
 fargateVcpus:'0.25',fargateMemory:'512',image:'',vcpus:'',memoryMiB:''};
const rolePattern=/^arn:aws:iam::\d{12}:role\/[\w+=,.@/-]{1,512}$/;

// A FARGATE definition runs its program; an EC2 definition is only stored.
export function batchDefinitionInput(values){
 const text=key=>typeof values[key]==='string'?values[key].trim():'';
 const jobDefinitionName=text('jobDefinitionName'),fargate=values.platform!=='EC2',invalid=[];
 const check=(key,valid)=>{if(!valid)invalid.push(key)};
 check('jobDefinitionName',namePattern.test(jobDefinitionName));
 let container;
 if(fargate){
  check('program',text('program')!=='');
  check('executionRoleArn',rolePattern.test(text('executionRoleArn')));
  check('fargateMemory',!!fargateSizes[values.fargateVcpus]?.includes(values.fargateMemory));
  container={image:runnableImage,command:['python3','-c',values.program],executionRoleArn:text('executionRoleArn')};
 }else{
  check('image',text('image').length<=255&&imagePattern.test(text('image')));
  check('vcpus',quantity(text('vcpus'),1));
  check('memoryMiB',quantity(text('memoryMiB'),4));
  container={image:text('image')};
 }
 const [vcpus,memory]=fargate?[values.fargateVcpus,values.fargateMemory]:[text('vcpus'),text('memoryMiB')];
 return invalid.length?{invalid,input:null}:{invalid,input:{jobDefinitionName,type:'container',platformCapabilities:[fargate?'FARGATE':'EC2'],
  containerProperties:{...container,resourceRequirements:[{type:'VCPU',value:vcpus},{type:'MEMORY',value:memory}]}}};
}

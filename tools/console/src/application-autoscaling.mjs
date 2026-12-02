import {capacityBounds, dimensions} from './autoscaling-plans.mjs';

export const operations = [
  'RegisterScalableTarget', 'DescribeScalableTargets', 'DeregisterScalableTarget',
  'PutScalingPolicy', 'DescribeScalingPolicies', 'DeleteScalingPolicy',
  'PutScheduledAction', 'DescribeScheduledActions', 'DeleteScheduledAction', 'DescribeScalingActivities',
];

export function scalingTarget(table, direction) {
  if (!/^[A-Za-z0-9_.-]{3,255}$/.test(table) || !Object.hasOwn(dimensions, direction)) {
    throw Error('Choose a DynamoDB table and capacity dimension.');
  }
  return {ServiceNamespace:'dynamodb', ResourceId:'table/'+table, ScalableDimension:dimensions[direction]};
}

const invalid = () => { throw Error('Unexpected native Application Auto Scaling response.'); };
const nonempty = text => typeof text === 'string' && !!text.trim();
function bounds(minimum, maximum) {
  const range = capacityBounds(minimum, maximum);
  if (!range) throw Error('Enter a minimum and maximum from 1 to 40000.');
  return range;
}
function whole(value) {
  if (!/^\d+$/.test(value) || !Number.isSafeInteger(Number(value))) throw Error('Enter whole seconds for each cooldown.');
  return Number(value);
}

export function targetSettings(form) { return bounds(form.minimum,form.maximum); }

export function trackingPolicy(table, form) {
  const target = Number(form.target);
  if (![form.name,form.namespace,form.metric].every(nonempty) || !Number.isFinite(target) || target <= 0) {
    throw Error('Enter a policy name, metric namespace and name, and a positive target.');
  }
  return {PolicyName:form.name,PolicyType:'TargetTrackingScaling',TargetTrackingScalingPolicyConfiguration:{
    TargetValue:target,ScaleInCooldown:whole(form.scaleIn),ScaleOutCooldown:whole(form.scaleOut),DisableScaleIn:form.disableIn,
    CustomizedMetricSpecification:{Namespace:form.namespace,MetricName:form.metric,Dimensions:[{Name:'TableName',Value:table}],Statistic:'Average',Unit:'Percent'},
  }};
}

export function scheduledAction(form) {
  if (!nonempty(form.name) || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}$/.test(form.time)) throw Error('Enter an action name and UTC date and time.');
  const parsed = new Date(form.time+'Z');
  if (!Number.isFinite(parsed.getTime()) || parsed.toISOString().slice(0,19)!==form.time) throw Error('Enter a valid UTC date and time.');
  return {ScheduledActionName:form.name,Schedule:'at('+form.time+')',ScalableTargetAction:bounds(form.minimum,form.maximum)};
}

export function applicationScalingClient(request, region) {
  async function send(service, prefix, op, body, signal) {
    signal.throwIfAborted();
    const response = await request('/', {method:'POST', signal, headers:{
      'Content-Type':'application/x-amz-json-'+(service==='dynamodb'?'1.0':'1.1'),
      'X-Simulator-Service':service, 'X-Simulator-Region':region, 'X-Amz-Target':prefix+'.'+op,
    },body:JSON.stringify(body)});
    const result = await response.json();
    signal.throwIfAborted();
    if (!response.ok) throw Error(result.message || result.Message || result.__type || 'HTTP '+response.status);
    if (!result || typeof result!=='object' || Array.isArray(result)) invalid();
    return result;
  }
  const call=(op,args,signal)=>send('application-autoscaling','AnyScaleFrontendService',op,args,signal);
  async function list(operation, field, args, signal) {
    const seen = new Set(), rows = [];
    let token;
    do {
      const page = await call(operation,{...args,...(token && {NextToken:token})},signal);
      if (!Array.isArray(page[field])) invalid();
      rows.push(...page[field]);
      token = page.NextToken;
      if (token!=null && (!nonempty(token) || seen.has(token))) invalid();
      seen.add(token);
    } while (token);
    return rows;
  }
  async function capacity(table,signal) {
    const {Table:row} = await send('dynamodb','DynamoDB_20120810','DescribeTable',{TableName:table},signal);
    if (row?.TableName!==table || !nonempty(row.TableId) || !Number.isSafeInteger(row.ProvisionedThroughput?.ReadCapacityUnits) ||
        !Number.isSafeInteger(row.ProvisionedThroughput?.WriteCapacityUnits)) invalid();
    return row;
  }
  async function read(table,direction,signal) {
    const scope=scalingTarget(table,direction);
    const rows=await list('DescribeScalableTargets','ScalableTargets',{
      ServiceNamespace:'dynamodb',ResourceIds:[scope.ResourceId],ScalableDimension:scope.ScalableDimension},signal);
    if (rows.length>1) invalid();
    const target=rows[0];
    const entries=async (op,field)=> {
      if (!target) return [];
      const values=await list(op,field,scope,signal);
      if (values.some(v=>v?.ResourceId!==scope.ResourceId || v?.ScalableDimension!==scope.ScalableDimension || v?.ServiceNamespace!==scope.ServiceNamespace)) invalid();
      return values;
    };
    if (target && (target.ResourceId!==scope.ResourceId || target.ScalableDimension!==scope.ScalableDimension ||
        target.ServiceNamespace!=='dynamodb' || !Number.isInteger(target.MinCapacity) || !Number.isInteger(target.MaxCapacity))) invalid();
    const [policies,actions,activities]=await Promise.all([
      entries('DescribeScalingPolicies','ScalingPolicies'),entries('DescribeScheduledActions','ScheduledActions'),entries('DescribeScalingActivities','ScalingActivities')]);
    if (policies.some(row=>!nonempty(row.PolicyName) || !nonempty(row.TargetTrackingScalingPolicyConfiguration?.CustomizedMetricSpecification?.MetricName) ||
        !nonempty(row.TargetTrackingScalingPolicyConfiguration.CustomizedMetricSpecification.Namespace) || !Number.isFinite(row.TargetTrackingScalingPolicyConfiguration.TargetValue)) ||
        actions.some(row=>!nonempty(row.ScheduledActionName) || !nonempty(row.Schedule) || !row.ScalableTargetAction) ||
        activities.some(row=>!nonempty(row.ActivityId) || !nonempty(row.StatusCode))) invalid();
    const row=await capacity(table,signal);
    return {table,direction,scope,target,policies,actions,activities,capacity:row.ProvisionedThroughput,tableId:row.TableId};
  }
  async function change(view,op,args,signal) {
    if (!operations.includes(op) || op.startsWith('Describe')) throw Error('Unknown scaling change.');
    if ((await capacity(view.table,signal)).TableId!==view.tableId) throw Error('The DynamoDB table changed. Reload the target.');
    return call(op,{...args,...view.scope},signal);
  }
  return {read,change};
}

export function matchesChange(view, op, input) {
  switch (op) {
    case 'RegisterScalableTarget':
      return view.target?.MinCapacity === input.MinCapacity && view.target?.MaxCapacity === input.MaxCapacity;
    case 'DeregisterScalableTarget':
      return !view.target;
    case 'PutScalingPolicy': {
      const saved = view.policies.find(row => row.PolicyName === input.PolicyName)?.TargetTrackingScalingPolicyConfiguration;
      const expected = input.TargetTrackingScalingPolicyConfiguration;
      return saved?.TargetValue === expected.TargetValue && saved.ScaleInCooldown === expected.ScaleInCooldown &&
        saved.ScaleOutCooldown === expected.ScaleOutCooldown && !!saved.DisableScaleIn === expected.DisableScaleIn &&
        saved.CustomizedMetricSpecification?.Namespace === expected.CustomizedMetricSpecification.Namespace &&
        saved.CustomizedMetricSpecification?.MetricName === expected.CustomizedMetricSpecification.MetricName;
    }
    case 'DeleteScalingPolicy':
      return !view.policies.some(row => row.PolicyName === input.PolicyName);
    case 'PutScheduledAction': {
      const saved = view.actions.find(row => row.ScheduledActionName === input.ScheduledActionName);
      return saved?.Schedule === input.Schedule && saved.ScalableTargetAction?.MinCapacity === input.ScalableTargetAction.MinCapacity &&
        saved.ScalableTargetAction?.MaxCapacity === input.ScalableTargetAction.MaxCapacity;
    }
    case 'DeleteScheduledAction':
      return !view.actions.some(row => row.ScheduledActionName === input.ScheduledActionName);
    default:
      return false;
  }
}

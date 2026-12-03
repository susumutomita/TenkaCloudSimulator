import test from 'node:test';
import assert from 'node:assert/strict';
import {errorReportingClient, errorReportingScope} from '../src/gcp-error-reporting.mjs';
import {serviceAvailable, traceCapabilitiesForPrincipal} from '../src/console-navigation.mjs';

const scope = {project:'local-team',console:true,location:'global',
  endpoint:'/_simulator/providers/gcp/clouderrorreporting/v1beta1',
  reference:'/_simulator/docs/gcp-error-reporting.html', methods:['events.list','groupStats.list','groups.get','groups.update']};

test('Error Reporting discovery belongs to the current project owner', () => {
  const session = {providers:['gcp'],gcpErrorReporting:scope};
  assert.equal(errorReportingScope(scope), scope);
  assert.equal(serviceAvailable('gcp-error-reporting',session),true);
  for (const bad of [{...scope,console:false},{...scope,project:'other/path'},{...scope,endpoint:'https://example.invalid'}]) {
    assert.equal(errorReportingScope(bad),null);
  }
  const stale=traceCapabilitiesForPrincipal(session,2,'peer',{epoch:1,principal:'owner',errorReporting:scope});
  assert.equal(serviceAvailable('gcp-error-reporting',stale),false);
});
test('Native event list and group edit keep exact owner paths and status', async () => {
  const id='AAAAAAAAAAAAAAAAAAAAAA', name='projects/local-team/groups/'+id;
  const captured=[];
  const client=errorReportingClient(async(path, options) => {
    captured.push([path,options]);
    return {ok:true,json:async()=>options.method==='PUT'?{name,groupId:id,resolutionStatus:'RESOLVED'}:{errorEvents:[]}};
  },scope);
  const signal=new AbortController().signal;
  assert.deepEqual(await client.events(id,'PERIOD_1_DAY','',signal),{items:[],next:''});
  await client.update({groupId:id,name,trackingIssues:[]},'RESOLVED',signal);
  assert.equal(captured[1][0],scope.endpoint+'/projects/local-team/groups/'+id);
  assert.equal(JSON.parse(captured[1][1].body).resolutionStatus,'RESOLVED');
  assert.throws(()=>client.update({groupId:id,name:'projects/peer/groups/'+id},'OPEN',signal));
  assert.throws(()=>client.get('other/group',signal));
});

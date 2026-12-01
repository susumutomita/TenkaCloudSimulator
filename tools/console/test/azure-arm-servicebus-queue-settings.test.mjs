import assert from 'node:assert/strict';
import {test} from 'node:test';
import {
  SERVICE_BUS_QUEUE, serviceBusQueueInScope, serviceBusQueueMatches, savedServiceBusQueueDelivery,
} from '../src/azure-arm-servicebus-queue-settings.mjs';

const sub='00000000-0000-4000-8000-000000000001';
const queue=(group,namespace,name='Work-Queue')=>({type:SERVICE_BUS_QUEUE,name,
  id:'/subscriptions/'+sub+'/resourceGroups/'+group+'/providers/Microsoft.ServiceBus/namespaces/'+namespace+'/queues/'+name});
const selected=queue('Delivery-Test','Namespace-One');
const document=properties=>({...selected,properties});

test('the nested Service Bus queue matches the exact subscription, group, namespace and queue',()=>{
  const sameNameOther=queue('Delivery-Test','Namespace-Two');
  assert.equal(serviceBusQueueInScope(selected,sub,'Delivery-Test','Namespace-One'),true);
  assert.equal(serviceBusQueueMatches(selected,selected,sub,'Delivery-Test','Namespace-One'),true);
  assert.equal(serviceBusQueueMatches(sameNameOther,selected,sub,'Delivery-Test','Namespace-One'),false);
  assert.equal(serviceBusQueueInScope(sameNameOther,sub,'Delivery-Test','Namespace-One'),false);
  assert.equal(serviceBusQueueInScope(selected,sub,'Other-Group','Namespace-One'),false);
  assert.equal(serviceBusQueueInScope(selected,'other-subscription','Delivery-Test','Namespace-One'),false);
  assert.equal(serviceBusQueueInScope(selected,sub,'Delivery-Test',''),false);
  assert.equal(serviceBusQueueInScope(selected,sub,'','Namespace-One'),false);
  assert.equal(serviceBusQueueMatches({...selected,name:'Other-Queue'},selected,sub,'Delivery-Test','Namespace-One'),false);
  assert.equal(serviceBusQueueMatches({...selected,type:'Microsoft.ServiceBus/namespaces/topics'},selected,sub,'Delivery-Test','Namespace-One'),false);
  assert.equal(serviceBusQueueInScope({...selected,id:selected.id+'/extra'},sub,'Delivery-Test','Namespace-One'),false);
});

test('saved settings preserve explicit false, empty, durations and exact forwarding declarations',()=>{
  const saved={maxDeliveryCount:47,lockDuration:'PT45S',defaultMessageTimeToLive:'P3D',requiresSession:true,
    deadLetteringOnMessageExpiration:false,forwardTo:'fOrWaRd-QuEuE',forwardDeadLetteredMessagesTo:''};
  assert.deepEqual(savedServiceBusQueueDelivery(document({...saved,status:'Active',messageCount:0,sizeInBytes:0})),saved);
  assert.deepEqual(savedServiceBusQueueDelivery(document({requiresSession:false})),{requiresSession:false});
});

test('an actual omitted field is not silently assigned an Azure default',()=>{
  const empty=savedServiceBusQueueDelivery(document({status:'Active',messageCount:0,sizeInBytes:0}));
  assert.deepEqual(empty,{});
  assert.equal(Object.hasOwn(empty,'maxDeliveryCount'),false);
  assert.equal(Object.hasOwn(empty,'requiresSession'),false);
  assert.equal(Object.hasOwn(empty,'forwardTo'),false);
});

test('malformed native shapes never look like an empty or partially valid declaration',()=>{
  for(const p of [undefined,null,[],false,1,
    {maxDeliveryCount:'10'},{maxDeliveryCount:0},{maxDeliveryCount:2001},{maxDeliveryCount:1.5},
    {lockDuration:{}},{defaultMessageTimeToLive:null},{requiresSession:'true'},
    {deadLetteringOnMessageExpiration:0},{forwardTo:['queue']},{forwardDeadLetteredMessagesTo:null},
  ]) assert.equal(savedServiceBusQueueDelivery(document(p)),null);
});

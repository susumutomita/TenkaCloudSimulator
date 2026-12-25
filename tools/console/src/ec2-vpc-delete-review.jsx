import React from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {vpcDeleteOrder,vpcDeletionFailure,vpcDeletionOrphanedGateway} from './ec2-vpc-delete.mjs';

const kinds={
  route:['Routes','ルート'],association:['Subnet associations','サブネットの関連付け'],'route-table':['Route tables','ルートテーブル'],
  'internet-gateway':['Internet gateways (detached, then deleted)','インターネットゲートウェイ（切断してから削除）'],
  'security-group':['Security groups','セキュリティグループ'],'network-acl':['Network ACLs','ネットワーク ACL'],subnet:['Subnets','サブネット'],
};
const unreadableKinds={subnets:['subnets','サブネット'],'route-tables':['route tables','ルートテーブル'],
  'internet-gateways':['internet gateways','インターネットゲートウェイ'],'security-groups':['security groups','セキュリティグループ'],
  'network-acls':['network ACLs','ネットワーク ACL'],'load-balancers':['load balancers','ロードバランサー'],
  'vpn-gateways':['virtual private gateways','仮想プライベートゲートウェイ'],
  'transit-gateway-attachments':['transit gateway attachments','トランジットゲートウェイのアタッチメント'],
  'vpc-endpoints':['VPC endpoints','VPC エンドポイント'],'nat-gateways':['NAT gateways','NAT ゲートウェイ'],
  'network-interfaces':['network interfaces','ネットワークインターフェイス'],
  'egress-only-internet-gateways':['egress-only internet gateways','Egress-Only インターネットゲートウェイ']};
const usesSubnet=[' uses a subnet of this VPC. Delete it first.',' がこの VPC のサブネットを使っています。先に削除してください。'];
// One entry for each kind of vpcAttachmentReads, and the route table association
// of an internet gateway: what stands before and after the ID.
const attachedKinds={
  'gateway-association':[['Route table association ','ルートテーブルの関連付け '],
    [' routes the traffic of the internet gateway. Disassociate it first.',' がインターネットゲートウェイのトラフィックをルーティングしています。先に関連付けを解除してください。']],
  'vpn-gateway':[['Virtual private gateway ','仮想プライベートゲートウェイ '],
    [' is attached to this VPC. Detach it first.',' がこの VPC にアタッチされています。先にデタッチしてください。']],
  'transit-gateway-attachment':[['Transit gateway attachment ','トランジットゲートウェイのアタッチメント '],
    [' connects this VPC to a transit gateway. Delete it first.',' がこの VPC をトランジットゲートウェイに接続しています。先に削除してください。']],
  'vpc-endpoint':[['VPC endpoint ','VPC エンドポイント '],usesSubnet],
  'nat-gateway':[['NAT gateway ','NAT ゲートウェイ '],usesSubnet],
  'network-interface':[['Network interface ','ネットワークインターフェイス '],usesSubnet],
  'egress-only-internet-gateway':[['Egress-only internet gateway ','Egress-Only インターネットゲートウェイ '],
    [' is attached to this VPC. Delete it first.',' がこの VPC にアタッチされています。先に削除してください。']],
};
const code=value=><span className="resource-identifier">{value}</span>;

function describe(item,t) {
  const named=item.name?' ('+item.name+')':'';
  switch (item.kind) {
  case 'route': return <>{code(item.cidr)}{' → '}{code(item.gateway||'—')}{t(' in ',' / ')}{code(item.table)}</>;
  case 'association': return <>{code(item.id)}{' ('}{code(item.subnet)}{' → '}{code(item.table)}{')'}</>;
  case 'subnet': return <>{code(item.id)}{' ('+item.cidr+(item.az?', '+item.az:'')+')'}</>;
  case 'vpc': return <>{'VPC '}{code(item.id)}</>;
  default: return <>{code(item.id)}{named}</>;
  }
}

function label(item,t) {
  if (item.kind==='vpc') return describe(item,t);
  const [en,ja]=kinds[item.kind]??['Resource','リソース'];
  return <>{t(en,ja)}{': '}{describe(item,t)}</>;
}

function Group({items,t}) {
  const groups=vpcDeleteOrder.map(kind=>[kind,items.filter(item=>item.kind===kind)]).filter(([,rows])=>rows.length);
  return <SpaceBetween size="xs">{groups.map(([kind,rows])=>{
    const [en,ja]=kinds[kind];
    return <div key={kind}><Box variant="h4">{t(en,ja)+' ('+rows.length+')'}</Box>
      <ul className="vpc-delete-list">{rows.map(item=><li key={item.kind+':'+item.id}>{describe(item,t)}</li>)}</ul></div>;
  })}</SpaceBetween>;
}

function blockerText(item,t) {
  if (attachedKinds[item.kind]) {
    const [before,after]=attachedKinds[item.kind];
    return <>{t(...before)}{code(item.id)}{t(...after)}</>;
  }
  if (item.kind==='load-balancer') {
    return <>{t('Load balancer ','ロードバランサー ')}{code(item.id)}{t(' uses a subnet or security group of this VPC. Delete it in Elastic Load Balancing first.',
      ' がこの VPC のサブネットまたはセキュリティグループを使っています。先に Elastic Load Balancing で削除してください。')}</>;
  }
  return <>{t('Internet gateway ','インターネットゲートウェイ ')}{code(item.id)}{t(' is managed by CloudFormation. Delete it through its stack first.',
    ' は CloudFormation で管理されています。先にスタックから削除してください。')}</>;
}

const stopReasons={
  changed:['The VPC changed after you reviewed it. Nothing more was deleted. Review the updated list and confirm again.',
    '確認した後に VPC の構成が変わったため、これ以上は削除していません。更新された一覧を確認して、もう一度確定してください。'],
  denied:['You are not allowed to delete one of these resources.','これらのリソースのいずれかを削除する権限がありません。'],
  dependency:['A resource still has a dependency and was not deleted.','依存関係が残っているリソースがあり、削除できませんでした。'],
  unconfirmed:['The result of the last step could not be confirmed. Its current state is shown in the list read again below.',
    '最後の手順の結果を確認できませんでした。現在の状態は、下に読み直した一覧で確認してください。'],
};

export default function VpcDeleteReview({access,review,progress,stopped,busy,onRetry}) {
  const {t}=useLocale();
  if (!access.cascade) {
    return <Alert type="info">{t('This console cannot list every component of this VPC, so it deletes only the VPC. If any subnet, route table, gateway, security group or network ACL remains, the VPC is not deleted.',
      'このコンソールでは VPC の構成要素をすべて一覧できないため、VPC だけを削除します。サブネット、ルートテーブル、ゲートウェイ、セキュリティグループ、ネットワーク ACL が残っている場合、VPC は削除されません。')}</Alert>;
  }
  const plan=review?.status==='ready'?review.plan:null;
  const orphan=vpcDeletionOrphanedGateway(stopped,plan);
  return <SpaceBetween size="m">
    {stopped&&<Alert type="error" header={t('VPC deletion stopped','VPC の削除を中断しました')}>
      <SpaceBetween size="xs">
        <Box>{t(...stopReasons[vpcDeletionFailure(stopped)])}</Box>
        {stopped.failed&&<Box>{t('Stopped at: ','中断した手順: ')}{label(stopped.failed,t)}</Box>}
        {orphan&&<Box>{t('Internet gateway ','インターネットゲートウェイ ')}{code(orphan.id)}
          {t(' is no longer attached to this VPC, and its deletion was not confirmed. It is not in the list below. Check it on the Internet gateways page.',
            ' はこの VPC に接続されていませんが、削除は確認できていません。下の一覧には表示されません。インターネットゲートウェイのページで確認してください。')}</Box>}
        <Box>{t('Deleted before stopping: ','中断前に削除したもの: ')+stopped.deleted.length}</Box>
        {stopped.deleted.length>0&&<ul className="vpc-delete-list">{stopped.deleted.map(item=><li key={item.kind+':'+item.id}>{label(item,t)}</li>)}</ul>}
      </SpaceBetween>
    </Alert>}
    {progress&&<StatusIndicator type="in-progress">{t('Deleting ','削除中: ')}{label(progress.item,t)}{' ('+(progress.done+1)+' / '+progress.total+')'}</StatusIndicator>}
    {(!review||review.status==='loading')&&<StatusIndicator type="loading">{t('Checking the resources in this VPC','この VPC のリソースを確認しています')}</StatusIndicator>}
    {review?.status==='error'&&<Alert type="error" header={t('Could not review this VPC','この VPC を確認できませんでした')}
      action={<Button formAction="none" disabled={busy} onClick={onRetry}>{t('Check again','再確認')}</Button>}>
      {t('Nothing was deleted. Check again before deleting this VPC.','何も削除していません。この VPC を削除する前に再確認してください。')}</Alert>}
    {plan?.unreadable.length>0&&<Alert type="error" header={t('Could not check all resources','すべてのリソースを確認できませんでした')}
      action={<Button formAction="none" disabled={busy} onClick={onRetry}>{t('Check again','再確認')}</Button>}>
      {t('Nothing is deleted until these can be checked: ','次を確認できるまで、何も削除しません: ')+
        plan.unreadable.map(kind=>t(...(unreadableKinds[kind]??[kind,kind]))).join(t(', ','、'))}</Alert>}
    {plan?.unchecked.length>0&&<Alert type="warning" header={t('You are not allowed to check some resources','確認する権限がないリソースがあります')}>
      {t('If this VPC has any of these, the deletion stops after the resources listed below are deleted: ','この VPC に次のものがあると、下のリソースを削除した後で中断します: ')+
        plan.unchecked.map(kind=>t(...unreadableKinds[kind])).join(t(', ','、'))}</Alert>}
    {plan?.blockers.length>0&&<Alert type="error" header={t('Delete these resources first','先に次のリソースを削除してください')}
      action={<Button formAction="none" disabled={busy} onClick={onRetry}>{t('Check again','再確認')}</Button>}>
      <ul className="vpc-delete-list">{plan.blockers.map(item=><li key={item.kind+':'+item.id}>{blockerText(item,t)}</li>)}</ul></Alert>}
    {plan&&!plan.unreadable.length&&!plan.blockers.length&&(plan.items.length
      ? <SpaceBetween size="xs"><Box>{t('These resources in this VPC are also deleted, in this order:','この VPC の次のリソースも、この順序で削除します:')}</Box>
        <Group items={plan.items} t={t}/></SpaceBetween>
      : <Box>{t('This VPC has no other resources to delete.','この VPC には、ほかに削除するリソースはありません。')}</Box>)}
  </SpaceBetween>;
}

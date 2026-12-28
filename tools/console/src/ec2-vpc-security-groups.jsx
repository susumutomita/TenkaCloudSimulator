import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {loadVpcSecurityGroups, vpcSecurityGroupsFailure} from './ec2-security-groups.mjs';
import {changeVpcNativeSecurityGroupRule, createVpcNativeSecurityGroup, deleteVpcNativeSecurityGroup, loadVpcNativeSecurityGroups,
  nativeSGFailure, nativeSGName, nativeSGRule, nativeSGRuleKey, nativeSGTarget, validNativeSGDescription} from './ec2-native-security-groups.mjs';
import {securityGroupTagTarget} from './ec2-security-group-tags.mjs';
import VpcTagsPanel from './ec2-vpc-tags-panel.jsx';

const loading = {status:'loading', groups:[]};
const wrap = text => <span className="resource-identifier">{text}</span>;
const noop = () => {};
function SecurityGroupTags({tags}) {
  const {t} = useLocale();
  return <Table variant="embedded" trackBy="key" items={tags}
    header={<Box variant="h4">{t('Security group tags', 'セキュリティグループのタグ')}</Box>}
    columnDefinitions={[
      {id:'key',header:t('Key','キー'),cell:tag=>wrap(tag.key)},
      {id:'value',header:t('Value','値'),cell:tag=>tag.value===''?t('(empty)','（空）'):wrap(tag.value)},
    ]}
    empty={<Box color="text-body-secondary">{t('No tags are recorded.', 'タグは記録されていません。')}</Box>}/>;
}

export function SecurityGroupDetails({group}) {
  const {t} = useLocale();
  const inbound = t('Recorded inbound rules (TCP/IPv4)', '記録された受信ルール (TCP/IPv4)');
  return <SpaceBetween size="m">
    <div><Box variant="h4">{t('Description', '説明')}</Box>{wrap(group.description)}</div>
    <div><Box variant="h4">{inbound}</Box>{group.ingress.length
      ? <ul aria-label={inbound}>{group.ingress.map(({from,to,source,description}, index) => <li key={index}>{wrap('TCP '+(from===to ? from : from+'–'+to)+' · '+source+(description&&' · '+description))}</li>)}</ul>
      : <Box color="text-body-secondary">{t('No inbound rules are recorded.', '受信ルールは記録されていません。')}</Box>}</div>
    <SecurityGroupTags tags={group.tags}/>
  </SpaceBetween>;
}

export function SecurityGroupInventoryTable({groups, group, onSelect}) {
  const {t} = useLocale();
  return <SelectableTable label={t('Select a security group','セキュリティグループを選択')} rowName={row=>row.id} variant="embedded" trackBy="id"
    items={groups} selectedItems={group ? [group] : []}
    onSelectionChange={({detail}) => onSelect(detail.selectedItems[0]?.id ?? '')}
    ariaLabels={{tableLabel:t('Saved security groups','保存済みセキュリティグループ')}}
    columnDefinitions={[
      {id:'id',header:t('Group ID','グループ ID'),cell:row=>wrap(row.id)},
      {id:'name',header:t('Name','名前'),cell:row=>row.name ? wrap(row.name) : '—'},
      {id:'vpc',header:'VPC ID',cell:row=>wrap(row.vpc)},
      {id:'description',header:t('Description','説明'),cell:row=>wrap(row.description)},
    ]}
    empty={<p role="status">{t('No security groups are recorded for this VPC.','この VPC に記録されたセキュリティグループはありません。')}</p>}/>;
}

function LegacyVPCSecurityGroups({vpc, region, request, inventory=false, groupId='', onOpenGroup}) {
  const {t} = useLocale();
  const [state, setState] = useState(loading), [selected, setSelected] = useState(''), [refresh, setRefresh] = useState(0);
  const id = vpc.id, managedBy = vpc.managedBy;
  const applicable = managedBy === 'cloudformation';
  useEffect(() => {
    if (!applicable) return;
    const pending = new AbortController();
    setState(loading);
    loadVpcSecurityGroups(request, region, {id, managedBy}, {signal:pending.signal}).then(groups => {
      if (!pending.signal.aborted) setState({status:'ready', groups});
    }, error => {
      if (!pending.signal.aborted) setState({status:vpcSecurityGroupsFailure(error), groups:[]});
    });
    return () => pending.abort();
  }, [request, region, id, managedBy, applicable, refresh]);

  const options = state.groups.map(group => ({value:group.id,label:group.id}));
  const group = state.groups.find(g => g.id === (onOpenGroup?groupId:selected)) ?? (inventory ? undefined : state.groups[0]);
  const title = t('Security groups','セキュリティグループ');
  return <SpaceBetween size="m">
    <Header variant="h3" actions={applicable && <Button iconName="refresh" loading={state.status==='loading'} onClick={() => {
      setState(loading);setRefresh(v=>v+1);
    }}>{t('Refresh security groups','セキュリティグループを更新')}</Button>}>{title}</Header>
    {!applicable ? <Box color="text-body-secondary">{managedBy==='ec2'
      ? t('This pane displays CloudFormation-managed groups only. Detached EC2 security groups are available through the native API.', 'この画面は CloudFormation 管理のグループ専用です。未接続の EC2 セキュリティグループはネイティブ API で操作できます。')
      : t('Security group readback requires a CloudFormation-managed VPC.', 'セキュリティグループの読み取りには CloudFormation 管理の VPC が必要です。')}</Box>
      : state.status==='loading' ? <StatusIndicator type="loading">{t('Loading security groups','セキュリティグループを読み込み中')}</StatusIndicator>
      : state.status==='denied' ? <Alert type="error" header={t('Security group access denied','セキュリティグループの参照が拒否されました')}>{t('The current identity needs ec2:DescribeSecurityGroups. No group data was shown.', '現在の ID には ec2:DescribeSecurityGroups が必要です。グループ情報は表示していません。')}</Alert>
      : state.status==='error' ? <Alert type="error" header={t('Could not read security groups','セキュリティグループを読み取れませんでした')}>{t('Use Refresh security groups to try again.', '「セキュリティグループを更新」で再試行してください。')}</Alert>
      : inventory ? <SpaceBetween size="m">
        <Alert type="info">{t('CloudFormation-managed groups are read-only here. Outbound rule readback is not available for these groups.',
          'CloudFormation 管理のグループは読み取り専用です。これらのグループの送信ルールは参照できません。')}</Alert>
        <SecurityGroupInventoryTable groups={state.groups} group={group} onSelect={onOpenGroup||setSelected}/>
        {groupId&&!group&&<Alert type="info">{t('This security group was not found in the selected VPC.',
          '選択した VPC にはこのセキュリティグループがありません。')}</Alert>}
        {group && <SecurityGroupDetails group={group}/>}
      </SpaceBetween>
      : group ? <SpaceBetween size="m">
        <FormField label={t('Security group','セキュリティグループ')} description={t('Saved rules only. This view does not verify network traffic.', '保存済みルールのみを表示しています。この画面では通信を検証しません。')}>
          <Select selectedOption={options.find(option=>option.value===group.id)} options={options} onChange={({detail})=>setSelected(detail.selectedOption.value)}/>
        </FormField>
        <SecurityGroupDetails group={group}/>
      </SpaceBetween> : <div role="status">{t('No security groups are recorded for this VPC.', 'この VPC に記録されたセキュリティグループはありません。')}</div>}
  </SpaceBetween>;
}

const protocols = {tcp:'TCP',udp:'UDP',icmp:'ICMPv4',icmpv6:'ICMPv6'};
const ports = rule => rule.from===null?'':rule.from===rule.to?String(rule.from):rule.from+'–'+rule.to;
const ruleText = rule => [rule.source,rule.from===null?protocols[rule.protocol]??rule.protocol:rule.from+'–'+rule.to].join(' ');

function NativeRuleList({rows,direction,onAdd,onRemove}) {
  const {t}=useLocale();
  const inbound=direction==='ingress';
  const title=inbound?t('Inbound rules','受信ルール'):t('Outbound rules','送信ルール');
  const add=inbound?t('Add inbound rule','受信ルールを追加'):t('Add outbound rule','送信ルールを追加');
  const remove=inbound?t('Remove inbound rule','受信ルールを削除'):t('Remove outbound rule','送信ルールを削除');
  return <SpaceBetween size="xs">
    <Header variant="h3" actions={<Button onClick={onAdd}>{add}</Button>}>{title}</Header>
    <Table variant="embedded" items={rows} trackBy={nativeSGRuleKey}
      ariaLabels={{tableLabel:title}}
      columnDefinitions={[
        {id:'protocol',header:t('Protocol','プロトコル'),cell:r=>protocols[r.protocol]??(r.protocol==='-1'?t('All','すべて'):r.protocol)},
        {id:'ports',header:t('Port range, or ICMP type and code','ポート範囲、または ICMP のタイプとコード'),
          cell:r=>r.from===null||r.from===-1?t('All','すべて'):protocols[r.protocol].startsWith('ICMP')?r.from+' / '+(r.to===-1?t('All','すべて'):r.to):ports(r)},
        {id:'source',header:inbound?t('Source','送信元'):t('Destination','宛先'),cell:r=>wrap(r.source)},
        {id:'description',header:t('Description','説明'),cell:r=>r.description?wrap(r.description):'—'},
        {id:'action',header:t('Action','操作'),cell:r=><Button ariaLabel={remove+' '+ruleText(r)}
          onClick={()=>onRemove(r)}>{t('Remove','削除')}</Button>},
      ]}
      empty={<Box color="text-body-secondary">{t('No rules are saved in this direction.','この方向に保存されたルールはありません。')}</Box>}/>
  </SpaceBetween>;
}

function VPCNativeSecurityGroups({vpc, region, request, nativeRules=false, nativeTags=false, inventory=false, writeBlocked:outerBlocked=false, acquireWrite, onSaving = noop, groupId='', onOpenGroup}) {
  const {t} = useLocale(), {id, managedBy, cidr} = vpc;
  const scope = useMemo(()=>({region,request,vpc:{id,managedBy,cidr},rulesEnabled:nativeRules}),[region,request,id,managedBy,cidr,nativeRules]);
  const active = useRef(null);
  const [snapshot,setSnapshot] = useState(null), [modal,setModal] = useState(null);
  const [selection,setSelection] = useState(null), [notice,setNotice] = useState(null);
  // A tag write holds the same lease as the group's own writes and blocks them.
  const [tagBusy,setTagBusy] = useState(false);
  const writeBlocked = outerBlocked||tagBusy;
  const current = snapshot?.scope===scope ? snapshot : null;
  const dialog = modal?.scope===scope ? modal : null;
  const ready = current?.status==='ready', writing = current?.status==='writing';
  const rows = current?.rows??[];
  const group = rows.find(g=>g.id===(onOpenGroup?groupId:selection?.scope===scope&&selection.id)) ?? (inventory ? undefined : rows[0]);
  const options = rows.map(g=>({value:g.id,label:g.name,description:g.id}));
  const tagTarget = nativeTags&&ready&&group ? securityGroupTagTarget(group,scope.vpc,scope.rulesEnabled) : null;

  function cancel() {
    const operation = active.current;
    active.current = null;
    operation?.controller.abort();
    operation?.release?.();
  }
  function begin(writing) {
    if (active.current?.writing || (writing&&writeBlocked)) return null;
    const release=writing?(acquireWrite?acquireWrite():(onSaving(true),()=>onSaving(false))):null;
    if (writing&&!release) return null;
    cancel();
    const operation = {controller:new AbortController(),writing,release};
    active.current = operation;
    return operation;
  }
  function tagLease() {
    if (active.current?.writing||writeBlocked) return null;
    const release=acquireWrite?acquireWrite():(onSaving(true),()=>onSaving(false));
    if (!release) return null;
    setTagBusy(true);
    let held=true;
    return ()=>{if (!held) return; held=false; setTagBusy(false); release();};
  }
  function complete(operation) {
    if (active.current!==operation) return false;
    active.current = null;
    operation.release?.();
    return !operation.controller.signal.aborted;
  }
  // The refresh button is disabled during a tag write. A scope change still
  // loads: it removes the tag editor, which releases its lease.
  async function refresh() {
    const operation = begin(false);
    if (!operation) return;
    setSnapshot({scope,status:'loading'});
    setNotice(null);
    try {
      const rows = await loadVpcNativeSecurityGroups(scope.request,scope.region,scope.vpc,{signal:operation.controller.signal,rulesEnabled:scope.rulesEnabled});
      if (complete(operation)) setSnapshot({scope,status:'ready',rows});
    } catch (error) {
      if (complete(operation)) setSnapshot({scope,status:nativeSGFailure(error)});
    }
  }
  useEffect(()=>{void refresh(); return cancel;},[scope]);

  const nameValid = !!nativeSGName(dialog?.name), descriptionValid = validNativeSGDescription(dialog?.description);
  const ruleDialog=dialog?.kind==='rule-add'||dialog?.kind==='rule-remove';
  const ruleValid=nativeSGRule(dialog?.rule);
  const canSubmit = !!dialog && (dialog.kind==='create' ? nameValid && descriptionValid :
    ruleDialog ? scope.rulesEnabled && !!ruleValid : dialog.confirm==='delete');
  function change(key,value) {setModal(old=>old?.scope===scope?{...old,[key]:value}:old);}
  async function submit(event) {
    event.preventDefault();
    if (!ready || !canSubmit) return;
    if ((ruleDialog||dialog.kind==='delete') && !rows.some(g=>g===dialog.group)) return;
    const operation = begin(true);
    if (!operation) return;
    setSnapshot({scope,status:'writing'});
    setNotice(null);
    try {
      const opts = {signal:operation.controller.signal,rulesEnabled:scope.rulesEnabled};
      const result = dialog.kind==='create'
        ? await createVpcNativeSecurityGroup(scope.request,scope.region,scope.vpc,dialog,opts)
        : ruleDialog
          ? await changeVpcNativeSecurityGroupRule(scope.request,scope.region,scope.vpc,dialog.group,dialog.direction,ruleValid,dialog.kind==='rule-add',opts)
          : await deleteVpcNativeSecurityGroup(scope.request,scope.region,scope.vpc,dialog.group,opts);
      if (!complete(operation)) return;
      setSnapshot({scope,status:'ready',rows:result.rows});
      const saved=result.created||result.changed;
      setSelection(saved?{scope,id:saved.id}:null);
      setModal(null);
      setNotice({scope,kind:dialog.kind,id:(saved||result.removed).id});
      if(onOpenGroup&&(dialog.kind==='create'||dialog.kind==='delete'))onOpenGroup(saved?.id??'',true);
    } catch (error) {
      if (!complete(operation)) return;
      // A failed readback may follow a committed write. Require a new read
      // from the current scope; never automatically resend the mutation.
      setSnapshot({scope,status:nativeSGFailure(error),reconcile:true});
      setModal(null);
    }
  }

  const errors = {
    denied:t('The selected identity cannot complete this security group request. Check its EC2 permissions.','現在の ID ではこのセキュリティグループを操作できません。EC2 権限を確認してください。'),
    duplicate:t('A security group with that name already exists in this VPC.','この VPC には同じ名前のセキュリティグループがあります。'),
    duplicateRule:t('That exact rule is already saved in this direction.','この方向に同じルールが保存されています。'),
    missingRule:t('The selected rule is no longer present.','選択したルールはすでにありません。'),
    ruleLimit:t('No more rules can be saved in this direction.','この方向のルールは上限に達しています。'),
    missingSource:t('The security group or prefix list was not found in this VPC.','この VPC にそのセキュリティグループまたはプレフィックスリストがありません。'),
    dependency:t('This security group still has a dependency.','このセキュリティグループには依存リソースが残っています。'),
    unconfirmed:t('Could not confirm security group state. No change was reported.','セキュリティグループの状態を確認できず、変更結果は表示していません。'),
  };
  const createLabel = t('Create security group','セキュリティグループを作成');
  const deleteLabel = t('Delete security group','セキュリティグループを削除');
  const refreshLabel = t('Refresh security groups','セキュリティグループを更新');
  const protocolOptions=[...Object.entries(protocols).map(([value,label])=>({value,label})),{value:'-1',label:t('All','すべて')}];
  const labels={create:createLabel,delete:deleteLabel,
    'rule-add':dialog?.direction==='ingress'?t('Add inbound rule','受信ルールを追加'):t('Add outbound rule','送信ルールを追加'),
    'rule-remove':dialog?.direction==='ingress'?t('Remove inbound rule','受信ルールを削除'):t('Remove outbound rule','送信ルールを削除')};
  const notices={
    create:t('Saved security group: ','セキュリティグループを保存しました: '),
    delete:t('Removed security group: ','セキュリティグループを削除しました: '),
    'rule-add':t('Saved security group rule: ','セキュリティグループのルールを保存しました: '),
    'rule-remove':t('Removed security group rule: ','セキュリティグループのルールを削除しました: '),
  };
  function editRule(direction,rule) {
    if (!ready||writeBlocked||!scope.rulesEnabled||!group) return;
    setModal({scope,kind:rule?'rule-remove':'rule-add',group,direction,rule:rule||{protocol:'tcp',from:'',to:'',source:'',description:''}});
  }
  return <SpaceBetween size="m">
    <Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" ariaLabel={refreshLabel} disabled={writing||tagBusy} loading={!current||current.status==='loading'} onClick={refresh}/>
      <Button disabled={!ready} onClick={()=>setModal({scope,kind:'create',name:'',description:''})}>{createLabel}</Button>
    </SpaceBetween>}>{t('Security groups','セキュリティグループ')}</Header>
    <Alert type="info">{scope.rulesEnabled
      ? t('Rules are saved as records. Groups are not attached and saved rules do not affect traffic.','ルールは記録として保存します。グループは未接続で、保存したルールは通信に影響しません。')
      : t('Detached configuration only. These groups have no editable rules and do not attach to instances or affect traffic.',
        '未接続の設定のみを保存します。ルールの編集やインスタンスへの接続はできず、通信にも影響しません。')}</Alert>
    {notice?.scope===scope&&<Alert type="success">{notices[notice.kind]}{wrap(notice.id)}</Alert>}
    {errors[current?.status]&&<Alert type="error">{errors[current.status]} {current.reconcile
      &&t('Refresh security groups before retrying.','再試行する前にセキュリティグループを更新してください。')}</Alert>}
    {(!current||current.status==='loading'||writing)&&<StatusIndicator type="loading">
      {writing?t('Checking the saved change','保存結果を確認中'):t('Loading security groups','セキュリティグループを読み込み中')}
    </StatusIndicator>}
    {ready&&inventory&&<SecurityGroupInventoryTable groups={rows} group={group}
      onSelect={id=>{if (!writeBlocked) {
        if(onOpenGroup) onOpenGroup(id);
        else setSelection({scope,id});
      }}}/>}
    {ready&&inventory&&groupId&&!group&&<Alert type="info">{t('This security group was not found in the selected VPC.',
      '選択した VPC にはこのセキュリティグループがありません。')}</Alert>}
    {ready&&(group?<SpaceBetween size="m">
      {!inventory&&<FormField label={t('Saved security group','保存済みセキュリティグループ')}>
        <Select selectedOption={options.find(option=>option.value===group.id)} options={options}
          onChange={({detail})=>setSelection({scope,id:detail.selectedOption.value})}/>
      </FormField>}
      <div><Box variant="h4">{t('Group ID','グループ ID')}</Box>{wrap(group.id)}</div>
      <div><Box variant="h4">{t('Description','説明')}</Box>{wrap(group.description)}</div>
      {tagTarget?<VpcTagsPanel key={region+'|'+tagTarget.id} securityGroup={tagTarget} region={region} request={request}
        acquireWrite={tagLease} writeBlocked={outerBlocked||writing} onConfirmed={noop}/>:<SecurityGroupTags tags={group.tags}/>}
      {scope.rulesEnabled&&<>
        <NativeRuleList rows={group.ingress} direction="ingress" onAdd={()=>editRule('ingress')} onRemove={rule=>editRule('ingress',rule)}/>
        <NativeRuleList rows={group.egress} direction="egress" onAdd={()=>editRule('egress')} onRemove={rule=>editRule('egress',rule)}/>
      </>}
      <Button disabled={writeBlocked} onClick={()=>setModal({scope,kind:'delete',group,confirm:''})}>{deleteLabel}</Button>
    </SpaceBetween>:!inventory&&<div role="status">{t('No detached security groups are recorded for this VPC.','この VPC に未接続のセキュリティグループはありません。')}</div>)}
    {dialog&&<Modal visible closeAriaLabel={t('Close security group dialog','セキュリティグループのダイアログを閉じる')}
      header={labels[dialog.kind]} onDismiss={()=>{if (!writing) setModal(null);}}>
      <form onSubmit={submit}><Form actions={<SpaceBetween direction="horizontal" size="xs">
        <Button formAction="none" disabled={writing} onClick={()=>setModal(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" formAction="submit" disabled={!canSubmit||!ready||writeBlocked} loading={writing}>{labels[dialog.kind]}</Button>
      </SpaceBetween>}><SpaceBetween size="m">
        <Box>{t('Selected VPC: ','選択済み VPC: ')}{wrap(id)}</Box>
        {dialog.kind==='create'?<>
          <FormField label={t('Group name','グループ名')}
            constraintText={t('Up to 255 characters. Names are unique in each VPC and cannot be default or start with sg-.','255 文字まで。名前は VPC 内で重複できません。default という名前と、sg- で始まる名前は使えません。')}
            errorText={dialog.name&&!nameValid?t('Enter a valid group name.','有効なグループ名を入力してください。'):undefined}>
            <Input value={dialog.name} disabled={writing} onChange={({detail})=>change('name',detail.value)}/>
          </FormField>
          <FormField label={t('Group description','グループの説明')}
            constraintText={t('Use 1–255 EC2 name and description characters.','EC2 でサポートされる文字を 1〜255 文字入力してください。')}
            errorText={dialog.description&&!descriptionValid?t('Enter a valid description.','有効な説明を入力してください。'):undefined}>
            <Input value={dialog.description} disabled={writing} onChange={({detail})=>change('description',detail.value)}/>
          </FormField>
        </>:ruleDialog?<>
          <Box>{t('Selected group: ','選択済みグループ: ')}{wrap(dialog.group.id)}</Box>
          {dialog.kind==='rule-add'?<>
            <FormField label={t('Protocol','プロトコル')}>
              <Select selectedOption={protocolOptions.find(o=>o.value===dialog.rule.protocol)} options={protocolOptions} disabled={writing}
                onChange={({detail})=>change('rule',{...dialog.rule,protocol:detail.selectedOption.value})}/>
            </FormField>
            {[...(dialog.rule.protocol==='-1'?[]:/^icmp/.test(dialog.rule.protocol)
              ?[['from',t('ICMP type','ICMP タイプ'),t('-1–255. -1 is every type.','-1〜255。-1 はすべてのタイプです。')],
                ['to',t('ICMP code','ICMP コード'),t('-1–255. -1 is every code.','-1〜255。-1 はすべてのコードです。')]]
              :[['from',t('From port','開始ポート'),t('0–65535','0〜65535')],['to',t('To port','終了ポート'),t('0–65535','0〜65535')]]),
              ['source',dialog.direction==='ingress'?t('Source','送信元'):t('Destination','宛先'),
                t('An IPv4 or IPv6 CIDR block, or the ID of a prefix list or of a security group in this VPC.','IPv4 か IPv6 の CIDR ブロック、またはプレフィックスリストかこの VPC のセキュリティグループの ID。')],
              ['description',t('Rule description','ルールの説明'),t('Optional, up to 255 characters.','省略可。255 文字まで。')]].map(([key,label,constraint])=>
              <FormField key={key} label={label} constraintText={constraint}>
                <Input value={dialog.rule[key]} disabled={writing} onChange={({detail})=>change('rule',{...dialog.rule,[key]:detail.value})}/>
              </FormField>)}
          </>:<Box>{wrap(ruleText(dialog.rule))}</Box>}
        </>:<>
          <Box>{t('Delete saved group: ','削除するグループ: ')}{wrap(dialog.group.name)} ({wrap(dialog.group.id)})</Box>
          <FormField label={t('Type delete to confirm','確認のため delete と入力')}>
            <Input value={dialog.confirm} disabled={writing} onChange={({detail})=>change('confirm',detail.value)}/>
          </FormField>
        </>}
      </SpaceBetween></Form></form>
    </Modal>}
  </SpaceBetween>;
}

export default function VPCSecurityGroups(props) {
  return props.nativeLifecycle===true && nativeSGTarget(props.vpc)
    ? <VPCNativeSecurityGroups {...props}/>
    : <LegacyVPCSecurityGroups {...props}/>;
}
